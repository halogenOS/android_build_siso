// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package build

import (
	"math"
	"slices"
	"time"

	"go.chromium.org/build/siso/machineresources"
	"go.chromium.org/build/siso/stepcgroup"
)

// stepEstimates estimates the memory that local steps need. The estimate of
// a step is the most memory that the step used when it last ran, in this
// build or in an earlier one. A step without one gets the estimate of its
// command: the most memory that a step running the same command on other
// files used, in this build or when it last ran before. A step of a command
// without an estimate gets the largest estimate of any command.
type stepEstimates struct {
	// peaks are the most memory that each step used when it last ran, and
	// the estimate of each command.
	peaks stepIndex[machineresources.Bytes]
	// largest is the largest estimate of any command.
	largest machineresources.Bytes
	// smallest is the smallest peak set so far, a lower bound of every
	// estimate. It is only ever lowered, and it is the largest value of
	// Bytes while no peak was set, as no step can fit below it then.
	smallest machineresources.Bytes
}

// slotStep identifies a step that runs locally, for the estimates.
type slotStep struct {
	output  StepOutput
	command CommandDigest
}

// memoryUse is the memory read at one moment.
type memoryUse struct {
	free machineresources.Bytes
	// pool is the memory that the pool of the step cgroups uses, as
	// memory.high of the pool counts it.
	pool machineresources.Bytes
	stepsMemory
	// reserved is the memory kept free for the running steps, as
	// stepFreezer.freezeAndThawToFit sets it.
	reserved machineresources.Bytes
}

// stepsMemory is the memory of the running steps read at one moment, as
// runningSteps.readUse returns it.
type stepsMemory struct {
	// growth is the memory that each running step may still take.
	growth map[*runningStep]machineresources.Bytes
	// used is the memory that the running steps use now.
	used machineresources.Bytes
	// freedByKill is the memory that killing each running step frees.
	freedByKill map[*runningStep]machineresources.Bytes
}

// runningSteps are the local steps that run, in start order.
type runningSteps struct {
	steps []*runningStep
	// work is the sum of the CPUs expected for the steps that are not
	// frozen, and the number of frozen steps.
	work runningWork
}

// runningStep is a local step from the moment it starts until it ended.
type runningStep struct {
	step slotStep
	// cgroup is the cgroup that the step runs in, and nil when it runs
	// without a separate cgroup.
	cgroup *stepcgroup.Cgroup
	// cpus is the CPUs that the step was expected to use when it started.
	cpus float64
	// freeze is the freeze of the step, and nil while the step is not
	// frozen.
	freeze *stepFreeze
	// frozenFor is the time that the step was frozen, summed over the
	// freezes that ended.
	frozenFor time.Duration
}

// stepFreeze is the freeze of a running step, from since until the step is
// thawed or ends.
type stepFreeze struct {
	since time.Time
	state freezeState
}

// freezeState is what the freezer may still do with a frozen step.
type freezeState struct{ name string }

var (
	// stepFrozen: the freezer may thaw the step, or kill it to free its
	// memory.
	stepFrozen = freezeState{"frozen"}
	// stepKillFailed: the freezer could not kill the step to free its
	// memory, and may only thaw it.
	stepKillFailed = freezeState{"kill failed"}
	// stepThawFailed: the freezer could not thaw the step, and tries
	// nothing more on it.
	stepThawFailed = freezeState{"thaw failed"}
	// stepKilledForMemory: the freezer killed the step to free its memory,
	// and tries nothing more on it. The step runs again from the start.
	stepKilledForMemory = freezeState{"killed for memory"}
)

// thawable reports whether the freezer may thaw a step in state s.
func (s freezeState) thawable() bool {
	return s == stepFrozen || s == stepKillFailed
}

// killable reports whether the freezer may kill a step in state s to free
// its memory.
func (s freezeState) killable() bool {
	return s == stepFrozen
}

// frozen reports whether the step is frozen.
func (s *runningStep) frozen() bool {
	return s.freeze != nil
}

// thawable reports whether the step is frozen and the freezer may still
// thaw it.
func (s *runningStep) thawable() bool {
	return s.frozen() && s.freeze.state.thawable()
}

// killable reports whether the step is frozen and the freezer may still
// kill it to free its memory.
func (s *runningStep) killable() bool {
	return s.frozen() && s.freeze.state.killable()
}

// killedForMemory reports whether the freezer killed the step to free its
// memory.
func (s *runningStep) killedForMemory() bool {
	return s.frozen() && s.freeze.state == stepKilledForMemory
}

