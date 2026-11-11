// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package build

import (
	"fmt"

	"go.chromium.org/build/siso/sync/semaphore"
)

// sizedSemaphore is the local semaphore or the semaphore of a pool, with
// its slots for the ceiling, while the sizer sets its capacity.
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
	// granted is the number of slots in use and added, over all
	// semaphores.
	granted int
	// threads are the blocking threads reserved for the slots. A slot is
	// added only with a thread reserved for it, except by keepProgress.
	threads *slotThreads
	// cpu is the CPUs left for the steps that get a slot next, and nil
	// where the CPUs set no limit, as localSlotSizer.cpuRoomAfter
	// describes.
	cpu *cpuRoom
}

// limitToHeld limits the capacity of sema to the slots in use, at most
// slots, and adds sema to the semaphores that r sets.
func (r *resizing) limitToHeld(sema *slotSemaphore, slots int) {
	held := sema.LimitToHeld(slots)
	r.held = append(r.held, held...)
	r.granted += len(held)
	r.semas = append(r.semas, &sizedSemaphore{sema: sema, slots: slots, granted: len(held)})
}

// fitToMemory adds the slots for the steps that fit in budget while CPUs
// are left. The waiting steps are counted first, with the semaphores
// counted in turn, and then the steps still to come. A semaphore passes
// over a waiting step that does not fit, and calls fitWaiting for the
// steps behind it, as memoryBudget.fitWaiting describes.
func (r *resizing) fitToMemory(budget *memoryBudget) {
	r.addInTurns(func(q *sizedSemaphore) semaphore.Admitter[*slotTicket] {
		return r.limitedByCPU(waitingStepAdmitter{sema: q.sema, budget: budget})
	})
	r.addInTurns(func(*sizedSemaphore) semaphore.Admitter[*slotTicket] {
		return r.limitedByCPU(comingStepAdmitter{budget: budget})
	})
}

// keepProgress adds one slot to each semaphore without a slot in use, so
// that a step which does not fit in the free memory or the CPUs left still
// runs alone. The semaphores remove each released slot, so without it,
// waiting steps of a semaphore whose last running step finished would get
// no slot until the next sizing that fits them. Progress comes before the
// share of blocking threads, so the slot is added without a reserved
// thread.
func (r *resizing) keepProgress() {
	for _, q := range r.semas {
		if q.granted == 0 && q.slots > 0 && q.sema.AddSlot(countAdmitter{}) {
			q.granted++
			r.granted++
		}
	}
}

// addUpToCeiling adds slots to each semaphore up to its slots for the
// ceiling while CPUs are left.
func (r *resizing) addUpToCeiling() {
	r.addInTurns(func(*sizedSemaphore) semaphore.Admitter[*slotTicket] {
		return r.limitedByCPU(countAdmitter{})
	})
}

// addInTurns adds one slot per semaphore in turn, below its slots for the
// ceiling, while the admitter that admitterFor returns for the semaphore
// admits a step for the slot and a blocking thread can be reserved for it.
// So that each semaphore grows while memory is free, a semaphore gets a
// second slot only after every semaphore had a turn.
func (r *resizing) addInTurns(admitterFor func(q *sizedSemaphore) semaphore.Admitter[*slotTicket]) {
	for added := true; added; {
		added = false
		for _, q := range r.semas {
			if q.granted >= q.slots {
				continue
			}
			if !r.threads.cover(r.granted + 1) {
				return
			}
			if q.sema.AddSlot(admitterFor(q)) {
				q.granted++
				r.granted++
				added = true
			}
		}
	}
}

// cpuLeft reports whether CPUs are left for one more step, also where they
// set no limit.
func (r *resizing) cpuLeft() bool {
	return r.cpu == nil || r.cpu.admits()
}

// limitedByCPU returns admitter, limited to the CPUs left where they set a
// limit.
func (r *resizing) limitedByCPU(admitter semaphore.Admitter[*slotTicket]) semaphore.Admitter[*slotTicket] {
	if r.cpu == nil {
		return admitter
	}
	return cpuLimitedAdmitter{Admitter: admitter, room: r.cpu}
}

// cpuLimitedAdmitter is an Admitter that admits a step or adds a free slot
// only while CPUs are left in room, and subtracts what the step that gets
// the slot is expected to use.
type cpuLimitedAdmitter struct {
	semaphore.Admitter[*slotTicket]
	room *cpuRoom
}

var _ semaphore.Admitter[*slotTicket] = cpuLimitedAdmitter{}

func (a cpuLimitedAdmitter) Waiting(ticket *slotTicket, rank semaphore.Rank) semaphore.Admission {
	if !a.room.admits() {
		return semaphore.Refuse
	}
	return a.Admitter.Waiting(ticket, rank)
}

func (a cpuLimitedAdmitter) Granted(ticket *slotTicket, rank semaphore.Rank) {
	a.room.take(ticket.step)
	a.Admitter.Granted(ticket, rank)
}

func (a cpuLimitedAdmitter) FreeSlot() bool {
	if !a.room.admits() || !a.Admitter.FreeSlot() {
		return false
	}
	a.room.takeComing()
	return true
}

// waitingStepAdmitter admits the waiting steps of sema that fit in budget,
// and adds no free slot.
type waitingStepAdmitter struct {
	sema   *slotSemaphore
	budget *memoryBudget
}

var _ semaphore.Admitter[*slotTicket] = waitingStepAdmitter{}

func (a waitingStepAdmitter) Waiting(ticket *slotTicket, rank semaphore.Rank) semaphore.Admission {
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

// countAdmitter admits the next waiting step, or adds a free slot, so that
// the slots are limited only by their count.
type countAdmitter struct{}

var _ semaphore.Admitter[*slotTicket] = countAdmitter{}

func (countAdmitter) Waiting(*slotTicket, semaphore.Rank) semaphore.Admission {
	return semaphore.Admit
}

func (countAdmitter) Granted(*slotTicket, semaphore.Rank) {}

func (countAdmitter) FreeSlot() bool { return true }
