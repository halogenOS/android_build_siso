// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package build

import (
	"context"
	"fmt"
	"sync"

	"go.chromium.org/build/siso/machineresources"
	"go.chromium.org/build/siso/o11y/clog"
	"go.chromium.org/build/siso/stepcgroup"
)

// stepFreezer freezes the newest running local steps through the cgroup
// freezer while the free memory does not cover the growth expected of the
// running steps that are not frozen, and thaws them, in the order in which
// they started, once they fit again. It never freezes the oldest running
// step that is not frozen, so one step always runs. When that step alone
// does not fit either, it kills the newest frozen steps to free their
// memory, and each of them runs again from the start once it gets a slot
// again. memory.high of the pool makes the kernel send a memory event once
// the free memory falls to the growth expected of that step plus
// reactionGrowth. The sizer creates one for each build whose steps run in
// separate cgroups, and calls its methods with mu held, except stop.
type stepFreezer struct {
	// mu is the lock of the sizer.
	mu      *sync.Mutex
	pool    *stepcgroup.Pool
	running *runningSteps
	// stuck receives the error of a frozen step that the freezer could
	// neither thaw nor kill, so the build ends instead of waiting for the
	// step forever.
	stuck chan<- error

	// latest is the latest reading that the freezer fitted the steps to.
	latest memoryUse
	// reactionGrowth is the memory that the steps take before the freezer
	// acts on a reading: the farthest the pool went past its level at a
	// reading in this build, and before the first such reading, the growth
	// of the pool between the two latest readings.
	reactionGrowth machineresources.Bytes
	// levelPassed is whether a reading in this build found the level of the
	// pool passed.
	levelPassed bool

	freezeFailures readingFailures
	levelFailures  readingFailures
	// stopped is whether the build stopped or ended. From then on, the
	// freezer freezes no step.
	stopped bool
	// stopThawOnCancel stops the thaw that a canceled build runs, and waits
	// for it when it started.
	stopThawOnCancel func()
}

// newStepFreezer returns the freezer for the steps in running, which run in
// the cgroups of pool during the build of ctx. mu is the lock of the sizer.
func newStepFreezer(ctx context.Context, mu *sync.Mutex, pool *stepcgroup.Pool, running *runningSteps, stuck chan<- error) *stepFreezer {
	f := &stepFreezer{mu: mu, pool: pool, running: running, stuck: stuck}
	if err := pool.CheckKill(); err != nil {
		clog.Warningf(ctx, "local slots: siso builds without killing frozen steps to free their memory: %v", err)
	}
	f.thawOnCancel(ctx)
	return f
}

// thawReason is why the freezer thaws a frozen step. logLine is the log
// line of the thaw, filled with the step and the free memory in MiB at the
// latest reading.
type thawReason struct{ logLine string }

var (
	thawFits  = thawReason{"thawed step %s with %d MiB free at the latest reading, as it fits together with the running steps"}
	thawAlone = thawReason{"thawed step %s with %d MiB free at the latest reading, as every other running step is frozen"}
	// thawEnded thaws the cgroup that a step ran in when a fatal signal
	// ended the step while it was frozen, so the cgroup can run other
	// steps.
	thawEnded        = thawReason{"thawed the cgroup that step %s ran in with %d MiB free at the latest reading, as a fatal signal ended the step while it was frozen"}
	thawBuildStopped = thawReason{"thawed step %s with %d MiB free at the latest reading, as the build stopped"}
	thawBuildEnded   = thawReason{"thawed step %s with %d MiB free at the latest reading, as the build ended"}
)

// thawOnCancel thaws every frozen step and stops freezing steps once ctx
// is canceled, before the build waits for the steps to end.
func (f *stepFreezer) thawOnCancel(ctx context.Context) {
	var thawing sync.WaitGroup
	thawing.Add(1)
	stop := context.AfterFunc(ctx, func() {
		defer thawing.Done()
		f.mu.Lock()
		defer f.mu.Unlock()
		f.thawAll(ctx, thawBuildStopped)
	})
	f.stopThawOnCancel = func() {
		if stop() {
			thawing.Done()
		}
		thawing.Wait()
	}
}

// stop waits for the thaw that a canceled build started, thaws every
// frozen step and stops freezing steps. It takes mu.
func (f *stepFreezer) stop(ctx context.Context) {
	f.stopThawOnCancel()
	f.mu.Lock()
	defer f.mu.Unlock()
	f.thawAll(ctx, thawBuildEnded)
}

// ended thaws the cgroup that step s ran in, as thawEnded describes, and
// without a log line for a step that the freezer killed to free its memory,
// as killToFit logged the kill. It ends the freeze of the step also when
// the thaw fails, and returns why the cgroup could not be thawed.
func (f *stepFreezer) ended(ctx context.Context, s *runningStep) error {
	if s.killedForMemory() {
		err := s.cgroup.Thaw()
		f.running.endFreeze(s)
		return err
	}
	err := f.thaw(ctx, s, thawEnded)
	if err != nil {
		f.running.endFreeze(s)
	}
	return err
}