// started adds step, which runs in cgroup and is expected to use cpus,
// and returns it for ended.
func (r *runningSteps) started(step slotStep, cgroup *stepcgroup.Cgroup, cpus float64) *runningStep {
	s := &runningStep{step: step, cgroup: cgroup, cpus: cpus}
	r.steps = append(r.steps, s)
	r.work.add(cpus)
	return s
}

// ended removes s, which started returned and which is not frozen.
func (r *runningSteps) ended(s *runningStep) {
	r.steps = slices.DeleteFunc(r.steps, func(other *runningStep) bool { return other == s })
	r.work.add(-s.cpus)
}

// startFreeze records that s, which is not frozen, is frozen from now on.
func (r *runningSteps) startFreeze(s *runningStep) {
	s.freeze = &stepFreeze{since: time.Now(), state: stepFrozen}
	r.work.freeze(s.cpus)
}

// endFreeze records that s, which is frozen, is no longer frozen, and adds
// the time it was frozen to s.frozenFor.
func (r *runningSteps) endFreeze(s *runningStep) {
	s.frozenFor += time.Since(s.freeze.since)
	s.freeze = nil
	r.work.thaw(s.cpus)
}

// anyFrozen reports whether a running step is frozen.
func (r *runningSteps) anyFrozen() bool {
	return slices.ContainsFunc(r.steps, (*runningStep).frozen)
}

// oldestThawable returns the thawable step that started first, and nil when
// no step is thawable.
func (r *runningSteps) oldestThawable() *runningStep {
	return r.first((*runningStep).thawable)
}

// oldestUnfrozen returns the step that started first of those that are not
// frozen, and nil when every running step is frozen.
func (r *runningSteps) oldestUnfrozen() *runningStep {
	return r.first(func(s *runningStep) bool { return !s.frozen() })
}

// unfrozen returns the running steps that are not frozen, in start order.
func (r *runningSteps) unfrozen() []*runningStep {
	return slices.DeleteFunc(slices.Clone(r.steps), (*runningStep).frozen)
}

// alone returns the one running step that is not frozen, and nil when every
// running step is frozen or when two or more are not.
func (r *runningSteps) alone() *runningStep {
	if unfrozen := r.unfrozen(); len(unfrozen) == 1 {
		return unfrozen[0]
	}
	return nil
}

// first returns the step that started first of those that match, and nil
// when none matches.
func (r *runningSteps) first(match func(*runningStep) bool) *runningStep {
	if i := slices.IndexFunc(r.steps, match); i >= 0 {
		return r.steps[i]
	}
	return nil
}

// last returns the step that started last of those that match, and nil
// when none matches.
func (r *runningSteps) last(match func(*runningStep) bool) *runningStep {
	for _, s := range slices.Backward(r.steps) {
		if match(s) {
			return s
		}
	}
	return nil
}

// newestFreezable returns the step that started last of the steps that run
// in a separate cgroup and are not frozen, and nil when there is none or
// when only one running step is not frozen.
func (r *runningSteps) newestFreezable() *runningStep {
	if len(r.unfrozen()) < 2 {
		return nil
	}
	return r.last(func(s *runningStep) bool { return !s.frozen() && s.cgroup != nil })
}

// unfrozenGrowth returns the sum of growth over the running steps that are
// not frozen.
func (r *runningSteps) unfrozenGrowth(growth map[*runningStep]machineresources.Bytes) machineresources.Bytes {
	var sum machineresources.Bytes
	for _, s := range r.steps {
		if !s.frozen() {
			sum += growth[s]
		}
	}
	return sum
}

// killedMemory returns the sum of freedByKill over the running steps that
// the freezer killed to free their memory, and that did not exit yet.
func (r *runningSteps) killedMemory(freedByKill map[*runningStep]machineresources.Bytes) machineresources.Bytes {
	var sum machineresources.Bytes
	for _, s := range r.steps {
		if s.killedForMemory() {
			sum += freedByKill[s]
		}
	}
	return sum
}

// readUse returns the memory of the running steps. A step may still take
// the estimate set for it minus the memory used now in its cgroup, and the
// whole estimate without a separate cgroup, as the memory it uses is not
// measured. A step past the estimate set for it may take nothing more, so
// in a sum it does not hide the memory that the other steps may still take.
// used and freedByKill count only the steps in separate cgroups.
// freedByKill covers the steps that are not frozen too, as freezeToFit may
// freeze them at the same reading.
func (r *runningSteps) readUse(estimates *stepEstimates) (stepsMemory, error) {
	use := stepsMemory{
		growth:      make(map[*runningStep]machineresources.Bytes, len(r.steps)),
		freedByKill: make(map[*runningStep]machineresources.Bytes, len(r.steps)),
	}
	for _, s := range r.steps {
		estimate := estimates.estimate(s.step)
		if s.cgroup == nil {
			use.growth[s] = estimate
			continue
		}
		current, err := s.cgroup.Current()
		if err != nil {
			return stepsMemory{}, err
		}
		use.growth[s] = estimate - min(estimate, current)
		use.used += current
		freed, err := s.cgroup.MemoryFreedByKill()
		if err != nil {
			return stepsMemory{}, err
		}
		use.freedByKill[s] = freed
	}
	return use, nil
}

