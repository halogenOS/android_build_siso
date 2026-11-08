// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package build

import (
	"context"

	"go.chromium.org/build/siso/machineresources"
	"go.chromium.org/build/siso/o11y/clog"
	"go.chromium.org/build/siso/stepcgroup"
	"go.chromium.org/build/siso/sync/semaphore"
)

// slotSemaphore is a semaphore of local steps, whose requests carry the
// tickets of the steps. Without a sizer, the tickets are nil.
type slotSemaphore = semaphore.Tagged[*slotTicket]

// newSlotSemaphore creates a slot semaphore with a name and capacity.
func newSlotSemaphore(name string, n int) *slotSemaphore {
	return semaphore.NewTagged[*slotTicket](name, n)
}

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
		done, first := s.gate.await(t.step, &s.estimates)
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
	t.running = s.running.started(t.step, s.takeCgroup(ctx))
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

// finish marks that the step finished its run, which returned runErr, and
// saves the peak that it measured. It must be called before the step
// releases the slot.
func (t *slotTicket) finish(ctx context.Context, runErr error) {
	s := t.sizer
	peak, measured := t.readPeak(ctx)
	s.mu.Lock()
	recorded, changed := t.release(peak, measured, runErr == nil)
	s.mu.Unlock()
	if changed {
		s.peaks.record(ctx, t.step.output, recorded)
	}
}

// release puts back the cgroup that the step ran in, removes the step from
// the running steps and sets the peak it measured. The slots are sized once
// the step has released the slot it held, as localSlotSizer.slotReleased
// describes. It returns the peak recorded for the step and true when it
// changed. s.mu must be held.
func (t *slotTicket) release(peak machineresources.Bytes, measured, completed bool) (machineresources.Bytes, bool) {
	s := t.sizer
	if cgroup := t.running.cgroup; cgroup != nil {
		s.cgroups.Put(cgroup)
	}
	s.running.ended(t.running)
	t.running = nil
	recorded, changed := machineresources.Bytes(0), false
	if measured {
		recorded, changed = s.estimates.measured(t.step, peak, completed)
	}
	if t.first {
		s.gate.done(t.step.command)
		t.first = false
	}
	return recorded, changed
}

// readPeak returns the most memory that the step used, and false where it
// ran without a separate cgroup, the read failed, or the cgroup reports no
// memory used.
func (t *slotTicket) readPeak(ctx context.Context) (machineresources.Bytes, bool) {
	cgroup := t.running.cgroup
	if cgroup == nil {
		return 0, false
	}
	peak, err := cgroup.Peak()
	if err != nil {
		clog.Warningf(ctx, "local slots: %v", err)
		return 0, false
	}
	return peak, peak > 0
}

// leave marks that the step no longer waits or runs, also when it stopped
// waiting without getting a slot.
func (t *slotTicket) leave(ctx context.Context) {
	s := t.sizer
	s.mu.Lock()
	defer s.mu.Unlock()
	t.endHold(ctx)
	if t.first {
		s.gate.done(t.step.command)
		t.first = false
	}
}
