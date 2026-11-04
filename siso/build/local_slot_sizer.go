// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package build

import (
	"context"
	"errors"
	"math"
	"sync"

	"go.chromium.org/build/siso/machineresources"
	"go.chromium.org/build/siso/o11y/clog"
	"go.chromium.org/build/siso/runtimex"
	"go.chromium.org/build/siso/stepcgroup"
	"go.chromium.org/build/siso/sync/semaphore"
)

// localSlotSizer sizes the local slots of a build while it runs, and the
// Ninja pools with them.
//
// It measures over windows that end when as many local steps have finished
// as there were local slots at the start of the window, so each window
// covers the time in which every slot was used about once. At the end of a
// window, it sets the number of slots at which the CPU demand fills the
// CPUs that the build may use.
//
// Each step runs in a cgroup of its own, which reports the most memory the
// step used. Each time a step finishes, and each time the kernel reports
// that memory reached a cgroup limit, it limits the slots of each semaphore
// to the waiting steps that get them next and fit in the free memory, by
// the memory that each step used when it last ran, or else that earlier
// steps running the same Ninja rule used. The peaks of the steps are kept
// in a file from one build to the next. Where steps cannot run in cgroups
// of their own, the slots do not grow above the start count.
type localSlotSizer struct {
	reader     *machineresources.Reader
	most       int // the most local slots a build may reach
	initial    int // local slots at the start of a build
	local      *semaphore.Prioritized
	cgroupRoot *stepcgroup.Root // see LocalSizing
	peaksFile  string           // see LocalSizing

	mu    sync.Mutex
	pools []sizedPool
	// count is the number of local slots that the CPU measurements ask
	// for. Free memory may limit the capacities of the semaphores below.
	count int
	// reservedThreads are the blocking threads reserved for the slots
	// of count.
	reservedThreads int
	memory          stepMemory
	// cgroups are the cgroups the steps run in. It is nil when steps
	// cannot run in cgroups of their own.
	cgroups *stepcgroup.Pool
	// window is the start of the current window. It is nil when the
	// reads at its start failed.
	window *slotWindow
	// finished is the number of local steps that finished in the
	// current window.
	finished int
	// lastReadFailed is whether the last read of the kernel state failed.
	lastReadFailed bool

	events   *machineresources.MemoryEvents
	watching sync.WaitGroup
}

// sizedPool is a Ninja pool, whose slots follow the local slots.
type sizedPool struct {
	slots *semaphore.Prioritized
	depth int // as declared in the Ninja file
}

// slotsFor returns the slots of the pool for local slots. Ninja never runs
// more steps of a pool than the default parallelism.
func (p sizedPool) slotsFor(local int) int {
	return min(p.depth, local)
}

// sizedSemaphore is the local semaphore or the semaphore of a pool, with
// its slots for count, while the sizer sets its capacity.
type sizedSemaphore struct {
	sema  *semaphore.Prioritized
	slots int
	// granted is the number of slots in use and added.
	granted int
}

// resizing sets the capacities of the local semaphore and the pools, from
// the slots in use up.
type resizing struct {
	semas []*sizedSemaphore
	// held are the first outputs of the steps that got the slots in use,
	// one for each slot.
	held []string
}

// slotWindow is the state at the start of a window.
type slotWindow struct {
	cpu   machineresources.CPUSample
	usage semaphore.Usage
	// size is the number of finished local steps that ends the window.
	size int
}

// slotMeasurement is what one window measured.
type slotMeasurement struct {
	count  int     // local slots that the CPU measurements asked for
	held   float64 // average number of held slots
	queued float64 // average number of steps waiting for a slot
	demand float64 // see machineresources.Reader.CPUDemand
}

func newLocalSlotSizer(local *semaphore.Prioritized, sizing LocalSizing) *localSlotSizer {
	return &localSlotSizer{
		reader:     sizing.reader,
		most:       sizing.most,
		initial:    local.Capacity(),
		local:      local,
		cgroupRoot: sizing.cgroupRoot,
		peaksFile:  sizing.peaksFile,
	}
}