// memoryBudget is the free memory left for the steps that get a slot next.
type memoryBudget struct {
	estimates *stepEstimates
	left      machineresources.Bytes
	// ceiling is the most memory that can become free: the free memory
	// and the memory that the running steps use now.
	ceiling machineresources.Bytes
	hold    *memoryHold
}

// newMemoryBudget returns the budget for the memory read in now, less the
// memory reserved in now for the running steps and notStarted, the
// estimates of the steps that got a slot and did not start yet. It ends the
// hold when the held step needs more than the most memory that can become
// free, as such a step runs only alone.
func newMemoryBudget(estimates *stepEstimates, hold *memoryHold, now memoryUse, notStarted machineresources.Bytes) memoryBudget {
	b := memoryBudget{
		estimates: estimates,
		left:      now.free - min(now.free, now.reserved+notStarted),
		ceiling:   now.free + now.used,
		hold:      hold,
	}
	hold.endAbove(b.ceiling, estimates)
	return b
}

// waitingFit is how a waiting step fits in a memory budget.
type waitingFit struct{ name string }

var (
	// stepFits: the step fits in the memory that it may take.
	stepFits = waitingFit{"fits"}
	// stepDoesNotFit: the step does not fit, and a step behind it in rank
	// order may.
	stepDoesNotFit = waitingFit{"does not fit"}
	// noStepFits: neither the step nor any step behind it in rank order
	// fits.
	noStepFits = waitingFit{"no step fits"}
)

// fitWaiting returns how the step of ticket that waits at place fits in
// the budget. A step that does not fit starts the hold, or takes it over
// with the memory left over when it ranks before the held step in the same
// semaphore, unless it needs more than the most memory that can become
// free. The budget changes only once the step got the slot, as take
// describes.
func (b *memoryBudget) fitWaiting(ticket *slotTicket, place slotPlace) waitingFit {
	e := b.estimates.estimate(ticket.step)
	room := b.hold.available(b.hold.limits(ticket, place), b.left)
	if e <= room {
		return stepFits
	}
	if e <= b.ceiling {
		b.hold.holdFor(ticket, place, b.left)
	}
	// The steps behind it may take at most room, as the hold limits each
	// step that ranks after the held step.
	if room < b.estimates.smallest {
		return noStepFits
	}
	return stepDoesNotFit
}

// fitsSmallest reports whether the memory left fits the smallest estimate,
// below which no step fits.
func (b *memoryBudget) fitsSmallest() bool {
	return b.left >= b.estimates.smallest
}

// take subtracts the estimate of the step of ticket, which got a slot at
// place after fitWaiting found that it fits.
func (b *memoryBudget) take(ticket *slotTicket, place slotPlace) {
	e := b.estimates.estimate(ticket.step)
	b.hold.take(b.hold.limits(ticket, place), e)
	b.left -= e
}

// takeComing subtracts the estimate for a step still to come, and returns
// whether it fits. The step counts at the largest estimate, as it may run
// any command.
func (b *memoryBudget) takeComing() bool {
	e := b.estimates.largest
	limited := b.hold.limitsComing()
	if e > b.hold.available(limited, b.left) {
		return false
	}
	b.hold.take(limited, e)
	b.left -= e
	return true
}

// memoryHold holds the memory that becomes free for one waiting step that
// was passed over, as it did not fit in the memory left. While the hold
// lasts, the other steps get only the memory that was left when the hold
// started, less what they took of it since, so that they cannot make the
// held step wait longer. A step that waits on the same semaphore and ranks
// before the held step is not limited. The hold ends once the held step
// gets a slot or stops waiting, or needs more than the most memory that can
// become free.
type memoryHold struct {
	// held is the step held for, and nil while no hold lasts.
	held *heldStep
}

// heldStep is a step that memory is held for.
type heldStep struct {
	ticket *slotTicket
	place  slotPlace
	// leftOver is the memory left for the other steps.
	leftOver machineresources.Bytes
}

// holdFor starts the hold for the step of ticket that waits at place, with
// left as the memory left over. When a hold lasts for a step that ranks
// after it in the same semaphore, the hold moves to it with the memory left
// over now.
func (h *memoryHold) holdFor(ticket *slotTicket, place slotPlace, left machineresources.Bytes) {
	switch {
	case h.held == nil:
		h.held = &heldStep{ticket: ticket, place: place, leftOver: left}
	case place.before(h.held.place):
		h.held = &heldStep{ticket: ticket, place: place, leftOver: h.held.leftOver}
	}
}

