// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package build

import (
	"fmt"

	"go.chromium.org/build/siso/sync/semaphore"
)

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

// limitToHeld limits the capacity of sema to the slots in use, at most
// slots, and adds sema to the semaphores that r sets.
func (r *resizing) limitToHeld(sema *slotSemaphore, slots int) {
	held := sema.LimitToHeld(slots)
	r.held = append(r.held, held...)
	r.semas = append(r.semas, &sizedSemaphore{sema: sema, slots: slots, granted: len(held)})
}

// fitToMemory adds the slots for the steps that fit in budget. The waiting
// steps are counted first, with the semaphores counted in turn, and then
// the steps still to come. A semaphore passes over a waiting step that does
// not fit, and asks about the steps behind it, as memoryBudget.fitWaiting
// describes.
func (r *resizing) fitToMemory(budget *memoryBudget) {
	r.addInTurns(func(q *sizedSemaphore) semaphore.Admitter[*slotTicket] {
		return waitingStepAdmitter{sema: q.sema, budget: budget}
	})
	r.addInTurns(func(*sizedSemaphore) semaphore.Admitter[*slotTicket] {
		return comingStepAdmitter{budget: budget}
	})
}

// keepProgress adds one slot to each semaphore without a slot in use, so
// that a step which does not fit in the free memory still runs alone. The
// semaphores remove each released slot, so without it, waiting steps of a
// semaphore whose last running step finished would get no slot until the
// next sizing that fits them.
func (r *resizing) keepProgress() {
	r.addInTurns(func(q *sizedSemaphore) semaphore.Admitter[*slotTicket] {
		return countAdmitter{admit: q.granted == 0}
	})
}

// addUpTo adds slots to each semaphore up to its slots for count, at most
// n.
func (r *resizing) addUpTo(n int) {
	r.addInTurns(func(q *sizedSemaphore) semaphore.Admitter[*slotTicket] {
		return countAdmitter{admit: q.granted < n}
	})
}

// addInTurns adds one slot per semaphore in turn, below its slots for
// count, while the admitter that admitterFor returns for the semaphore
// admits a step for the slot. So that each semaphore grows while memory is
// free, a semaphore gets a second slot only after every semaphore had a
// turn.
func (r *resizing) addInTurns(admitterFor func(q *sizedSemaphore) semaphore.Admitter[*slotTicket]) {
	for added := true; added; {
		added = false
		for _, q := range r.semas {
			if q.granted >= q.slots {
				continue
			}
			if q.sema.AddSlot(admitterFor(q)) {
				q.granted++
				added = true
			}
		}
	}
}

// waitingStepAdmitter admits the waiting steps of sema that fit in budget,
// and adds no free slot.
type waitingStepAdmitter struct {
	sema   *slotSemaphore
	budget *memoryBudget
}

var _ semaphore.Admitter[*slotTicket] = waitingStepAdmitter{}

// Waiting refuses a request without a ticket. The sizer makes a ticket for
// every step that waits on its semaphores, and such a request gets a slot
// only from keepProgress.
func (a waitingStepAdmitter) Waiting(ticket *slotTicket, rank semaphore.Rank) semaphore.Admission {
	if ticket == nil {
		return semaphore.Refuse
	}
	switch fit := a.budget.fitWaiting(ticket, slotPlace{sema: a.sema, rank: rank}); fit {
	case stepFits:
		return semaphore.Admit
	case stepDoesNotFit:
		return semaphore.PassOver
	case noStepFits:
		return semaphore.Refuse
	default:
		panic(fmt.Sprintf("local slots: fitWaiting returned an unknown fit %v", fit))
	}
}

func (a waitingStepAdmitter) Granted(ticket *slotTicket, rank semaphore.Rank) {
	a.budget.take(ticket, slotPlace{sema: a.sema, rank: rank})
}

func (waitingStepAdmitter) FreeSlot() bool { return false }

// comingStepAdmitter adds a free slot for a step still to come when it fits
// in budget. The waiting steps were asked before, so it refuses them.
type comingStepAdmitter struct {
	budget *memoryBudget
}

var _ semaphore.Admitter[*slotTicket] = comingStepAdmitter{}

func (comingStepAdmitter) Waiting(*slotTicket, semaphore.Rank) semaphore.Admission {
	return semaphore.Refuse
}

func (comingStepAdmitter) Granted(*slotTicket, semaphore.Rank) {}

func (a comingStepAdmitter) FreeSlot() bool { return a.budget.takeComing() }

// countAdmitter admits the next waiting step, or adds a free slot, when
// admit is set.
type countAdmitter struct {
	admit bool
}

var _ semaphore.Admitter[*slotTicket] = countAdmitter{}

func (a countAdmitter) Waiting(*slotTicket, semaphore.Rank) semaphore.Admission {
	if a.admit {
		return semaphore.Admit
	}
	return semaphore.Refuse
}

func (countAdmitter) Granted(*slotTicket, semaphore.Rank) {}

func (a countAdmitter) FreeSlot() bool { return a.admit }