// start starts sizing the local slots and pools for one build. hasStep
// reports whether the build graph still has the step with a first output,
// as the Ninja files name it.
func (s *localSlotSizer) start(ctx context.Context, pools []sizedPool, hasStep func(output string) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pools = pools
	s.count = s.initial
	if s.cgroupRoot != nil {
		cgroups, err := s.cgroupRoot.OpenPool()
		if err != nil {
			clog.Warningf(ctx, "local slots are at most %d, as the memory of each step cannot be measured: %v", s.initial, err)
		}
		s.cgroups = cgroups
	}
	s.memory = newStepMemory(s.recordedPeaks(ctx, hasStep))
	s.reservedThreads = runtimex.ReserveBlockingThreads(s.blockingThreads(s.count))
	s.startWindow(ctx)
	events, err := s.reader.OpenMemoryEvents()
	switch {
	case errors.Is(err, machineresources.ErrNoMemoryLimit):
	case err != nil:
		clog.Warningf(ctx, "local slots follow the free memory only when steps finish: %v", err)
	default:
		s.events = events
		s.watching.Go(func() {
			s.watchMemory(ctx)
		})
	}
	clog.Infof(ctx, "local slots start at %d, sized up to %d from %.1f CPUs and the free memory", s.count, s.most, s.reader.CPUs())
}

// recordedPeaks returns the peaks that the steps of the graph used when
// they last ran in earlier builds, by first output, and none where steps
// cannot run in cgroups of their own.
func (s *localSlotSizer) recordedPeaks(ctx context.Context, hasStep func(output string) bool) map[string]stepPeak {
	if s.cgroups == nil {
		return make(map[string]stepPeak)
	}
	return loadStepPeaks(ctx, s.peaksFile, hasStep)
}