// freezeAndThawToFit fits the running steps to the memory read in now, and
// returns now with the memory reserved for the running steps. It thaws the
// frozen steps, in the order in which they started, while each fits
// together with the steps that run, and the oldest of them when every
// running step is frozen. It then freezes the newest running steps while
// the free memory does not cover the reserved memory, kills frozen steps
// when that leaves one step running and the free memory still does not
// cover it, and sets the level of the pool. The reserved memory is the
// growth expected of the running steps that are not frozen, plus
// reactionGrowth.
func (f *stepFreezer) freezeAndThawToFit(ctx context.Context, now memoryUse) memoryUse {
	f.takeReading(now)
	f.thawStepsThatFit(ctx, now)
	f.freezeToFit(ctx, now)
	f.killToFit(ctx, now)
	f.setLevel(ctx, now)
	now.reserved = f.reserved(now)
	return now
}

// takeReading makes now the latest reading, and measures reactionGrowth
// from the memory of the pool in it. A reading that finds the pool past the
// level in force measures how far the pool went past it before the freezer
// could act. A later reading that finds the pool only just past the level
// leaves the farthest measure in place, as the next step that outgrows its
// estimate can grow as fast as the fastest one did. Until the first such
// reading, reactionGrowth is the growth of the pool since the previous
// reading.
func (f *stepFreezer) takeReading(now memoryUse) {
	level := f.pool.MemoryHigh()
	switch passed := level != nil && now.pool > *level; {
	case passed && f.levelPassed:
		f.reactionGrowth = max(f.reactionGrowth, now.pool-*level)
	case passed:
		f.reactionGrowth = now.pool - *level
		f.levelPassed = true
	case !f.levelPassed:
		f.reactionGrowth = now.pool - min(now.pool, f.latest.pool)
	}
	f.latest = now
}

// reserved returns the memory that the free memory in now has to cover:
// the growth expected of the running steps that are not frozen, plus
// reactionGrowth.
func (f *stepFreezer) reserved(now memoryUse) machineresources.Bytes {
	return f.running.unfrozenGrowth(now.growth) + f.reactionGrowth
}

// fallsShort reports whether the free memory in now, plus freed, does not
// cover the reserved memory.
func (f *stepFreezer) fallsShort(now memoryUse, freed machineresources.Bytes) bool {
	return now.free+freed <= f.reserved(now)
}

// thawStepsThatFit thaws the frozen steps as freezeAndThawToFit describes.
func (f *stepFreezer) thawStepsThatFit(ctx context.Context, now memoryUse) {
	f.thawIfAlone(ctx)
	for s := f.running.oldestThawable(); s != nil && now.free > f.reserved(now)+now.growth[s]; s = f.running.oldestThawable() {
		f.thawOrKill(ctx, s, thawFits)
	}
}

// freezeToFit freezes the newest running steps as freezeAndThawToFit
// describes. It logs the first failed freeze in a row.
func (f *stepFreezer) freezeToFit(ctx context.Context, now memoryUse) {
	for f.fallsShort(now, 0) {
		s := f.nextToFreeze()
		if s == nil {
			return
		}
		if err := s.cgroup.Freeze(); err != nil {
			if !f.freezeFailures.failed() {
				clog.Warningf(ctx, "local slots: %v", err)
			}
			return
		}
		f.freezeFailures.succeeded()
		f.running.startFreeze(s)
		clog.Infof(ctx, "froze step %s with %d MiB free, for the %d MiB that the running steps are expected to grow by and the %d MiB they grow by before siso acts on a reading",
			s.step.output, now.free.MiB(), f.running.unfrozenGrowth(now.growth).MiB(), f.reactionGrowth.MiB())
	}
}

// killToFit kills the newest frozen steps through cgroup.kill, as
// nextToKill describes, while the free memory in now, plus the memory that
// killing the steps frees, does not cover the reserved memory. The steps
// killed at earlier readings that did not exit yet count with the memory
// that they free. The newest frozen step has done the least work. Each
// killed step runs again from the start, as slotTicket.finish describes.
// The freezer leaves a step that it cannot kill frozen until it thaws the
// step.
func (f *stepFreezer) killToFit(ctx context.Context, now memoryUse) {
	freed := f.running.killedMemory(now.freedByKill)
	for f.fallsShort(now, freed) {
		s, alone := f.nextToKill()
		if s == nil {
			return
		}
		if err := f.pool.Kill(s.cgroup); err != nil {
			s.freeze.state = stepKillFailed
			clog.Warningf(ctx, "local slots: siso leaves step %s frozen until it can thaw the step, as it could not kill the step to free its memory: %v", s.step.output, err)
			continue
		}
		s.freeze.state = stepKilledForMemory
		freed += now.freedByKill[s]
		clog.Infof(ctx, "killed step %s with %d MiB free, to free %d MiB, as step %s runs alone and the free memory does not cover the %d MiB reserved. The killed step runs again from the start later.",
			s.step.output, now.free.MiB(), now.freedByKill[s].MiB(), alone.step.output, f.reserved(now).MiB())
	}
}

