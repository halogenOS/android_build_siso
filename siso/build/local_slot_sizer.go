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
// Each step runs in a separate cgroup, which reports the most memory the
// step used. Each time a step finishes, and each time the kernel reports
// that memory reached a cgroup limit, it limits the slots of each semaphore
// to the waiting steps that get them next and fit in the free memory, by
// the memory that each step used when it last ran, or else that earlier
// steps running the same Ninja rule used. The peaks of the steps are saved
// in a file, which the next build reads. Where steps cannot run in separate
// cgroups, the slots do not grow above the start count.
type localSlotSizer struct {
	reader     *machineresources.Reader
	most       int // the most local slots a build may reach
	initial    int // local slots at the start of a build
	local      *slotSemaphore
	cgroupRoot *stepcgroup.Root // see LocalSizing
	peaks      *StepPeaks       // see newLocalSlotSizer

	mu    sync.Mutex
	pools []sizedPool
	// count is the number of local slots that the CPU measurements ask
	// for. Free memory may limit the capacities of the semaphores below.
	count int
	// reservedThreads are the blocking threads reserved for the slots
	// of count.
	reservedThreads int
	estimates       stepEstimates
	gate            firstStepGate
	running         runningSteps
	// cgroups are the cgroups the steps run in. It is nil when steps
	// cannot run in separate cgroups.
	cgroups *stepcgroup.Pool
	// window is the start of the current window. It is nil when the CPU
	// reading at its start failed.
	window *slotWindow
	// finished is the number of local steps that finished in the
	// current window.
	finished       int
	cpuFailures    readingFailures
	memoryFailures readingFailures

	events   *machineresources.MemoryEvents
	watching sync.WaitGroup
}

// sizedPool is a Ninja pool, whose slots follow the local slots.
type sizedPool struct {
	slots *slotSemaphore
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
	sema  *slotSemaphore
	slots int
	// granted is the number of slots in use and added.
	granted int
}

// resizing sets the capacities of the local semaphore and the pools, from
// the slots in use up.
type resizing struct {
	semas []*sizedSemaphore
	// held are the tickets for the steps that got the slots in use, one
	// for each slot.
	held []*slotTicket
}

// readingFailures tells a failed reading of one kind after a successful
// one from a second failure in a row.
type readingFailures struct {
	lastFailed bool
}

// failed records a failed reading and reports whether the reading before
// it failed as well.
func (f *readingFailures) failed() bool {
	again := f.lastFailed
	f.lastFailed = true
	return again
}