// stop stops sizing, saves the peaks of the steps and returns the reserved
// threads.
func (s *localSlotSizer) stop(ctx context.Context) {
	if s.events != nil {
		if err := s.events.Interrupt(); err != nil {
			clog.Warningf(ctx, "local slots: %v", err)
		}
		s.watching.Wait()
		if err := s.events.Close(); err != nil {
			clog.Warningf(ctx, "local slots: could not close the memory events: %v", err)
		}
		s.events = nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	runtimex.ReleaseBlockingThreads(s.reservedThreads)
	s.reservedThreads = 0
	if s.cgroups != nil {
		if err := saveStepPeaks(s.peaksFile, s.memory.peaks); err != nil {
			clog.Warningf(ctx, "local slots: could not save the memory peaks of the steps: %v", err)
		}
		if err := s.cgroups.Close(); err != nil {
			clog.Warningf(ctx, "local slots: could not remove the cgroups of the steps: %v", err)
		}
		s.cgroups = nil
	}
}

// watchMemory limits the slots to the free memory each time the kernel
// reports a memory event, until stop interrupts it.
func (s *localSlotSizer) watchMemory(ctx context.Context) {
	for {
		err := s.events.Wait()
		if errors.Is(err, machineresources.ErrInterrupted) {
			return
		}
		if err != nil {
			clog.Warningf(ctx, "local slots follow the free memory only when steps finish: %v", err)
			return
		}
		s.mu.Lock()
		s.followMemory(ctx)
		s.mu.Unlock()
	}
}

// slotTicket follows one step from the moment it waits for a slot of sema
// until it finished or stopped waiting.
type slotTicket struct {
	sizer     *localSlotSizer
	sema      *semaphore.Prioritized
	step      localStep
	committed machineresources.Bytes // estimate committed while it runs
	cgroup    *stepcgroup.Cgroup
	// first is whether the step runs first of its rule, as the rule has
	// no estimate.
	first bool
}

// newTicket returns the ticket for step, which waits for a slot of sema
// with the first output of step as the tag of its request. Call leave on
// the returned ticket once the step no longer waits or runs.
func (s *localSlotSizer) newTicket(sema *semaphore.Prioritized, step localStep) *slotTicket {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.memory.track(step)
	return &slotTicket{sizer: s, sema: sema, step: step}
}

// awaitEstimate waits until the step may wait for a slot: at once when it
// or its rule has an estimate, or when steps run without cgroups of their
// own, and otherwise once a step of the rule that runs first finished.
func (t *slotTicket) awaitEstimate(ctx context.Context) error {
	s := t.sizer
	for {
		s.mu.Lock()
		if s.cgroups == nil {
			s.mu.Unlock()
			return nil
		}
		done, first := s.memory.firstStepOf(t.step)
		t.first = first
		s.mu.Unlock()
		if done == nil {
			return nil
		}
		select {
		case <-done:
		case <-ctx.Done():
			return context.Cause(ctx)
		}
	}
}

// start records that the step got a slot, and returns the cgroup to run
// it in, or nil when steps run in the cgroup of siso.
func (t *slotTicket) start(ctx context.Context) *stepcgroup.Cgroup {
	s := t.sizer
	s.mu.Lock()
	defer s.mu.Unlock()
	t.committed = s.memory.started(t.step.output)
	clog.Infof(ctx, "local step %s starts at an estimate of %d MiB", t.step.output, t.committed.MiB())
	if s.cgroups == nil {
		return nil
	}
	cgroup, err := s.cgroups.Take()
	if err != nil {
		clog.Warningf(ctx, "local slots: step runs without a cgroup of its own: %v", err)
		return nil
	}
	t.cgroup = cgroup
	return cgroup
}

// finish records that the step finished. It must be called before the
// step releases the slot.
func (t *slotTicket) finish(ctx context.Context) {
	s := t.sizer
	peak, measured := t.readPeak(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	if t.cgroup != nil {
		s.cgroups.Put(t.cgroup)
		t.cgroup = nil
	}
	s.memory.finished(t.step.output, t.committed)
	if measured {
		s.memory.measured(t.step, peak)
	}
	if t.first {
		s.memory.firstStepDone(t.step.rule)
		t.first = false
	}
	if t.sema == s.local {
		s.finished++
		if s.finished >= s.windowSize() {
			s.endWindow(ctx)
			return
		}
	}
	s.followMemory(ctx)
}

// readPeak returns the most memory that the step used, and false where it
// ran without a cgroup of its own or the read failed.
func (t *slotTicket) readPeak(ctx context.Context) (machineresources.Bytes, bool) {
	if t.cgroup == nil {
		return 0, false
	}
	peak, err := t.cgroup.Peak()
	if err != nil {
		clog.Warningf(ctx, "local slots: %v", err)
		return 0, false
	}
	return peak, true
}

// leave records that the step no longer waits or runs, also when it
// stopped waiting without getting a slot.
func (t *slotTicket) leave() {
	s := t.sizer
	s.mu.Lock()
	defer s.mu.Unlock()
	s.memory.untrack(t.step)
	if t.first {
		s.memory.firstStepDone(t.step.rule)
		t.first = false
	}
}

// windowSize returns the number of finished local steps that ends the
// current window.
func (s *localSlotSizer) windowSize() int {
	if s.window == nil {
		return s.local.Capacity()
	}
	return s.window.size
}

// startWindow starts a window with the state read now.
func (s *localSlotSizer) startWindow(ctx context.Context) {
	s.finished = 0
	s.window = nil
	cpu, err := s.reader.ReadCPU()
	if err != nil {
		s.readFailed(ctx, err)
		return
	}
	s.lastReadFailed = false
	s.window = &slotWindow{cpu: cpu, usage: s.local.Usage(), size: max(1, s.local.Capacity())}
}

// endWindow measures the window that ends now, sizes the slots from it and
// starts the next window.
func (s *localSlotSizer) endWindow(ctx context.Context) {
	cpu, err := s.reader.ReadCPU()
	if err != nil {
		s.readFailed(ctx, err)
		s.startWindow(ctx)
		return
	}
	s.lastReadFailed = false
	usage := s.local.Usage()
	if start := s.window; start != nil {
		elapsed := usage.At.Sub(start.usage.At).Seconds()
		demand, measured := s.reader.CPUDemand(start.cpu, cpu)
		if measured && elapsed > 0 {
			s.fitToCPU(ctx, slotMeasurement{
				count:  s.count,
				held:   (usage.HeldSlots - start.usage.HeldSlots).Seconds() / elapsed,
				queued: (usage.Queued - start.usage.Queued).Seconds() / elapsed,
				demand: demand,
			})
		}
	}
	s.followMemory(ctx)
	s.finished = 0
	s.window = &slotWindow{cpu: cpu, usage: usage, size: max(1, s.local.Capacity())}
}

// fitToCPU sets count from the measurement of a window.
func (s *localSlotSizer) fitToCPU(ctx context.Context, now slotMeasurement) {
	fitted := s.reserveThreadsFor(max(1, min(slotsForCPU(now), s.most)))
	if fitted == s.count {
		return
	}
	clog.Infof(ctx, "local slots %d -> %d: %.1f held, %.1f waiting, CPU demand %.2f",
		s.count, fitted, now.held, now.queued, now.demand)
	s.count = fitted
}

// slotsForCPU returns the number of local slots at which the CPU demand
// would fill the CPUs, expecting the demand to change in proportion to the
// held slots. Above full CPUs, it removes slots. Below, it adds slots only
// when steps waited for one, up to the held slots and the steps that waited
// on average.
func slotsForCPU(now slotMeasurement) int {
	if now.held <= 0 {
		return now.count
	}
	if now.demand > 1 {
		return int(math.Floor(now.held / now.demand))
	}
	if now.queued <= 0 {
		return now.count
	}
	// Steps wait for a slot also when memory limits the capacity below
	// count, so only the steps that held or waited for a slot ask for
	// more.
	wanted := now.held + math.Ceil(now.queued)
	if now.demand > 0 {
		wanted = min(wanted, math.Floor(now.held/now.demand))
	}
	return int(max(float64(now.count), wanted))
}

// followMemory sets the capacities of the semaphores to count, or lower
// where fewer steps fit in the free memory. While no rule has an estimate,
// and where steps cannot run in cgroups of their own, no capacity grows
// above the start count.
func (s *localSlotSizer) followMemory(ctx context.Context) {
	now, err := s.readMemory()
	if err != nil {
		s.readFailed(ctx, err)
		return
	}
	s.lastReadFailed = false
	previous := s.local.Capacity()
	r := s.limitToHeld()
	budget, measured := memoryBudget{}, false
	if now != nil {
		budget, measured = s.memory.budget(*now, r.held)
	}
	if measured {
		r.fitToMemory(&budget)
	} else {
		r.addUpTo(s.initial)
	}
	switch capacity := s.local.Capacity(); {
	case capacity == previous:
	case measured:
		clog.Infof(ctx, "local slots %d -> %d of %d to fit the free memory, with %d MiB left for the steps to start",
			previous, capacity, s.count, budget.left.MiB())
	default:
		clog.Infof(ctx, "local slots %d -> %d of %d, as the memory used by the steps is not measured", previous, capacity, s.count)
	}
}

// readMemory returns the memory read now, and nil where steps cannot run
// in cgroups of their own.
func (s *localSlotSizer) readMemory() (*memoryUse, error) {
	if s.cgroups == nil {
		return nil, nil
	}
	free, err := s.reader.ReadFreeMemory()
	if err != nil {
		return nil, err
	}
	used, err := s.cgroups.Used()
	if err != nil {
		return nil, err
	}
	return &memoryUse{free: free, used: used}, nil
}

// limitToHeld limits the capacity of the local semaphore and of each pool
// to the slots in use, at most the slots for count, and returns the
// resizing that adds slots from there.
func (s *localSlotSizer) limitToHeld() resizing {
	var r resizing
	r.limitToHeld(s.local, s.count)
	for _, p := range s.pools {
		r.limitToHeld(p.slots, p.slotsFor(s.count))
	}
	return r
}

// limitToHeld limits the capacity of sema to the slots in use, at most
// slots, and adds sema to the semaphores that r sets.
func (r *resizing) limitToHeld(sema *semaphore.Prioritized, slots int) {
	held := sema.LimitToHeld(slots)
	r.held = append(r.held, held...)
	r.semas = append(r.semas, &sizedSemaphore{sema: sema, slots: slots, granted: len(held)})
}

// fitToMemory adds the slots for the steps that fit in budget. The waiting
// steps are counted first, with the semaphores counted in turn, and then
// the steps still to come. A semaphore stops at a waiting step that does
// not fit, as the steps behind it get a slot only after it. A semaphore
// without a slot in use then gets one, so that a step which does not fit
// in the free memory still runs alone.
func (r *resizing) fitToMemory(budget *memoryBudget) {
	r.addInTurns(func(_ *sizedSemaphore, output string, waits bool) bool {
		return waits && budget.admit(output, waits)
	})
	r.addInTurns(func(_ *sizedSemaphore, output string, waits bool) bool {
		return budget.admit(output, waits)
	})
	r.addInTurns(func(q *sizedSemaphore, _ string, _ bool) bool {
		return q.granted == 0
	})
}

// addUpTo adds slots to each semaphore up to its slots for count, at most
// n.
func (r *resizing) addUpTo(n int) {
	r.addInTurns(func(q *sizedSemaphore, _ string, _ bool) bool {
		return q.granted < n
	})
}

// addInTurns adds one slot per semaphore in turn, below its slots for
// count, while admit accepts the slot. admit gets the first output of the
// waiting step that gets the slot and true, or false while no step waits,
// as semaphore.Prioritized.AddSlot passes them. So that each semaphore
// grows while memory is free, a semaphore gets a second slot only after
// every semaphore had a turn.
func (r *resizing) addInTurns(admit func(q *sizedSemaphore, output string, waits bool) bool) {
	for added := true; added; {
		added = false
		for _, q := range r.semas {
			if q.granted >= q.slots {
				continue
			}
			if q.sema.AddSlot(func(output string, waits bool) bool { return admit(q, output, waits) }) {
				q.granted++
				added = true
			}
		}
	}
}

// readFailed skips the decision that needed a failed read. After a second
// failure with no successful read in between, it returns every semaphore
// to its start count.
func (s *localSlotSizer) readFailed(ctx context.Context, err error) {
	if !s.lastReadFailed {
		s.lastReadFailed = true
		clog.Warningf(ctx, "local slots are %d for now: %v", s.count, err)
		return
	}
	clog.Warningf(ctx, "local slots return to %d: %v", s.initial, err)
	s.count = s.reserveThreadsFor(s.initial)
	r := s.limitToHeld()
	r.addUpTo(s.count)
}

// reserveThreadsFor reserves the blocking threads for count local slots
// and returns count, or the most slots above the current count that the
// threads it could reserve allow. It returns threads it no longer needs.
func (s *localSlotSizer) reserveThreadsFor(count int) int {
	if missing := s.blockingThreads(count) - s.reservedThreads; missing > 0 {
		s.reservedThreads += runtimex.ReserveBlockingThreads(missing)
	}
	for count > s.count && s.blockingThreads(count) > s.reservedThreads {
		count--
	}
	if spare := s.reservedThreads - s.blockingThreads(count); spare > 0 {
		runtimex.ReleaseBlockingThreads(spare)
		s.reservedThreads -= spare
	}
	return count
}

// blockingThreads returns the threads that steps in count local slots and
// in the pools that follow them block.
func (s *localSlotSizer) blockingThreads(count int) int {
	threads := count
	for _, p := range s.pools {
		threads += p.slotsFor(count)
	}
	return threads
}