// limits reports whether the hold limits the step of ticket that waits at
// place to the memory left over.
func (h *memoryHold) limits(ticket *slotTicket, place slotPlace) bool {
	return h.held != nil && h.held.ticket != ticket && !place.before(h.held.place)
}

// limitsComing reports whether the hold limits a step still to come to the
// memory left over.
func (h *memoryHold) limitsComing() bool {
	return h.held != nil
}

// available returns the memory of left that a step may take: all of it,
// and at most the memory left over where the hold limits the step.
func (h *memoryHold) available(limited bool, left machineresources.Bytes) machineresources.Bytes {
	if limited {
		return min(left, h.held.leftOver)
	}
	return left
}

// take subtracts e, the memory that a step takes, from the memory left
// over where the hold limits the step.
func (h *memoryHold) take(limited bool, e machineresources.Bytes) {
	if limited {
		h.held.leftOver -= e
	}
}

func (h *memoryHold) end(ticket *slotTicket) {
	if h.held != nil && h.held.ticket == ticket {
		h.held = nil
	}
}

// endAbove ends the hold when the held step needs more than ceiling.
func (h *memoryHold) endAbove(ceiling machineresources.Bytes, estimates *stepEstimates) {
	if h.held != nil && estimates.estimate(h.held.ticket.step) > ceiling {
		h.held = nil
	}
}

// newStepEstimates returns the estimates that start from the peaks that
// steps used when they last ran in earlier builds. The estimate of each
// command starts at the largest peak of the steps that run it.
func newStepEstimates(recorded []recordedStep) stepEstimates {
	e := stepEstimates{
		peaks:    newStepIndex[machineresources.Bytes](),
		smallest: math.MaxUint64,
	}
	for _, r := range recorded {
		if r.usage.peak == nil {
			continue
		}
		e.peaks.steps[r.step.output] = *r.usage.peak
		e.raiseCommand(r.step.command, *r.usage.peak)
	}
	return e
}

// raiseCommand raises the estimate of command to peak. Every peak set
// passes here, so it also lowers the smallest peak.
func (e *stepEstimates) raiseCommand(command CommandDigest, peak machineresources.Bytes) {
	e.smallest = min(e.smallest, peak)
	if peak > e.peaks.byCommand[command] {
		e.peaks.byCommand[command] = peak
		e.largest = max(e.largest, peak)
	}
}

// estimate returns the estimate of step.
func (e *stepEstimates) estimate(step slotStep) machineresources.Bytes {
	if p, ok := e.peaks.lookup(step); ok {
		return p
	}
	return e.largest
}

// measured sets the most memory that step used in a run, and returns the
// peak recorded for the step and true when it changed. The peak of a
// completed run replaces the recorded peak. The peak of a run that did not
// complete only raises the recorded peak and the estimate of the command, as
// the step may need more when it runs to the end.
func (e *stepEstimates) measured(step slotStep, peak machineresources.Bytes, completed bool) (machineresources.Bytes, bool) {
	e.raiseCommand(step.command, peak)
	recorded, ok := e.peaks.steps[step.output]
	unchanged := peak == recorded
	if !completed {
		unchanged = !ok || peak <= recorded
	}
	if unchanged {
		return recorded, false
	}
	e.peaks.steps[step.output] = peak
	return peak, true
}

// firstStepGate delays the steps of a command without an estimate until
// the step of the command that runs first finished, so many steps of a
// command that needs more memory than any command before do not start at
// once.
type firstStepGate struct {
	// firstSteps are closed when the step of a command without an estimate
	// that runs first finished, by command.
	firstSteps map[CommandDigest]chan struct{}
}

func newFirstStepGate() firstStepGate {
	return firstStepGate{firstSteps: make(map[CommandDigest]chan struct{})}
}

// await returns a channel to wait on before step may wait for a slot, and
// nil when it may wait for a slot now. When the command of step has no
// estimate and step gets nil, it is the first step of that command to run,
// for which await returns true. That step must call done once it finished.
func (g *firstStepGate) await(step slotStep, estimates *stepEstimates) (<-chan struct{}, bool) {
	if _, ok := estimates.peaks.byCommand[step.command]; ok {
		return nil, false
	}
	if done, ok := g.firstSteps[step.command]; ok {
		return done, false
	}
	g.firstSteps[step.command] = make(chan struct{})
	return nil, true
}

// done closes the channel that the steps of command wait on.
func (g *firstStepGate) done(command CommandDigest) {
	if done, ok := g.firstSteps[command]; ok {
		close(done)
		delete(g.firstSteps, command)
	}
}
