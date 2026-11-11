// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package build

// stepRecords are the estimates of the memory and of the CPUs that local
// steps use, from what each step used when it last ran.
type stepRecords struct {
	memory stepEstimates
	cpu    cpuEstimates
}

// newStepRecords returns the estimates that start from what steps used
// when they last ran in earlier builds.
func newStepRecords(recorded []recordedStep) stepRecords {
	return stepRecords{memory: newStepEstimates(recorded), cpu: newCPUEstimates(recorded)}
}

// record sets the usage measured in a run of step that completed or not.
// It returns the parts of the usage recorded for the step that changed,
// and false where none changed. The CPU use counts only for a run that
// completed, as a run that failed may have ended early.
func (r *stepRecords) record(step slotStep, measured stepUsage, completed bool) (stepUsage, bool) {
	var changed stepUsage
	if measured.peak != nil {
		if peak, ok := r.memory.measured(step, *measured.peak, completed); ok {
			changed.peak = &peak
		}
	}
	if measured.cpu != nil && completed {
		r.cpu.record(step, *measured.cpu)
		changed.cpu = measured.cpu
	}
	return changed, changed.peak != nil || changed.cpu != nil
}

// stepIndex has one value for each step, by the first output the step
// writes, and one for each command, which the steps of the command without
// a value of their own get.
type stepIndex[T any] struct {
	steps     map[StepOutput]T
	byCommand map[CommandDigest]T
}

func newStepIndex[T any]() stepIndex[T] {
	return stepIndex[T]{steps: make(map[StepOutput]T), byCommand: make(map[CommandDigest]T)}
}

// lookup returns the value of step, or else the value of its command, and
// false where neither has one.
func (x stepIndex[T]) lookup(step slotStep) (T, bool) {
	if v, ok := x.steps[step.output]; ok {
		return v, true
	}
	v, ok := x.byCommand[step.command]
	return v, ok
}
