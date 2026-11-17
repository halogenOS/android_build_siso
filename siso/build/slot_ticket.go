// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package build

import (
	"context"
	"errors"
	"time"

	"go.chromium.org/build/siso/machineresources"
	"go.chromium.org/build/siso/o11y/clog"
	"go.chromium.org/build/siso/stepcgroup"
	"go.chromium.org/build/siso/sync/semaphore"
)

// slotSemaphore is a semaphore of local steps, whose requests carry the
// tickets of the steps. With a sizer, every request has a ticket, which the
// admitters of the sizer read. Without a sizer, the tickets are nil.
type slotSemaphore = semaphore.Tagged[*slotTicket]

// newSlotSemaphore creates a slot semaphore with a name and capacity.
func newSlotSemaphore(name string, n int) *slotSemaphore {
	return semaphore.NewTagged[*slotTicket](name, n)
}

// errKilledToFreeMemory is the error of a local run that the freezer killed
// to free its memory, as slotTicket.finish returns it. The step runs again
// from the start.
var errKilledToFreeMemory = errors.New("siso killed the local run to free its memory")

// slotTicket follows one step from the moment it waits for a slot until it
// finished or stopped waiting.
type slotTicket struct {
	sizer *localSlotSizer
	step  slotStep
	// running is set from the start of the step until release.
	running *runningStep
	// first is whether the step is the first of its command to start, as
	// that command has no estimate.
	first bool
}

// slotPlace is the place of a waiting step: the semaphore it waits on, and
// its rank there.
type slotPlace struct {
	sema *slotSemaphore
	rank semaphore.Rank
}

// before reports whether p ranks before o in the same semaphore.
func (p slotPlace) before(o slotPlace) bool {
	return p.sema == o.sema && p.rank.Before(o.rank)
}

// newTicket returns the ticket for step, which waits for a slot. The ticket
// is the tag of the request for the slot. Call leave on the returned ticket
// once the step no longer waits or runs.
func (s *localSlotSizer) newTicket(step slotStep) *slotTicket {
	return &slotTicket{sizer: s, step: step}
}

// awaitEstimate waits until the step may wait for a slot: at once when the
// command of the step has an estimate, or when steps run without separate
// cgroups, and otherwise once the step of the command that runs first
// finished.
func (t *slotTicket) awaitEstimate(ctx context.Context) error {
	s := t.sizer
	for {
		s.mu.Lock()
		if s.cgroups == nil {
			s.mu.Unlock()
			return nil
		}
		done, first := s.gate.await(t.step, &s.estimates.memory)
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

// start marks that the step got a slot, and returns the cgroup to run it
// in, or nil when steps run in the cgroup of siso.
func (t *slotTicket) start(ctx context.Context) *stepcgroup.Cgroup {
	s := t.sizer
	s.mu.Lock()
	defer s.mu.Unlock()
	t.endHold(ctx)
	t.running = s.running.started(t.step, s.takeCgroup(ctx), s.estimates.cpu.estimate(t.step))
	s.setLevelAfterStart(ctx)
	return t.running.cgroup
}

// endHold ends the hold when it lasts for the step. t.sizer.mu must be
// held.
func (t *slotTicket) endHold(ctx context.Context) {
	s := t.sizer
	before := s.hold.held
	s.hold.end(t)
	s.logHoldChange(ctx, before)
}

// takeCgroup returns a cgroup for a step to run in, and nil when steps run
// in the cgroup of siso. s.mu must be held.
func (s *localSlotSizer) takeCgroup(ctx context.Context) *stepcgroup.Cgroup {
	if s.cgroups == nil {
		return nil
	}
	cgroup, err := s.cgroups.Take()
	if err != nil {
		clog.Warningf(ctx, "local slots: step runs without a separate cgroup: %v", err)
		return nil
	}
	return cgroup
}

// finish marks that the step finished its run, which used cpu and returned
// runErr, and saves the peak and the CPU time that it measured. The CPU
// time is saved over the run time without the time the step was frozen,
// as a frozen step uses no CPU. finish returns the time the step was frozen
// and the error of the run: errKilledToFreeMemory where the freezer killed
// the run to free its memory, and runErr otherwise. A killed run did not
// complete, so siso saves only its peak, which is the least that the next
// run needs, and the other steps of its command wait until it finishes, as
// firstStepGate describes. finish must be called before the step releases
// the slot.
func (t *slotTicket) finish(ctx context.Context, cpu *cpuUse, runErr error) (time.Duration, error) {
	s := t.sizer
	measured := stepUsage{peak: t.readPeak(ctx)}
	s.mu.Lock()
	// A run that completed before the freezer killed it does not run again.
	killed := runErr != nil && t.running.killedForMemory()
	frozen := t.release(ctx)
	if killed {
		runErr = errKilledToFreeMemory
	} else {
		t.endFirst()
	}
	if cpu != nil {
		measured.cpu = newCPUUse(cpu.cpuTime, cpu.runTime-frozen)
	}
	changed, ok := s.estimates.record(t.step, measured, runErr == nil)
	s.mu.Unlock()
	if ok {
		s.usageFile.record(ctx, t.step.output, changed)
	}
	return frozen, runErr
}

// release puts back the cgroup that the step ran in, once the freezer could
// thaw it, removes the step from the running steps, and returns the time
// that the step was frozen. The slots are sized once the step has released
// the slot it held, as localSlotSizer.slotReleased describes. s.mu must be
// held.
func (t *slotTicket) release(ctx context.Context) time.Duration {
	s := t.sizer
	running := t.running
	// Only a build whose steps run in separate cgroups has a freezer and
	// frozen steps.
	var thawErr error
	if running.frozen() {
		thawErr = s.freezer.ended(ctx, running)
	}
	if thawErr != nil {
		clog.Warningf(ctx, "local slots: the cgroup the step ran in is not reused: %v", thawErr)
	} else if running.cgroup != nil {
		s.cgroups.Put(running.cgroup)
	}
	s.running.ended(running)
	t.running = nil
	return running.frozenFor
}

// endFirst lets the other steps of the command wait for a slot when the
// step is the first of its command, as firstStepGate describes. t.sizer.mu
// must be held.
func (t *slotTicket) endFirst() {
	if t.first {
		t.sizer.gate.done(t.step.command)
		t.first = false
	}
}

// readPeak returns the most memory that the step used, and nil where it
// ran without a separate cgroup, the read failed, or the cgroup reports no
// memory used.
func (t *slotTicket) readPeak(ctx context.Context) *machineresources.Bytes {
	cgroup := t.running.cgroup
	if cgroup == nil {
		return nil
	}
	peak, err := cgroup.Peak()
	if err != nil {
		clog.Warningf(ctx, "local slots: %v", err)
		return nil
	}
	if peak == 0 {
		return nil
	}
	return &peak
}

// leave marks that the step no longer waits or runs, also when it stopped
// waiting without getting a slot.
func (t *slotTicket) leave(ctx context.Context) {
	s := t.sizer
	s.mu.Lock()
	defer s.mu.Unlock()
	t.endHold(ctx)
	t.endFirst()
}
