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
	// waiting counts the steps waiting for a slot, by rule.
	waiting map[string]int
	// committed is the sum of the estimates of the running steps, as
	// they were when each of them started.
	committed machineresources.Bytes
	// running is the number of running steps.
	running int
}

func newStepMemory() stepMemory {
	return stepMemory{
		byRule:     make(map[string]machineresources.Bytes),
		firstSteps: make(map[string]chan struct{}),
		waiting:    make(map[string]int),
	}
}

// estimate returns the estimate of rule.
func (m *stepMemory) estimate(rule string) machineresources.Bytes {
	if e, ok := m.byRule[rule]; ok {
		return e
	}
	return m.largest
}

// queued records a step of rule that waits for a slot.
func (m *stepMemory) queued(rule string) {
	m.waiting[rule]++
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

// left records that a waiting step of rule stopped waiting.
func (m *stepMemory) left(rule string) {
	if m.waiting[rule]--; m.waiting[rule] == 0 {
		delete(m.waiting, rule)
	}
}

// started records that a waiting step of rule got a slot, and returns the
// estimate committed for it.
func (m *stepMemory) started(rule string) machineresources.Bytes {
	m.left(rule)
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

// newSteps returns how many more steps fit in free memory at the estimate
// of the largest waiting rule, and false while no step has finished, so no
// estimate exists. used is the memory that the running steps use now. Each
// running step may still grow to its estimate, so the growth left to them
// is held back from free. granted is the number of slots held, which
// includes steps that got a slot and did not start yet. The estimate of a
// waiting step is held back for each of them.
func (m *stepMemory) newSteps(free, used machineresources.Bytes, granted int) (int, bool) {
	if m.largest == 0 {
		return 0, false
	}
	// With no step waiting, the largest estimate of any rule sizes the
	// steps to come.
	next := m.largest
	if len(m.waiting) > 0 {
		next = 0
		for rule := range m.waiting {
			next = max(next, m.estimate(rule))
		}
	}
	held := m.committed - min(m.committed, used) + machineresources.Bytes(max(0, granted-m.running))*next
	room := free - min(free, held)
	return int(room / next), true
}
