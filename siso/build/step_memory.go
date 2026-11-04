// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package build

import (
	"slices"

	"go.chromium.org/build/siso/machineresources"
	"go.chromium.org/build/siso/stepcgroup"
)

// stepEstimates estimates the memory that local steps need. The estimate of
// a step is the most memory that the step used when it last ran, in this
// build or in an earlier one. A step without one gets the estimate of the
// Ninja rule it runs: the most memory that a step of the rule used, in this
// build or when it last ran before. A step of a rule without an estimate
// gets the largest estimate of any rule.
type stepEstimates struct {
	// peaks are the most memory that each step used when it last ran, by
	// the first output each step writes.
	peaks  map[StepOutput]machineresources.Bytes
	byRule map[ninjaRule]machineresources.Bytes
	// largest is the largest estimate of any rule.
	largest machineresources.Bytes
}

// ninjaRule is the name of a Ninja rule.
type ninjaRule string

// slotStep identifies a step that runs locally, for the estimates.
type slotStep struct {
	output StepOutput
	rule   ninjaRule
}

// recordedPeak is the most memory that a step used when it last ran in an
// earlier build.
type recordedPeak struct {
	step slotStep
	peak machineresources.Bytes
}

// memoryUse is the memory read at one moment.
type memoryUse struct {
	free machineresources.Bytes
	// growth is the memory that the running steps may still take, as
	// runningSteps.stillToGrow returns it.
	growth machineresources.Bytes
}

// runningSteps are the local steps that run, in start order.
type runningSteps struct {
	steps []*runningStep
}

// runningStep is a local step from the moment it starts until it ended.
type runningStep struct {
	step slotStep
	// cgroup is the cgroup that the step runs in, and nil when it runs
	// without a separate cgroup.
	cgroup *stepcgroup.Cgroup
}

// started adds step, which runs in cgroup, and returns it for ended.
func (r *runningSteps) started(step slotStep, cgroup *stepcgroup.Cgroup) *runningStep {
	s := &runningStep{step: step, cgroup: cgroup}
	r.steps = append(r.steps, s)
	return s
}

// ended removes s, which started returned.
func (r *runningSteps) ended(s *runningStep) {
	r.steps = slices.DeleteFunc(r.steps, func(other *runningStep) bool { return other == s })
}

// stillToGrow returns the memory that the running steps may still take,
// the sum of what each step may still take: the estimate set for it minus
// the memory used now in the cgroup that it runs in, and the whole estimate
// for a step without a separate cgroup, as the memory it uses is not
// measured. A step past the estimate set for it adds nothing, so it does
// not hide the memory that the other steps may still take.
func (r *runningSteps) stillToGrow(estimates *stepEstimates) (machineresources.Bytes, error) {
	var growth machineresources.Bytes
	for _, s := range r.steps {
		estimate := estimates.estimate(s.step)
		if s.cgroup == nil {
			growth += estimate
			continue
		}
		current, err := s.cgroup.Current()
		if err != nil {
			return 0, err
		}
		growth += estimate - min(estimate, current)
	}
	return growth, nil
}

// memoryBudget is the free memory left for the steps that get a slot next.
type memoryBudget struct {
	estimates *stepEstimates
	left      machineresources.Bytes
}

// newStepEstimates returns the estimates that start from the peaks that
// steps used when they last ran in earlier builds. The estimate of each
// rule starts at the largest peak of the steps that run it.
func newStepEstimates(recorded []recordedPeak) stepEstimates {
	e := stepEstimates{
		peaks:  make(map[StepOutput]machineresources.Bytes),
		byRule: make(map[ninjaRule]machineresources.Bytes),
	}
	for _, r := range recorded {
		e.peaks[r.step.output] = r.peak
		e.raiseRule(r.step.rule, r.peak)
	}
	return e
}

// raiseRule raises the estimate of rule to peak.
func (e *stepEstimates) raiseRule(rule ninjaRule, peak machineresources.Bytes) {
	if peak > e.byRule[rule] {
		e.byRule[rule] = peak
		e.largest = max(e.largest, peak)
	}
}

// estimate returns the estimate of step.
func (e *stepEstimates) estimate(step slotStep) machineresources.Bytes {
	if p, ok := e.peaks[step.output]; ok {
		return p
	}
	if r, ok := e.byRule[step.rule]; ok {
		return r
	}
	return e.largest
}

// measured sets the most memory that step used in a run, and returns the
// peak recorded for the step and true when it changed. The peak of a
// completed run replaces the recorded peak. The peak of a run that did not
// complete only raises the recorded peak and the estimate of the rule, as
// the step may need more when it runs to the end.
func (e *stepEstimates) measured(step slotStep, peak machineresources.Bytes, completed bool) (machineresources.Bytes, bool) {
	e.raiseRule(step.rule, peak)
	recorded, ok := e.peaks[step.output]
	unchanged := peak == recorded
	if !completed {
		unchanged = !ok || peak <= recorded
	}
	if unchanged {
		return recorded, false
	}
	e.peaks[step.output] = peak
	return peak, true
}

// firstStepGate holds back the steps of a rule without an estimate until
// the step of the rule that runs first finished, so many steps of a rule
// that needs more memory than any rule before do not start at once.
type firstStepGate struct {
	// firstSteps are closed when the step of a rule without an estimate
	// that runs first finished, by rule.
	firstSteps map[ninjaRule]chan struct{}
}

func newFirstStepGate() firstStepGate {
	return firstStepGate{firstSteps: make(map[ninjaRule]chan struct{})}
}

// await returns a channel to wait on before step may wait for a slot, and
// nil when it may wait for a slot now. When the rule that step runs has no
// estimate and step gets nil, it is the first step of that rule to run, for
// which await returns true. That step must call done once it finished.
func (g *firstStepGate) await(step slotStep, estimates *stepEstimates) (<-chan struct{}, bool) {
	if _, ok := estimates.byRule[step.rule]; ok {
		return nil, false
	}
	if done, ok := g.firstSteps[step.rule]; ok {
		return done, false
	}
	g.firstSteps[step.rule] = make(chan struct{})
	return nil, true
}

// done lets the steps of rule that wait for the first step of rule go on.
func (g *firstStepGate) done(rule ninjaRule) {
	if done, ok := g.firstSteps[rule]; ok {
		close(done)
		delete(g.firstSteps, rule)
	}
}

// admit reports whether the step of ticket, which gets a slot next, fits in
// the memory left, and subtracts the estimate for the step when it fits. A
// nil ticket is a step still to come, which counts at the largest estimate,
// as it may run any rule.
func (b *memoryBudget) admit(ticket *slotTicket) bool {
	e := b.estimates.largest
	if ticket != nil {
		e = b.estimates.estimate(ticket.step)
	}
	if e > b.left {
		return false
	}
	b.left -= e
	return true
}
