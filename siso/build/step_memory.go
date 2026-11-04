// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package build

import (
	"maps"

	"go.chromium.org/build/siso/machineresources"
)

// stepMemory estimates the memory that local steps need. The estimate of a
// step is the most memory that the step used when it last ran, in this
// build or in an earlier one. A step without one gets the estimate of its
// Ninja rule: the most memory that a step of the rule used, in this build
// or when it last ran before. A step of a rule without an estimate gets the
// largest estimate of any rule. Until a step of a rule without an estimate
// finished, the other steps of the rule wait for it, so many steps of a
// rule that needs more memory than any rule before do not start at once.
type stepMemory struct {
	// peaks are the most memory that each step used when it last ran, by
	// its first output.
	peaks  map[string]stepPeak
	byRule map[string]machineresources.Bytes
	// firstSteps are closed when the step of a rule without an estimate
	// that runs first finished, by rule.
	firstSteps map[string]chan struct{}
	// largest is the largest estimate of any rule.
	largest machineresources.Bytes
	// committed is the sum of the estimates of the running steps, as
	// they were when each of them started.
	committed machineresources.Bytes
	// rules are the Ninja rules of the steps that wait for a slot or run,
	// by their first output.
	rules map[string]string
	// running is the number of running steps, by their first output.
	running map[string]int
}

// localStep is a local step, as the estimates tell steps apart.
type localStep struct {
	// output is the first output of the step, as the Ninja files name it.
	// It names the step across builds, and is the tag of its request for
	// a slot.
	output string
	rule   string
}

// stepPeak is the most memory that a step running rule used.
type stepPeak struct {
	rule string
	peak machineresources.Bytes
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

// newStepMemory returns the estimates that start from peaks, the peaks
// that steps used when they last ran in earlier builds, by first output.
// The estimate of each rule starts at the largest peak of its steps.
func newStepMemory(peaks map[string]stepPeak) stepMemory {
	m := stepMemory{
		peaks:      peaks,
		byRule:     make(map[string]machineresources.Bytes),
		firstSteps: make(map[string]chan struct{}),
		rules:      make(map[string]string),
		running:    make(map[string]int),
	}
	for _, p := range peaks {
		m.raiseRule(p)
	}
	return m
}

// raiseRule raises the estimate of the rule of p to the peak of p.
func (m *stepMemory) raiseRule(p stepPeak) {
	if p.peak > m.byRule[p.rule] {
		m.byRule[p.rule] = p.peak
		m.largest = max(m.largest, p.peak)
	}
}

// track records that step waits for a slot or runs, until untrack.
func (m *stepMemory) track(step localStep) {
	m.rules[step.output] = step.rule
}

// untrack records that step no longer waits or runs.
func (m *stepMemory) untrack(step localStep) {
	delete(m.rules, step.output)
}

// estimate returns the estimate of the tracked step with the first output.
func (m *stepMemory) estimate(output string) machineresources.Bytes {
	if p, ok := m.peaks[output]; ok {
		return p.peak
	}
	if e, ok := m.byRule[m.rules[output]]; ok {
		return e
	}
	return m.largest
}

// firstStepOf returns a channel to wait on before step may wait for a
// slot, and nil when it may wait for a slot now. A step without a peak of
// its own, of a rule without an estimate, that gets nil runs first of its
// rule, and must call firstStepDone once it finished.
func (m *stepMemory) firstStepOf(step localStep) (<-chan struct{}, bool) {
	_, recorded := m.peaks[step.output]
	_, estimated := m.byRule[step.rule]
	if recorded || estimated {
		return nil, false
	}
	if done, ok := m.firstSteps[step.rule]; ok {
		return done, false
	}
	m.firstSteps[step.rule] = make(chan struct{})
	return nil, true
}

// firstStepDone lets the steps of rule that wait for its first step go on.
func (m *stepMemory) firstStepDone(rule string) {
	if done, ok := m.firstSteps[rule]; ok {
		close(done)
		delete(m.firstSteps, rule)
	}
}

// started records that the tracked step with the first output got a slot,
// and returns the estimate committed for it.
func (m *stepMemory) started(output string) machineresources.Bytes {
	e := m.estimate(output)
	m.committed += e
	m.running[output]++
	return e
}

// finished records that the step with the first output, which had
// committed when it started, finished.
func (m *stepMemory) finished(output string, committed machineresources.Bytes) {
	m.committed -= committed
	if m.running[output]--; m.running[output] == 0 {
		delete(m.running, output)
	}
}

// measured records the most memory that step used, in place of the peak
// it used when it last ran.
func (m *stepMemory) measured(step localStep, peak machineresources.Bytes) {
	p := stepPeak{rule: step.rule, peak: peak}
	m.peaks[step.output] = p
	m.raiseRule(p)
}

// budget returns the free memory left for the steps that get a slot next,
// and false while no rule has an estimate. held are the first outputs of
// the steps that got a slot, one for each slot. Each running step may still
// grow to its estimate, so the growth still to come is subtracted from the
// free memory. Each step that got a slot and did not start yet is
// subtracted at its estimate.
func (m *stepMemory) budget(now memoryUse, held []string) (memoryBudget, bool) {
	if m.largest == 0 {
		return memoryBudget{}, false
	}
	reserved := m.committed - min(m.committed, now.used)
	started := maps.Clone(m.running)
	for _, output := range held {
		if started[output] > 0 {
			started[output]--
			continue
		}
		reserved += m.estimate(output)
	}
	return memoryBudget{memory: m, left: now.free - min(now.free, reserved)}, true
}

// admit reports whether the step that gets a slot next fits in the memory
// left, and subtracts the estimate for the step when it fits. A waiting
// step, with the first output, counts at its estimate. A step still to
// come, for which waits is false, counts at the largest estimate, as it may
// run any rule.
func (b *memoryBudget) admit(output string, waits bool) bool {
	e := b.memory.largest
	if waits {
		e = b.memory.estimate(output)
	}
	if e > b.left {
		return false
	}
	b.left -= e
	return true
}
