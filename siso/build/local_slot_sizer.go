// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package build

import (
	"context"
	"errors"
	"iter"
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
// It reads CPU usage and runqueue wait on the interval given by
// readingInterval, and then sizes the slots against the CPUs available to
// this process. Each waiting step counts with the CPUs that it, or else
// earlier steps running the same command, used on average while they ran,
// and a step without a record with the runnable tasks per held slot in the
// readings. Waiting steps get slots while CPUs are left, with each
// expectation scaled to the tasks that the latest reading shows, as
// slotMeasurement.tasksPerExpectedCPU describes.
//
// Each step runs in a separate cgroup, which reports the most memory the
// step used. Each time a step finishes, and each time the kernel reports
// that memory reached a cgroup limit, it limits the slots of each semaphore
// to the waiting steps that fit in the free memory, in rank order, by the
// memory that each step used when it last ran, or else the root-mean-square
// peak of earlier steps running the same command on other files. A step
// that does not fit is passed over, and the memory that becomes free is
// held for it, as memoryHold describes.
// It also sizes the slots again when a step begins to wait while the slots
// are below the ceiling, as stepQueued describes. The peaks and the CPU
// time of the steps are saved in a file read by the next build.
// Where steps cannot run in separate cgroups, or the CPUs cannot be read,
// the slots do not grow above the start count.
type localSlotSizer struct {
	reader     *machineresources.Reader
	most       int // the most local slots a build may reach
	initial    int // local slots at the start of a build
	local      *slotSemaphore
	cgroupRoot *stepcgroup.Root // see LocalSizing
	usageFile  *StepUsageFile   // see newLocalSlotSizer

	mu    sync.Mutex
	pools []sizedPool
	// threads are the blocking threads reserved for the slots of the
	// local semaphore and the pools.
	threads   slotThreads
	estimates stepRecords
	gate      firstStepGate
	running   runningSteps
	hold      memoryHold
	// reading is the latest CPU reading, and nil before the first one or
	// after two failed readings in a row.
	reading *slotMeasurement
	// roomLeft is whether the latest sizing left CPUs and free memory for
	// one more step, as stepQueued describes.
	roomLeft bool
	// sizeRequests holds at most one request to size the slots again,
	// made by a step that began to wait, until sizeOnRequest takes it, as
	// stepQueued describes. It is nil outside a build.
	sizeRequests chan struct{}
	// cgroups are the cgroups the steps run in. It is nil when steps
	// cannot run in separate cgroups.
	cgroups *stepcgroup.Pool

	cpuFailures    readingFailures
	memoryFailures readingFailures

	// stopCPU stops watchCPU when closed.
	stopCPU         chan struct{}
	events          *machineresources.MemoryEvents
	watching        sync.WaitGroup
	sizingOnRequest sync.WaitGroup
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

// newLocalSlotSizer returns the sizer of local. It saves the usage it
// measures in usageFile.
func newLocalSlotSizer(local *slotSemaphore, sizing LocalSizing, usageFile *StepUsageFile) *localSlotSizer {
	return &localSlotSizer{
		reader:     sizing.reader,
		most:       sizing.most,
		initial:    local.Capacity(),
		local:      local,
		cgroupRoot: sizing.cgroupRoot,
		usageFile:  usageFile,
	}
}

// start starts sizing the local slots and pools for one build, starting
// from the usage in recorded.
func (s *localSlotSizer) start(ctx context.Context, pools []sizedPool, recorded []recordedStep) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pools = pools
	if s.cgroupRoot != nil {
		cgroups, err := s.cgroupRoot.OpenPool()
		if err != nil {
			clog.Warningf(ctx, "local slots are at most %d, as the memory of each step cannot be measured: %v", s.initial, err)
		}
		s.cgroups = cgroups
	}
	s.estimates = newStepRecords(recorded)
	s.gate = newFirstStepGate()
	s.running = runningSteps{}
	s.hold = memoryHold{}
	s.reading = nil
	s.roomLeft = true
	// The semaphores start with the slots for the start count.
	s.threads.keepFor(s.blockingThreads(s.initial))
	for sema := range s.semaphores(s.initial) {
		sema.RemoveReleasedSlots(func() { s.slotReleased(ctx) })
	}
	requests := make(chan struct{}, 1)
	s.sizeRequests = requests
	s.sizingOnRequest.Go(func() {
		s.sizeOnRequest(ctx, requests)
	})
	stopCPU := make(chan struct{})
	s.stopCPU = stopCPU
	s.watching.Go(func() {
		s.watchCPU(ctx, stopCPU)
	})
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
	clog.Infof(ctx, "local slots start at %d, sized up to %d from %.1f CPUs and the free memory", s.initial, s.most, s.reader.CPUs())
}

// stop stops sizing and returns the reserved threads.
func (s *localSlotSizer) stop(ctx context.Context) {
	close(s.stopCPU)
	if s.events != nil {
		if err := s.events.Interrupt(); err != nil {
			clog.Warningf(ctx, "local slots: %v", err)
		}
	}
	s.watching.Wait()
	if s.events != nil {
		if err := s.events.Close(); err != nil {
			clog.Warningf(ctx, "local slots: could not close the memory events: %v", err)
		}
		s.events = nil
	}
	// sizeOnRequest takes the lock to see that the build ended, so it is
	// waited for once the lock is released.
	defer s.sizingOnRequest.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	close(s.sizeRequests)
	s.sizeRequests = nil
	for sema := range s.semaphores(s.ceiling()) {
		sema.RemoveReleasedSlots(nil)
	}
	s.threads.keepFor(0)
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
		s.sizeSlots(ctx)
		s.mu.Unlock()
	}
}

