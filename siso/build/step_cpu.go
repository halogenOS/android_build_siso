// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package build

import (
	"sync"
	"time"

	"go.chromium.org/build/siso/sync/semaphore"
)

// cpuUse is the CPU time that a local step used and how long it ran. Its
// run time is positive, as newCPUUse describes.
type cpuUse struct {
	cpuTime time.Duration
	runTime time.Duration
}

// newCPUUse returns the use of cpuTime over runTime, and nil where runTime
// is not positive, as no step ran then.
func newCPUUse(cpuTime, runTime time.Duration) *cpuUse {
	if runTime <= 0 {
		return nil
	}
	return &cpuUse{cpuTime: cpuTime, runTime: runTime}
}

// averageCPUs returns the CPUs that u used on average while it ran.
func (u cpuUse) averageCPUs() float64 {
	return u.cpuTime.Seconds() / u.runTime.Seconds()
}

// plus returns the CPU time and the run time of u and o together.
func (u cpuUse) plus(o cpuUse) cpuUse {
	return cpuUse{cpuTime: u.cpuTime + o.cpuTime, runTime: u.runTime + o.runTime}
}

// minus returns the CPU time and the run time of u without those of o.
func (u cpuUse) minus(o cpuUse) cpuUse {
	return cpuUse{cpuTime: u.cpuTime - o.cpuTime, runTime: u.runTime - o.runTime}
}

// cpuEstimates estimates the CPUs that local steps use while they run. The
// estimate of a step is the CPUs it used on average when it last ran, in
// this build or in an earlier one. A step without one gets the estimate of
// its command: the CPU time that the last run of each step of the command
// used, summed over those runs and divided by the time they took. A step of
// a command without an estimate gets what the CPU readings show for the
// average step.
type cpuEstimates struct {
	// runs are the CPU use of the last run of each step, and for each
	// command, the sum of those of its steps.
	runs stepIndex[cpuUse]
	// unrecorded is the estimate of a step of a command without one: the
	// runnable tasks per held slot in the latest CPU reading that measured
	// them, and one task, the least a step that computes runs as, before.
	unrecorded float64
}

// newCPUEstimates returns the estimates that start from the CPU time that
// steps used when they last ran in earlier builds.
func newCPUEstimates(recorded []recordedStep) cpuEstimates {
	e := cpuEstimates{
		runs:       newStepIndex[cpuUse](),
		unrecorded: oneTaskPerStep,
	}
	for _, r := range recorded {
		if r.usage.cpu != nil {
			e.record(r.step, *r.usage.cpu)
		}
	}
	return e
}

// record sets u as the CPU use of the last run of step, in place of the
// run before it, also in the sum of its command.
func (e *cpuEstimates) record(step slotStep, u cpuUse) {
	e.runs.byCommand[step.command] = e.runs.byCommand[step.command].plus(u).minus(e.runs.steps[step.output])
	e.runs.steps[step.output] = u
}

// forUnrecordedStep returns the estimate of a step of a command without
// one.
func (e *cpuEstimates) forUnrecordedStep() float64 {
	return e.unrecorded
}

// observeTasksPerStep makes perStep, the runnable tasks per held slot in a
// CPU reading, the estimate of a step of a command without one.
func (e *cpuEstimates) observeTasksPerStep(perStep float64) {
	e.unrecorded = perStep
}

// estimate returns the CPUs that step is expected to use while it runs.
func (e *cpuEstimates) estimate(step slotStep) float64 {
	if u, ok := e.runs.lookup(step); ok {
		return u.averageCPUs()
	}
	return e.unrecorded
}

// expectedCPUs is the sum of the CPUs expected for the running steps,
// over time. It has a lock of its own, so that watchCPU reads it together
// with the CPU time and the semaphore, without waiting for the sizer.
type expectedCPUs struct {
	mu  sync.Mutex
	sum semaphore.OverTime[float64]
}

// add adds cpus to the sum now. A step that ends adds the negative of the
// CPUs it added.
func (e *expectedCPUs) add(cpus float64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.sum.Add(cpus, time.Now())
}

// read returns the sum over time up to now, and now.
func (e *expectedCPUs) read() (time.Duration, time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := time.Now()
	return e.sum.Total(now), now
}
