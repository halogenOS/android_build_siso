// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package build

import (
	"context"
	"math"
	"time"

	"go.chromium.org/build/siso/machineresources"
	"go.chromium.org/build/siso/o11y/clog"
	"go.chromium.org/build/siso/sync/semaphore"
)

// slotSnapshot is the CPU time, the semaphore usage and the finished steps
// at one moment.
type slotSnapshot struct {
	cpu      machineresources.CPUSample
	usage    semaphore.Usage
	finished int
}

// lastSnapshots are the snapshots at which the two readings that set count
// start.
type lastSnapshots struct {
	// atWake is the snapshot of the previous wake of watchCPU. The reading
	// from it adds slots as soon as it shows room on the CPUs while steps
	// waited.
	atWake slotSnapshot
	// atJudgment is the snapshot at which count last grew or slots were
	// last judged for removal. The reading from it removes slots once it
	// covers how long the steps run, as slotMeasurement.coversStepRuns
	// describes.
	atJudgment slotSnapshot
}

// slotMeasurement is the set of averages that one reading yields.
type slotMeasurement struct {
	held     float64 // average number of held slots
	queued   float64 // average number of steps waiting for a slot
	finished int     // local steps that finished
	cpu      machineresources.CPUUse
}

// coversStepRuns reports whether every held slot turned over once on
// average. By Little's law, the reading then covers as long as a step
// runs, including the phases of steps that use more threads than others.
func (m slotMeasurement) coversStepRuns() bool {
	return float64(m.finished) >= m.held
}

// load returns the runnable tasks per held slot, and the room left on the
// CPUs usable by the build for more such tasks, with as many tasks allowed
// to wait for a CPU as one more step adds. The CPUs are then full when a
// step ends or falls back to one thread. It reports false where no step
// held a slot or used a CPU.
func (m slotMeasurement) load() (perStep, room float64, measured bool) {
	runnable := m.cpu.Used + m.cpu.WaitingTasks
	if m.held <= 0 || runnable <= 0 {
		return 0, 0, false
	}
	perStep = runnable / m.held
	return perStep, m.cpu.Spare + perStep - m.cpu.WaitingTasks, true
}

// slotsToGrowTo returns the number of slots at which the room left on the
// CPUs is filled, expecting each slot to add the runnable tasks per held
// slot. It reports false where the CPUs have no room or no step waited for
// a slot.
func (m slotMeasurement) slotsToGrowTo() (int, bool) {
	perStep, room, measured := m.load()
	if !measured || room < 0 || m.queued <= 0 {
		return 0, false
	}
	// Steps wait for a slot also when memory limits the capacity below
	// count, so only the steps that held or waited for a slot ask for
	// more.
	return int(min(math.Floor(m.held+room/perStep), m.held+math.Ceil(m.queued))), true
}

// slotsToShrinkTo returns the number of slots without the whole steps
// formed by the tasks waiting beyond the allowance of load. It reports
// false where no task waits beyond it.
func (m slotMeasurement) slotsToShrinkTo() (int, bool) {
	perStep, room, measured := m.load()
	if !measured || room >= 0 {
		return 0, false
	}
	return int(math.Ceil(m.held + room/perStep)), true
}

// oneTaskPerStep is the runnable tasks per step before a reading measured
// them: a step that computes runs as at least one task.
const oneTaskPerStep = 1

// watchCPU sizes count by the CPU readings until stop is closed. The
// kernel reports no event for idle CPUs, so it wakes on a timer, after the
// time given by readingInterval for the runnable tasks per step in the
// latest reading that measured them. The first snapshot read without a
// failure starts the readings.
func (s *localSlotSizer) watchCPU(ctx context.Context, stop <-chan struct{}) {
	var last *lastSnapshots
	tasksPerStep := float64(oneTaskPerStep)
	wake := time.NewTimer(0)
	defer wake.Stop()
	for {
		select {
		case <-stop:
			return
		case <-wake.C:
		}
		// The CPU and the semaphore are read one right after the other,
		// so that both readings cover the same time. Waiting for s.mu
		// would shift one of them.
		cpu, err := s.reader.ReadCPU()
		usage := s.local.Usage()
		s.mu.Lock()
		if err != nil {
			s.cpuReadFailed(ctx, err)
		} else {
			s.cpuFailures.succeeded()
			var recent slotMeasurement
			last, recent = s.fitToCPU(ctx, last, slotSnapshot{cpu: cpu, usage: usage, finished: s.finished})
			if perStep, _, measured := recent.load(); measured {
				tasksPerStep = perStep
			}
		}
		s.mu.Unlock()
		wake.Reset(s.readingInterval(tasksPerStep))
	}
}