// succeeded records a successful reading.
func (f *readingFailures) succeeded() {
	f.lastFailed = false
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

// newLocalSlotSizer returns the sizer of local. It starts each build from
// the peaks saved in peaks, and saves there the peaks it measures.
func newLocalSlotSizer(local *slotSemaphore, sizing LocalSizing, peaks *StepPeaks) *localSlotSizer {
	return &localSlotSizer{
		reader:     sizing.reader,
		most:       sizing.most,
		initial:    local.Capacity(),
		local:      local,
		cgroupRoot: sizing.cgroupRoot,
		peaks:      peaks,
	}
}

// start starts sizing the local slots and pools for one build of graph.
func (s *localSlotSizer) start(ctx context.Context, pools []sizedPool, graph Graph) {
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
	s.estimates = newStepEstimates(s.recordedPeaks(ctx, graph))
	s.gate = newFirstStepGate()
	s.running = runningSteps{}
	s.reservedThreads = runtimex.ReserveBlockingThreads(s.blockingThreads(s.count))
	for _, sema := range s.semaphores() {
		sema.RemoveReleasedSlots(func() { s.slotReleased(ctx, sema) })
	}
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

// recordedPeaks returns the peaks that the steps of graph used when they
// last ran in earlier builds, and none where steps cannot run in separate
// cgroups.
func (s *localSlotSizer) recordedPeaks(ctx context.Context, graph Graph) []recordedPeak {
	if s.cgroups == nil {
		return nil
	}
	return s.peaks.recordedIn(ctx, graph)
}

// stop stops sizing and returns the reserved threads.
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
	for _, sema := range s.semaphores() {
		sema.RemoveReleasedSlots(nil)
	}
	runtimex.ReleaseBlockingThreads(s.reservedThreads)
	s.reservedThreads = 0
	if s.cgroups != nil {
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

// semaphores returns the local semaphore and the semaphores of the pools.
func (s *localSlotSizer) semaphores() []*slotSemaphore {
	semas := []*slotSemaphore{s.local}
	for _, p := range s.pools {
		semas = append(semas, p.slots)
	}
	return semas
}

// slotReleased sizes the slots after a step released the slot of sema that
// it held. The semaphore removed that slot, so each waiting step gets a slot
// only once the estimate set for it fits in the free memory. A released
// local slot also counts toward the end of the window.
func (s *localSlotSizer) slotReleased(ctx context.Context, sema *slotSemaphore) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sema == s.local {
		s.finished++
		if s.finished >= s.windowSize() {
			s.endWindow(ctx)
			return
		}
	}
	s.followMemory(ctx)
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
	if cpu, read := s.readCPU(ctx); read {
		s.window = s.newWindow(cpu, s.local.Usage())
	}
}

// endWindow measures the window that ends now, sizes the slots from it and
// starts the next window. After a failed CPU reading, it sizes the slots to
// the free memory and starts no window, so the next window end reads the
// CPU again.
func (s *localSlotSizer) endWindow(ctx context.Context) {
	cpu, read := s.readCPU(ctx)
	usage := s.local.Usage()
	if start := s.window; read && start != nil {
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
	s.window = nil
	if read {
		s.window = s.newWindow(cpu, usage)
	}
}

// newWindow returns a window that starts at cpu and usage and ends after as
// many finished local steps as there are local slots now.
func (s *localSlotSizer) newWindow(cpu machineresources.CPUSample, usage semaphore.Usage) *slotWindow {
	return &slotWindow{cpu: cpu, usage: usage, size: max(1, s.local.Capacity())}
}

// readCPU reads the CPU, and reports whether the reading succeeded. After a
// second failed reading with no successful one in between, count returns
// to the start count, which followMemory then limits to the free memory.
func (s *localSlotSizer) readCPU(ctx context.Context) (machineresources.CPUSample, bool) {
	cpu, err := s.reader.ReadCPU()
	if err == nil {
		s.cpuFailures.succeeded()
		return cpu, true
	}
	if !s.cpuFailures.failed() {
		clog.Warningf(ctx, "local slots stay at a count of %d for now: %v", s.count, err)
		return cpu, false
	}
	clog.Warningf(ctx, "local slots return to a count of %d: %v", s.initial, err)
	s.count = s.reserveThreadsFor(s.initial)
	return cpu, false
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
// and where steps cannot run in separate cgroups, no capacity grows above
// the start count. After a failed memory reading, the capacities stay at
// the slots in use, and after a second failure in a row, they grow up to
// the start count. Whatever was read, each semaphore without a slot in use
// then gets one, as keepProgress describes.
func (s *localSlotSizer) followMemory(ctx context.Context) {
	previous := s.local.Capacity()
	r := s.limitToHeld()
	now, err := s.readMemory()
	budget, measured := memoryBudget{}, false
	if err != nil {
		s.memoryReadFailed(ctx, err)
	} else {
		s.memoryFailures.succeeded()
		budget, measured = s.addSlotsForMemory(&r, now)
	}
	r.keepProgress()
	switch capacity := s.local.Capacity(); {
	case capacity == previous:
	case err != nil:
		clog.Infof(ctx, "local slots %d -> %d of %d, as the free memory could not be read", previous, capacity, s.count)
	case measured:
		clog.Infof(ctx, "local slots %d -> %d of %d to fit the free memory, with %d MiB left for the steps to start",
			previous, capacity, s.count, budget.left.MiB())
	default:
		clog.Infof(ctx, "local slots %d -> %d of %d, as the memory used by the steps is not measured", previous, capacity, s.count)
	}
}

// addSlotsForMemory adds the slots for the steps that fit in the free memory
// read in now, and returns the budget left and true. While no rule has an
// estimate, and where steps cannot run in separate cgroups, which leaves now
// nil, it adds slots up to the start count and returns false.
func (s *localSlotSizer) addSlotsForMemory(r *resizing, now *memoryUse) (memoryBudget, bool) {
	if now != nil {
		if budget, measured := s.budget(*now, r.held); measured {
			r.fitToMemory(&budget)
			return budget, true
		}
	}
	r.addUpTo(s.initial)
	return memoryBudget{}, false
}

// memoryReadFailed leaves r at the slots in use after a failed memory
// reading, for as long as the readings fail: without the free memory, no
// step starts beyond the one each idle semaphore gets to keep the build
// going. It logs the first failure in a row.
func (s *localSlotSizer) memoryReadFailed(ctx context.Context, err error) {
	if !s.memoryFailures.failed() {
		clog.Warningf(ctx, "local slots stay at the slots in use until the free memory can be read: %v", err)
	}
}

// budget returns the free memory left for the steps that get a slot next,
// and false while no rule has an estimate. held are the tickets for the
// steps that got the slots in use. The memory that the running steps may
// still take is subtracted from the free memory. Each step that got a slot
// and did not start yet is subtracted at the estimate set for it.
func (s *localSlotSizer) budget(now memoryUse, held []*slotTicket) (memoryBudget, bool) {
	if s.estimates.largest == 0 {
		return memoryBudget{}, false
	}
	reserved := now.growth
	for _, t := range held {
		if t.running == nil {
			reserved += s.estimates.estimate(t.step)
		}
	}
	return memoryBudget{estimates: &s.estimates, left: now.free - min(now.free, reserved)}, true
}

// readMemory returns the memory read now, and nil where steps cannot run
// in separate cgroups.
func (s *localSlotSizer) readMemory() (*memoryUse, error) {
	if s.cgroups == nil {
		return nil, nil
	}
	free, err := s.reader.ReadFreeMemory()
	if err != nil {
		return nil, err
	}
	growth, err := s.running.stillToGrow(&s.estimates)
	if err != nil {
		return nil, err
	}
	return &memoryUse{free: free, growth: growth}, nil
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
func (r *resizing) limitToHeld(sema *slotSemaphore, slots int) {
	held := sema.LimitToHeld(slots)
	r.held = append(r.held, held...)
	r.semas = append(r.semas, &sizedSemaphore{sema: sema, slots: slots, granted: len(held)})
}

// fitToMemory adds the slots for the steps that fit in budget. The waiting
// steps are counted first, with the semaphores counted in turn, and then
// the steps still to come. A semaphore stops at a waiting step that does
// not fit, as the steps behind it get a slot only after it.
func (r *resizing) fitToMemory(budget *memoryBudget) {
	r.addInTurns(func(_ *sizedSemaphore, next *slotTicket) bool {
		return next != nil && budget.admit(next)
	})
	r.addInTurns(func(_ *sizedSemaphore, next *slotTicket) bool {
		return budget.admit(next)
	})
}

// keepProgress adds one slot to each semaphore without a slot in use, so
// that a step which does not fit in the free memory still runs alone. The
// semaphores remove each released slot, so without it, waiting steps of a
// semaphore whose last running step finished would get no slot until the
// next sizing that fits them.
func (r *resizing) keepProgress() {
	r.addInTurns(func(q *sizedSemaphore, _ *slotTicket) bool {
		return q.granted == 0
	})
}

// addUpTo adds slots to each semaphore up to its slots for count, at most
// n.
func (r *resizing) addUpTo(n int) {
	r.addInTurns(func(q *sizedSemaphore, _ *slotTicket) bool {
		return q.granted < n
	})
}

// addInTurns adds one slot per semaphore in turn, below its slots for
// count, while admit accepts the slot. admit gets the ticket of the waiting
// step that gets the slot, or nil while no step waits, as
// semaphore.Tagged.AddSlot passes it. So that each semaphore grows while
// memory is free, a semaphore gets a second slot only after every
// semaphore had a turn.
func (r *resizing) addInTurns(admit func(q *sizedSemaphore, next *slotTicket) bool) {
	for added := true; added; {
		added = false
		for _, q := range r.semas {
			if q.granted >= q.slots {
				continue
			}
			if q.sema.AddSlot(func(next *slotTicket) bool { return admit(q, next) }) {
				q.granted++
				added = true
			}
		}
	}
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