// semaphores returns the local semaphore and the semaphores of the pools,
// each with its slots for count local slots.
func (s *localSlotSizer) semaphores(count int) iter.Seq2[*slotSemaphore, int] {
	return func(yield func(*slotSemaphore, int) bool) {
		if !yield(s.local, count) {
			return
		}
		for _, p := range s.pools {
			if !yield(p.slots, p.slotsFor(count)) {
				return
			}
		}
	}
}

// building reports whether a build is sized: from start until stop. A
// semaphore calls the hooks of the sizer without its lock held, so a hook
// can run after stop, and then sizes nothing. s.mu must be held.
func (s *localSlotSizer) building() bool {
	return s.sizeRequests != nil
}

// slotReleased sizes the slots after a step released a slot. The semaphore
// removed that slot, so each waiting step gets a slot only once the estimate
// set for it fits in the free memory and CPUs are left.
func (s *localSlotSizer) slotReleased(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.building() {
		return
	}
	s.sizeSlots(ctx)
}

// stepQueued asks sizeOnRequest to size the slots again for a step that
// began to wait for a slot of sema as w, while sema has fewer slots than
// its slots for the ceiling and the latest sizing left room for one more
// step, so that the step does not wait for another step to finish while
// memory is free. Room that becomes free later is found by the sizing that
// follows each released slot, CPU reading and memory event. A request made
// while another one is pending adds nothing: sizeOnRequest walks the
// waiting steps only after it took the pending request, so that request
// also covers the step.
func (s *localSlotSizer) stepQueued(sema *slotSemaphore, w semaphore.Waiter) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.building() || !w.Waiting() || !s.roomLeft || !s.belowCeiling(sema) {
		return
	}
	select {
	case s.sizeRequests <- struct{}{}:
	default:
	}
}

// belowCeiling reports whether sema is set by the sizer and has fewer slots
// than its slots for the ceiling. s.mu must be held.
func (s *localSlotSizer) belowCeiling(sema *slotSemaphore) bool {
	for sized, slots := range s.semaphores(s.ceiling()) {
		if sized == sema {
			return sema.Capacity() < slots
		}
	}
	return false
}

// sizeOnRequest sizes the slots for each request that it takes from
// requests, until stop closes requests.
func (s *localSlotSizer) sizeOnRequest(ctx context.Context, requests <-chan struct{}) {
	for range requests {
		s.mu.Lock()
		if s.building() {
			s.sizeSlots(ctx)
		}
		s.mu.Unlock()
	}
}

// sizeSlots sets the capacities of the semaphores to the slots in use and
// adds slots for the waiting steps that fit in the free memory while CPUs
// are left, at most up to the ceiling. While no command has an estimate,
// and where steps cannot run in separate cgroups, no capacity grows above
// the start count. After a failed memory reading, the capacities are left
// at the slots in use. Whatever was read, each semaphore without a slot in
// use then gets one, as keepProgress describes.
func (s *localSlotSizer) sizeSlots(ctx context.Context) {
	previous := s.local.Capacity()
	held := s.hold.held
	r := s.limitToHeld()
	now, err := s.readMemory()
	budget, measured := memoryBudget{}, false
	if err != nil {
		s.memoryReadFailed(ctx, err)
	} else {
		s.memoryFailures.succeeded()
		budget, measured = s.addSlotsForMemory(&r, now)
	}
	s.roomLeft = r.cpuLeft() && (!measured || budget.fitsSmallest())
	r.keepProgress()
	// Threads reserved for slots that were not added are returned, and
	// the slots that keepProgress added get theirs where the share allows.
	s.threads.keepFor(r.granted)
	ceiling := s.ceiling()
	switch capacity := s.local.Capacity(); {
	case capacity == previous:
	case err != nil:
		clog.Infof(ctx, "local slots %d -> %d of %d, as the free memory could not be read", previous, capacity, ceiling)
	case measured:
		clog.Infof(ctx, "local slots %d -> %d of %d to fit the free memory and the CPUs, with %d MiB left for the steps to start",
			previous, capacity, ceiling, budget.left.MiB())
	default:
		clog.Infof(ctx, "local slots %d -> %d of %d, as the memory used by the steps is not measured", previous, capacity, ceiling)
	}
	s.logHoldChange(ctx, held)
}