// thawIfAlone thaws the oldest frozen step when every running step is
// frozen, so that a step runs. It needs no reading, so a frozen step does
// not wait for a reading that fails.
func (f *stepFreezer) thawIfAlone(ctx context.Context) {
	if s := f.running.oldestThawable(); s != nil && f.running.oldestUnfrozen() == nil {
		f.thawOrKill(ctx, s, thawAlone)
	}
}

// thawAll thaws every frozen step for reason, and stops freezing steps in
// this build.
func (f *stepFreezer) thawAll(ctx context.Context, reason thawReason) {
	f.stopped = true
	for s := f.running.oldestThawable(); s != nil; s = f.running.oldestThawable() {
		f.thawOrKill(ctx, s, reason)
	}
}

// setLevel sets memory.high of the pool for the memory read in now, so that
// the kernel sends a memory event once the free memory falls to the growth
// expected of the oldest step that is not frozen, plus reactionGrowth.
// While no step can be frozen or killed, it sets memory.high to max, as
// such an event would find nothing to do, and the kernel would throttle the
// step that runs. It logs the first failed write in a row.
func (f *stepFreezer) setLevel(ctx context.Context, now memoryUse) {
	target := f.reactionGrowth
	if s := f.running.oldestUnfrozen(); s != nil {
		target += now.growth[s]
	}
	var level *machineresources.Bytes
	toKill, _ := f.nextToKill()
	if (f.nextToFreeze() != nil || toKill != nil) && now.free > target {
		l := now.pool + now.free - target
		level = &l
	}
	if err := f.pool.SetMemoryHigh(level); err != nil {
		if !f.levelFailures.failed() {
			clog.Warningf(ctx, "local slots: memory.high of the pool has the value set before, as siso could not change it: %v", err)
		}
		return
	}
	f.levelFailures.succeeded()
}

// nextToFreeze returns the step that freezeToFit freezes next, as
// runningSteps.newestFreezable describes, and nil once the build stopped.
func (f *stepFreezer) nextToFreeze() *runningStep {
	if f.stopped {
		return nil
	}
	return f.running.newestFreezable()
}

// nextToKill returns the step that killToFit kills next, the newest
// killable step, with the step that runs alone while every other running
// step is frozen. It returns nil for both while two or more running steps
// are not frozen, where the pool cannot kill steps, and once the build
// stopped.
func (f *stepFreezer) nextToKill() (next, alone *runningStep) {
	alone = f.running.alone()
	if f.stopped || alone == nil || f.pool.CheckKill() != nil {
		return nil, nil
	}
	return f.running.last((*runningStep).killable), alone
}

// thawOrKill thaws step s for reason. When the step cannot be thawed, it
// kills the step, so the step fails visibly and the build does not wait on
// a frozen step. When the step cannot be killed either, it sends the error
// to stuck. Either way, the freezer tries nothing more on the step.
func (f *stepFreezer) thawOrKill(ctx context.Context, s *runningStep, reason thawReason) {
	thawErr := f.thaw(ctx, s, reason)
	if thawErr == nil {
		return
	}
	s.freeze.state = stepThawFailed
	if err := f.pool.Kill(s.cgroup); err != nil {
		err = fmt.Errorf("step %s could be neither thawed nor killed: %w; %w", s.step.output, thawErr, err)
		clog.Errorf(ctx, "local slots: %v", err)
		// The first such step ends the build.
		select {
		case f.stuck <- err:
		default:
		}
		return
	}
	clog.Errorf(ctx, "local slots: killed step %s, as it could not be thawed: %v", s.step.output, thawErr)
}

// thaw thaws step s, ends its freeze and logs the thaw for reason. It
// returns why the step could not be thawed.
func (f *stepFreezer) thaw(ctx context.Context, s *runningStep, reason thawReason) error {
	if err := s.cgroup.Thaw(); err != nil {
		return err
	}
	f.running.endFreeze(s)
	clog.Infof(ctx, reason.logLine, s.step.output, f.latest.free.MiB())
	return nil
}

// setLevelAfterStart sets the level of the pool after a step started while
// memory.high of the pool is max, as the step can make a running step
// freezable. s.mu must be held.
func (s *localSlotSizer) setLevelAfterStart(ctx context.Context) {
	if s.freezer == nil || s.cgroups.MemoryHigh() != nil {
		return
	}
	now, err := s.readMemory()
	if err != nil {
		s.memoryReadFailed(ctx, err)
		return
	}
	s.freezer.setLevel(ctx, *now)
}
