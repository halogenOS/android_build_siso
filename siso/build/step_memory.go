// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package build

import (
	"maps"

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
	// running is the number of running steps, by the Ninja rule they run.
	running map[string]int
}

// memoryUse is the memory read at one moment.
type memoryUse struct {
	free machineresources.Bytes
	// used is the memory that the running steps use.
	used machineresources.Bytes
}

// memoryBudget is the free memory left for the steps that get a slot next.
type memoryBudget struct {
	memory *stepMemory
	left   machineresources.Bytes
}

func newStepMemory() stepMemory {
	return stepMemory{
		byRule:     make(map[string]machineresources.Bytes),
		firstSteps: make(map[string]chan struct{}),
		running:    make(map[string]int),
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

// started records that a step running rule got a slot, and returns the
// estimate committed for it.
func (m *stepMemory) started(rule string) machineresources.Bytes {
	e := m.estimate(rule)
	m.committed += e
	m.running[rule]++
	return e
}

// finished records the most memory that a step of rule used, which had
// committed when it started.
func (m *stepMemory) finished(rule string, committed, peak machineresources.Bytes) {
	m.committed -= committed
	if m.running[rule]--; m.running[rule] == 0 {
		delete(m.running, rule)
	}
	if peak > m.byRule[rule] {
		m.byRule[rule] = peak
		m.largest = max(m.largest, peak)
	}
}

// budget returns the free memory left for the steps that get a slot next,
// and false until a step has finished, because only a finished step sets an
// estimate. held are the Ninja rules run by the steps that got a slot, one
// for each slot. Each running step may still grow to the estimate for the
// rule it runs, so the growth still to come is subtracted from the free
// memory. Each step that got a slot and did not start yet is subtracted at
// the estimate for the rule it runs.
func (m *stepMemory) budget(now memoryUse, held []string) (memoryBudget, bool) {
	if m.largest == 0 {
		return memoryBudget{}, false
	}
	reserved := m.committed - min(m.committed, now.used)
	started := maps.Clone(m.running)
	for _, rule := range held {
		if started[rule] > 0 {
			started[rule]--
			continue
		}
		reserved += m.estimate(rule)
	}
	return memoryBudget{memory: m, left: now.free - min(now.free, reserved)}, true
}

// admit reports whether the step that gets a slot next fits in the memory
// left, and subtracts the estimate for the step when it fits. A waiting
// step counts at the estimate for rule. A step still to come, for which
// waits is false, counts at the largest estimate, as it may run any rule.
func (b *memoryBudget) admit(rule string, waits bool) bool {
	e := b.memory.largest
	if waits {
		e = b.memory.estimate(rule)
	}
	if e > b.left {
		return false
	}
	b.left -= e
	return true
}
