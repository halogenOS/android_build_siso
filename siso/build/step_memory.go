// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package build

import (
	"go.chromium.org/build/siso/machineresources"
)

// stepMemory estimates the memory that local steps need, by the Ninja rule
// they run. The estimate of a rule is the most memory that a step of the
// rule used in the build. A rule without a finished step gets the largest
// estimate of any rule. Until a step of a rule finished, the other steps of
// the rule wait for it, so many steps of a rule that needs more memory than
// any rule before do not start at once.
type stepMemory struct {
	byRule map[string]machineresources.Bytes
	// firstSteps are closed when the step of a rule without an estimate
	// that runs first finished, by rule.
	firstSteps map[string]chan struct{}
	// largest is the largest estimate of any rule.
	largest machineresources.Bytes
	// committed is the sum of the estimates of the running steps, as
	// they were when each of them started.
	committed machineresources.Bytes
	// running is the number of running steps.
	running int
}

// stepQueue is the queue of the steps that wait for a slot of one
// semaphore.
type stepQueue struct {
	held  int // slots held, by running steps and steps about to start
	slots int // the most slots that may be held
	// next are the estimates of the waiting steps that get a slot next,
	// in the order in which they get it.
	next []machineresources.Bytes
}

func newStepMemory() stepMemory {
	return stepMemory{
		byRule:     make(map[string]machineresources.Bytes),
		firstSteps: make(map[string]chan struct{}),
	}
}

// estimate returns the estimate of rule.
func (m *stepMemory) estimate(rule string) machineresources.Bytes {
	if e, ok := m.byRule[rule]; ok {
		return e
	}
	return m.largest
}

// firstStepOf returns a channel to wait on before a step of rule may wait
// for a slot, and nil when it may wait for a slot now. A step of a rule
// without an estimate that gets nil runs first, and must call
// firstStepDone once it finished.
func (m *stepMemory) firstStepOf(rule string) (<-chan struct{}, bool) {
	if _, ok := m.byRule[rule]; ok {
		return nil, false
	}
	if done, ok := m.firstSteps[rule]; ok {
		return done, false
	}
	m.firstSteps[rule] = make(chan struct{})
	return nil, true
}

// firstStepDone lets the steps of rule that wait for its first step go on.
func (m *stepMemory) firstStepDone(rule string) {
	if done, ok := m.firstSteps[rule]; ok {
		close(done)
		delete(m.firstSteps, rule)
	}
}

// started records that a step of rule got a slot, and returns the
// estimate committed for it.
func (m *stepMemory) started(rule string) machineresources.Bytes {
	e := m.estimate(rule)
	m.committed += e
	m.running++
	return e
}

// finished records the most memory that a step of rule used, which had
// committed when it started.
func (m *stepMemory) finished(rule string, committed, peak machineresources.Bytes) {
	m.committed -= committed
	m.running--
	if peak > m.byRule[rule] {
		m.byRule[rule] = peak
		m.largest = max(m.largest, peak)
	}
}

// stepsFitting returns, for each of queues, the most steps that fit in free
// memory, the steps holding its slots included, and false while no step has
// finished, so no estimate exists. used is the memory that the running steps
// use now. Each running step may still grow to its estimate, so the growth
// left to them is held back from free. The steps that got a slot and did not
// start yet are held back at the largest estimate, as their rules are not
// known here.
//
// The waiting steps take turns first, in the order of their queues, and
// then the steps still to come, at the largest estimate. A queue stops at a
// waiting step that does not fit, as the steps behind it get a slot only
// after it. As no estimate is above the largest, no step to come fits in
// such a queue either.
func (m *stepMemory) stepsFitting(free, used machineresources.Bytes, queues []stepQueue) ([]int, bool) {
	if m.largest == 0 {
		return nil, false
	}
	fitting := make([]int, 0, len(queues))
	granted := 0
	for _, q := range queues {
		fitting = append(fitting, q.held)
		granted += q.held
	}
	reserved := m.committed - min(m.committed, used) + machineresources.Bytes(max(0, granted-m.running))*m.largest
	left := free - min(free, reserved)
	left = takeTurns(left, queues, fitting, func(q stepQueue, fitting int) (machineresources.Bytes, bool) {
		if waiting := fitting - q.held; waiting < len(q.next) {
			return q.next[waiting], true
		}
		return 0, false
	})
	takeTurns(left, queues, fitting, func(stepQueue, int) (machineresources.Bytes, bool) {
		return m.largest, true
	})
	return fitting, true
}

// takeTurns lets each of queues in turn add one step to its count in
// fitting, at the estimate that next returns for its count, while the step
// fits in left and the queue has a free slot. A queue for which next
// returns false adds no more steps. It returns the memory left. So that
// each queue grows while memory is free, no queue adds a second step before
// every queue had its turn.
func takeTurns(left machineresources.Bytes, queues []stepQueue, fitting []int, next func(q stepQueue, fitting int) (machineresources.Bytes, bool)) machineresources.Bytes {
	// The memory left only shrinks, so a step that did not fit in one turn
	// does not fit in a later one.
	for added := true; added; {
		added = false
		for i, q := range queues {
			if fitting[i] >= q.slots {
				continue
			}
			estimate, ok := next(q, fitting[i])
			if !ok || estimate > left {
				continue
			}
			left -= estimate
			fitting[i]++
			added = true
		}
	}
	return left
}
