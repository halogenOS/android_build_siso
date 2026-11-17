// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package build

import (
	"context"
	"time"

	"go.chromium.org/build/siso/machineresources"
	"go.chromium.org/build/siso/o11y/clog"
)

// slotSnapshot is the CPU time, the held slots and the CPUs expected for
// the running steps at one moment.
type slotSnapshot struct {
	cpu machineresources.CPUSample
	// held and expected are the slots held by the steps that are not frozen
	// and the CPUs expected for those steps, each summed over time up to at.
	held     time.Duration
	expected time.Duration
	at       time.Time
}

// slotMeasurement is the set of averages that one reading yields.
type slotMeasurement struct {
	held float64 // average number of held slots
	// expected is the average of the CPUs expected for the running steps.
	expected float64
	cpu      machineresources.CPUUse
}

// runnableTasks returns the tasks that ran or waited for a CPU, on
// average: the CPUs used by the steps and the tasks waiting for a CPU.
func (m slotMeasurement) runnableTasks() float64 {
	return m.cpu.Used + m.cpu.WaitingTasks
}

// tasksPerStep returns the runnable tasks per held slot. It reports false
// where no step held a slot or used a CPU.
func (m slotMeasurement) tasksPerStep() (float64, bool) {
	runnable := m.runnableTasks()
	if m.held <= 0 || runnable <= 0 {
		return 0, false
	}
	return runnable / m.held, true
}

// oneTaskPerStep is the runnable tasks per step before a reading measured
// them: a step that computes runs as at least one task.
const oneTaskPerStep = 1

// usableCPUs returns the CPUs that the steps could use during the
// reading: the CPUs they used and the idle CPUs usable by the build.
func (m slotMeasurement) usableCPUs() float64 {
	return m.cpu.Used + m.cpu.Spare
}

// tasksPerExpectedCPU returns the runnable tasks per CPU expected for the
// running steps, which turns the CPUs expected for a step into the tasks
// that the reading shows for it. It is 1 where no CPUs were expected.
func (m slotMeasurement) tasksPerExpectedCPU() float64 {
	if m.expected <= 0 {
		return 1
	}
	return m.runnableTasks() / m.expected
}

// watchCPU sizes the slots by the CPU readings until stop is closed. The
// kernel reports no event for idle CPUs, so it wakes on a timer, after the
// time given by readingInterval. The first snapshot read without a
// failure starts the readings.
func (s *localSlotSizer) watchCPU(ctx context.Context, stop <-chan struct{}) {
	var last *slotSnapshot
	wake := time.NewTimer(0)
	defer wake.Stop()
	for {
		select {
		case <-stop:
			return
		case <-wake.C:
		}
		// The CPU, the semaphores and the expected CPUs are read one right
		// after the other, so that the readings cover the same time.
		// Waiting for s.mu would shift one of them.
		cpu, err := s.reader.ReadCPU()
		held := s.heldSlots()
		expected, frozen, at := s.running.work.read()
		s.mu.Lock()
		if err != nil {
			s.cpuReadFailed(ctx, err)
		} else {
			s.cpuFailures.succeeded()
			end := &slotSnapshot{cpu: cpu, held: held - frozen, expected: expected, at: at}
			if last != nil {
				s.fitToCPU(ctx, s.measureBetween(*last, *end))
			}
			last = end
		}
		interval := s.readingInterval()
		s.mu.Unlock()
		wake.Reset(interval)
	}
}

// readingInterval returns the shortest time over which the idle CPUs read
// are exact to the tasks that a step without a record counts with, so that
// a reading shows whether such a step fits. Those tasks count as at least
// one task, the least a step that computes runs as, so the interval is at
// most the idle resolution. They count as at most the CPUs usable by the
// build, as Spare counts at most those, so a reading exact to more than
// those shows nothing.
func (s *localSlotSizer) readingInterval() time.Duration {
	tasks := min(max(s.estimates.cpu.forUnrecordedStep(), oneTaskPerStep), s.reader.CPUs())
	return time.Duration(float64(s.reader.IdleResolution()) / tasks)
}