// logHoldChange logs the end of the hold for before, the step held for
// until now, and the start of the hold that lasts now, where they differ.
// s.mu must be held.
func (s *localSlotSizer) logHoldChange(ctx context.Context, before *heldStep) {
	now := s.hold.held
	if now == before {
		return
	}
	if before != nil {
		clog.Infof(ctx, "local slots: memory is no longer held for %s, with %d MiB left over for the other steps",
			before.ticket.step.output, before.leftOver.MiB())
	}
	if now != nil {
		clog.Infof(ctx, "local slots: memory that becomes free is held for %s, which needs %d MiB, with %d MiB left over for the other steps",
			now.ticket.step.output, s.estimates.memory.estimate(now.ticket.step).MiB(), now.leftOver.MiB())
	}
}

// addSlotsForMemory adds the slots for the steps that fit in the free memory
// read in now while CPUs are left, and returns the budget left and true.
// While no command has an estimate, and where steps cannot run in separate
// cgroups, which leaves now nil, it adds slots up to the start count while
// CPUs are left, and returns false.
func (s *localSlotSizer) addSlotsForMemory(r *resizing, now *memoryUse) (memoryBudget, bool) {
	if now != nil {
		if budget, measured := s.budget(*now, r.held); measured {
			r.fitToMemory(&budget)
			return budget, true
		}
	}
	r.addUpToCeiling()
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
// and false while no command has an estimate. held are the tickets for the
// steps that got the slots in use. The memory that the running steps may
// still take is subtracted from the free memory. Each step that got a slot
// and did not start yet is subtracted at the estimate set for it.
func (s *localSlotSizer) budget(now memoryUse, held []*slotTicket) (memoryBudget, bool) {
	if !s.estimates.memory.hasEstimates() {
		return memoryBudget{}, false
	}
	var notStarted machineresources.Bytes
	for _, t := range held {
		if t.running == nil {
			notStarted += s.estimates.memory.estimate(t.step)
		}
	}
	return newMemoryBudget(&s.estimates.memory, &s.hold, now, notStarted), true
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
	growth, used, err := s.running.readUse(&s.estimates.memory)
	if err != nil {
		return nil, err
	}
	return &memoryUse{free: free, growth: growth, used: used}, nil
}

// limitToHeld limits the capacity of the local semaphore and of each pool
// to the slots in use, at most the slots for the ceiling, and returns the
// resizing that adds slots from there, with the CPUs left after the steps
// in those slots. s.mu must be held.
func (s *localSlotSizer) limitToHeld() resizing {
	r := resizing{threads: &s.threads}
	for sema, slots := range s.semaphores(s.ceiling()) {
		r.limitToHeld(sema, slots)
	}
	r.cpu = s.cpuRoomAfter(r.held)
	return r
}

// ceiling returns the most local slots that sizeSlots can grant: the most
// a build may reach where the CPUs are read, the memory used by each step
// is measured and a command has an estimate, and the start count otherwise,
// as addSlotsForMemory and cpuRoom describe. s.mu must be held.
func (s *localSlotSizer) ceiling() int {
	if s.reading != nil && s.cgroups != nil && s.estimates.memory.hasEstimates() {
		return s.most
	}
	return s.initial
}

// blockingThreads returns the threads that steps in count local slots and
// in the pools that follow them block.
func (s *localSlotSizer) blockingThreads(count int) int {
	threads := 0
	for _, slots := range s.semaphores(count) {
		threads += slots
	}
	return threads
}

// slotThreads are the blocking threads reserved for the slots of the
// sized semaphores, as a step in a slot blocks one thread while it runs.
type slotThreads struct {
	reserved int
}

// keepFor reserves or returns threads so that n are reserved, or as many
// as the share of blocking threads allows.
func (t *slotThreads) keepFor(n int) {
	if missing := n - t.reserved; missing > 0 {
		t.reserved += runtimex.ReserveBlockingThreads(missing)
	} else {
		runtimex.ReleaseBlockingThreads(-missing)
		t.reserved = n
	}
}

// cover reserves threads for n slots where the share allows, and reports
// whether n are reserved.
func (t *slotThreads) cover(n int) bool {
	t.keepFor(max(n, t.reserved))
	return t.reserved >= n
}