// readingInterval returns the shortest time over which the idle CPUs read
// are exact to tasksPerStep, the tasks allowed by load to wait for a CPU.
// Spare counts at most the CPUs usable by the build, so a reading exact to
// more than those shows nothing, and tasksPerStep counts at most those.
func (s *localSlotSizer) readingInterval(tasksPerStep float64) time.Duration {
	return time.Duration(float64(s.reader.IdleResolution()) / min(tasksPerStep, s.reader.CPUs()))
}

// fitToCPU sets count from the readings that end at end, and returns the
// snapshots at which the next readings start, with the reading since the
// previous wake. Where last is nil, end starts the readings, and the
// reading returned measures nothing. It adds slots from the reading since
// the previous wake. Otherwise it removes slots from the reading since
// slots were last judged, once that reading covers how long the steps run.
// s.mu must be held.
func (s *localSlotSizer) fitToCPU(ctx context.Context, last *lastSnapshots, end slotSnapshot) (*lastSnapshots, slotMeasurement) {
	if last == nil {
		return &lastSnapshots{atWake: end, atJudgment: end}, slotMeasurement{}
	}
	next := &lastSnapshots{atWake: end, atJudgment: last.atJudgment}
	recent := s.measureBetween(last.atWake, end)
	if grown, ok := recent.slotsToGrowTo(); ok && grown > s.count && s.setCount(ctx, grown, recent) {
		next.atJudgment = end
		return next, recent
	}
	judged := s.measureBetween(last.atJudgment, end)
	if !judged.coversStepRuns() {
		return next, recent
	}
	next.atJudgment = end
	if shrunk, ok := judged.slotsToShrinkTo(); ok && shrunk < s.count {
		s.setCount(ctx, shrunk, judged)
	}
	return next, recent
}

// measureBetween returns the averages over the reading from start to end.
func (s *localSlotSizer) measureBetween(start, end slotSnapshot) slotMeasurement {
	elapsed := end.usage.At.Sub(start.usage.At).Seconds()
	return slotMeasurement{
		held:     (end.usage.HeldSlots - start.usage.HeldSlots).Seconds() / elapsed,
		queued:   (end.usage.Queued - start.usage.Queued).Seconds() / elapsed,
		finished: end.finished - start.finished,
		cpu:      s.reader.CPUUseBetween(start.cpu, end.cpu),
	}
}

// setCount moves count toward fitted, as moveCount describes, and logs the
// change with the measurement that asked for it. It reports whether count
// changed. s.mu must be held.
func (s *localSlotSizer) setCount(ctx context.Context, fitted int, measured slotMeasurement) bool {
	from, moved := s.moveCount(ctx, fitted)
	if moved {
		clog.Infof(ctx, "local slots %d -> %d over %s: %.1f held, %.1f waiting, %.1f CPUs used by the steps, %.1f idle, %.1f tasks waiting for a CPU",
			from, s.count, measured.cpu.Elapsed.Round(time.Millisecond), measured.held, measured.queued, measured.cpu.Used, measured.cpu.Spare, measured.cpu.WaitingTasks)
	}
	return moved
}

// cpuReadFailed leaves count unchanged after a failed CPU reading. After a
// second failed reading in a row, count returns to the start count, which
// followMemory then limits to the free memory. s.mu must be held.
func (s *localSlotSizer) cpuReadFailed(ctx context.Context, err error) {
	if !s.cpuFailures.failed() {
		clog.Warningf(ctx, "local slots are at a count of %d for now: %v", s.count, err)
		return
	}
	if _, moved := s.moveCount(ctx, s.initial); moved {
		clog.Warningf(ctx, "local slots return to a count of %d: %v", s.count, err)
	}
}