// fitToCPU makes measured the reading that the slots are sized by, and
// sizes the slots. Where it measured the runnable tasks per held slot,
// they become the estimate of a step without a record. s.mu must be held.
func (s *localSlotSizer) fitToCPU(ctx context.Context, measured slotMeasurement) {
	if perStep, ok := measured.tasksPerStep(); ok {
		s.estimates.cpu.observeTasksPerStep(perStep)
	}
	s.reading = &measured
	s.sizeSlots(ctx)
}

// heldSlots returns the slots held in the local semaphore and the pools,
// summed over time up to now. A step in a pool gets a slot of the pool and
// none of the local semaphore.
func (s *localSlotSizer) heldSlots() time.Duration {
	var held time.Duration
	for sema := range s.semaphores(s.initial) {
		held += sema.Usage().HeldSlots
	}
	return held
}

// measureBetween returns the averages over the reading from start to end.
func (s *localSlotSizer) measureBetween(start, end slotSnapshot) slotMeasurement {
	elapsed := end.at.Sub(start.at).Seconds()
	return slotMeasurement{
		held:     (end.held - start.held).Seconds() / elapsed,
		expected: (end.expected - start.expected).Seconds() / elapsed,
		cpu:      s.reader.CPUUseBetween(start.cpu, end.cpu),
	}
}

// cpuRoomAfter returns the CPUs left for the steps that get a slot next,
// after the steps of held, the tickets for the slots in use. It starts from
// the CPUs usable in the latest reading, and subtracts the CPUs expected for
// each step of held: when it started, or else the estimate of the step. It
// returns nil without a reading, as the CPUs set no limit then, and the
// slots are at most the start count, as ceiling describes. s.mu must be
// held.
func (s *localSlotSizer) cpuRoomAfter(held []*slotTicket) *cpuRoom {
	if s.reading == nil {
		return nil
	}
	r := &cpuRoom{left: s.reading.usableCPUs(), tasksPerCPU: s.reading.tasksPerExpectedCPU(), estimates: &s.estimates.cpu}
	for _, t := range held {
		if t.running == nil {
			r.take(t.step)
			continue
		}
		r.subtract(t.running.cpus)
	}
	return r
}

// cpuReadFailed leaves the slots as they are after a failed CPU reading.
// After a second failed reading in a row, the latest reading no longer
// applies, and the slots return to the start count, which sizeSlots then
// limits to the free memory. s.mu must be held.
func (s *localSlotSizer) cpuReadFailed(ctx context.Context, err error) {
	if !s.cpuFailures.failed() {
		clog.Warningf(ctx, "local slots follow the latest CPU reading for now: %v", err)
		return
	}
	if s.reading == nil {
		return
	}
	s.reading = nil
	clog.Warningf(ctx, "local slots return to at most %d, as the CPUs cannot be read: %v", s.initial, err)
	s.sizeSlots(ctx)
}

// cpuRoom is the CPUs left for the steps that get a slot next. A step gets
// a slot while CPUs are left, so the CPUs are overcommitted by at most the
// CPUs expected for the last step that got one. Each step counts with the
// tasks that the latest reading shows for the CPUs expected for it, as
// slotMeasurement.tasksPerExpectedCPU describes.
type cpuRoom struct {
	left        float64
	tasksPerCPU float64
	estimates   *cpuEstimates
}

// admits reports whether CPUs are left for one more step.
func (r *cpuRoom) admits() bool {
	return r.left > 0
}

// subtract subtracts the tasks for cpus, the CPUs expected for a step.
func (r *cpuRoom) subtract(cpus float64) {
	r.left -= cpus * r.tasksPerCPU
}

// take subtracts the estimate of step, which got a slot.
func (r *cpuRoom) take(step slotStep) {
	r.subtract(r.estimates.estimate(step))
}

// takeComing subtracts the estimate for a step still to come, which may
// run any command, so it counts as a step without a record.
func (r *cpuRoom) takeComing() {
	r.subtract(r.estimates.forUnrecordedStep())
}
