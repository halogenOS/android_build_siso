// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package build

import (
	"math"
	"math/bits"
	"slices"

	"go.chromium.org/build/siso/machineresources"
	"go.chromium.org/build/siso/stepcgroup"
)

// uint128 is an exact 128-bit unsigned integer used to accumulate sums of
// squared byte peaks without floating-point drift or overflow.
type uint128 struct {
	hi, lo uint64
}

func square64(v uint64) uint128 {
	hi, lo := bits.Mul64(v, v)
	return uint128{hi: hi, lo: lo}
}

func (u uint128) add(o uint128) uint128 {
	lo, carry := bits.Add64(u.lo, o.lo, 0)
	hi, overflow := bits.Add64(u.hi, o.hi, carry)
	if overflow != 0 {
		return uint128{hi: math.MaxUint64, lo: math.MaxUint64}
	}
	return uint128{hi: hi, lo: lo}
}

func (u uint128) sub(o uint128) uint128 {
	lo, borrow := bits.Sub64(u.lo, o.lo, 0)
	hi, underflow := bits.Sub64(u.hi, o.hi, borrow)
	if underflow != 0 {
		return uint128{}
	}
	return uint128{hi: hi, lo: lo}
}

func (u uint128) div(d uint64) (q uint128, rem uint64) {
	q.hi, rem = bits.Div64(0, u.hi, d)
	q.lo, rem = bits.Div64(rem, u.lo, d)
	return q, rem
}

func (u uint128) bitLen() int {
	if u.hi > 0 {
		return 64 + bits.Len64(u.hi)
	}
	return bits.Len64(u.lo)
}

// peakRMS tracks the exact sum of squared peaks and count for a set of
// steps, yielding the root-mean-square estimate. RMS is at least the mean
// and at most the max, increases with spread across peaks, and equals the
// peak when all peaks match.
type peakRMS struct {
	sumSq uint128
	count uint64
}

func (a peakRMS) plus(peak machineresources.Bytes) peakRMS {
	return peakRMS{sumSq: a.sumSq.add(square64(uint64(peak))), count: a.count + 1}
}

func (a peakRMS) minus(peak machineresources.Bytes) peakRMS {
	if a.count == 0 {
		return peakRMS{}
	}
	return peakRMS{sumSq: a.sumSq.sub(square64(uint64(peak))), count: a.count - 1}
}

// rms returns the ceiling of the root-mean-square of the peaks in a, or 0
// where a has no peaks.
func (a peakRMS) rms() machineresources.Bytes {
	if a.count == 0 {
		return 0
	}
	q, rem := a.sumSq.div(a.count)
	bl := q.bitLen()
	if bl == 0 {
		if rem > 0 {
			return 1
		}
		return 0
	}
	var r uint64
	for bit := (bl+1)/2 - 1; bit >= 0; bit-- {
		cand := r | (uint64(1) << bit)
		sq := square64(cand)
		if sq.hi < q.hi || (sq.hi == q.hi && sq.lo <= q.lo) {
			r = cand
		}
	}
	sq := square64(r)
	if (sq.hi != q.hi || sq.lo != q.lo || rem != 0) && r < math.MaxUint64 {
		r++
	}
	return machineresources.Bytes(r)
}

// stepPeak records a step's peak memory together with the command whose
// accumulator holds it.
type stepPeak struct {
	command CommandDigest
	peak    machineresources.Bytes
}

// stepEstimates estimates the memory that local steps need. The estimate of
// a step is the most memory that the step used when it last ran, in this
// build or in an earlier one. A step without one gets the estimate of its
// command: the root-mean-square of the recorded peaks of steps running the
// same command on other files. A step of a command without an estimate gets
// the root-mean-square of all recorded step peaks.
type stepEstimates struct {
	// steps are the most memory that each step used when it last ran, with
	// the command whose RMS accumulator includes it.
	steps map[StepOutput]stepPeak
	// byCommand is the sum of squared peaks and count for each command.
	byCommand map[CommandDigest]peakRMS
	// total is the sum of squared peaks and count across all recorded
	// steps.
	total peakRMS
	// largest is the largest peak set so far, an upper bound used for
	// pre-created free slots that any arriving step may take unchecked.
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
	// growth is the memory that the running steps may still take, as
	// runningSteps.readUse returns it.
	growth machineresources.Bytes
	// used is the memory that the running steps use now, as
	// runningSteps.readUse returns it.
	used machineresources.Bytes
}

// runningSteps are the local steps that run, in start order.
type runningSteps struct {
	steps []*runningStep
	// expected is the sum of the CPUs expected for the steps.
	expected expectedCPUs
}

// runningStep is a local step from the moment it starts until it ended.
type runningStep struct {
	step slotStep
	// cgroup is the cgroup that the step runs in, and nil when it runs
	// without a separate cgroup.
	cgroup *stepcgroup.Cgroup
	// cpus is the CPUs that the step was expected to use when it started.
	cpus float64
}

// started adds step, which runs in cgroup and is expected to use cpus,
// and returns it for ended.
func (r *runningSteps) started(step slotStep, cgroup *stepcgroup.Cgroup, cpus float64) *runningStep {
	s := &runningStep{step: step, cgroup: cgroup, cpus: cpus}
	r.steps = append(r.steps, s)
	r.expected.add(cpus)
	return s
}

// ended removes s, which started returned.
func (r *runningSteps) ended(s *runningStep) {
	r.steps = slices.DeleteFunc(r.steps, func(other *runningStep) bool { return other == s })
	r.expected.add(-s.cpus)
}

// readUse returns the memory that the running steps may still take, and
// the memory they use now in the cgroups they run in. growth is the sum of
// what each step may still take: the estimate set for it minus the memory
// used now in its cgroup, and the whole estimate for a step without a
// separate cgroup, as the memory it uses is not measured. A step past the
// estimate set for it adds nothing to growth, so it does not hide the
// memory that the other steps may still take. used counts only the steps
// in separate cgroups.
func (r *runningSteps) readUse(estimates *stepEstimates) (growth, used machineresources.Bytes, err error) {
	for _, s := range r.steps {
		estimate := estimates.estimate(s.step)
		if s.cgroup == nil {
			growth += estimate
			continue
		}
		current, err := s.cgroup.Current()
		if err != nil {
			return 0, 0, err
		}
		growth += estimate - min(estimate, current)
		used += current
	}
	return growth, used, nil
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

// newMemoryBudget returns the budget for the memory read in now, less
// notStarted, the estimates of the steps that got a slot and did not start
// yet. It ends the hold when the held step needs more than the most memory
// that can become free, as such a step runs only alone.
func newMemoryBudget(estimates *stepEstimates, hold *memoryHold, now memoryUse, notStarted machineresources.Bytes) memoryBudget {
	b := memoryBudget{
		estimates: estimates,
		left:      now.free - min(now.free, now.growth+notStarted),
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
// whether it fits. A pre-created free slot can be taken unchecked by any
// arriving step (including the largest step in the build), so it counts at
// the largest recorded peak.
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
// command starts at the root-mean-square peak of the steps that run it.
func newStepEstimates(recorded []recordedStep) stepEstimates {
	e := stepEstimates{
		steps:     make(map[StepOutput]stepPeak),
		byCommand: make(map[CommandDigest]peakRMS),
		smallest:  math.MaxUint64,
	}
	for _, r := range recorded {
		if r.usage.peak == nil || *r.usage.peak == 0 {
			continue
		}
		e.record(r.step, *r.usage.peak)
	}
	return e
}

// record sets peak as the recorded peak of step, in place of the peak
// before it, updating the RMS accumulators for its command and overall,
// and updating largest and smallest.
func (e *stepEstimates) record(step slotStep, peak machineresources.Bytes) {
	if prev, ok := e.steps[step.output]; ok {
		prevCmd := e.byCommand[prev.command].minus(prev.peak)
		if prevCmd.count == 0 {
			delete(e.byCommand, prev.command)
		} else {
			e.byCommand[prev.command] = prevCmd
		}
		e.total = e.total.minus(prev.peak)
	}
	e.byCommand[step.command] = e.byCommand[step.command].plus(peak)
	e.total = e.total.plus(peak)
	e.steps[step.output] = stepPeak{command: step.command, peak: peak}
	e.largest = max(e.largest, peak)
	e.smallest = min(e.smallest, peak)
}

// hasEstimates reports whether any step peak has been recorded.
func (e *stepEstimates) hasEstimates() bool {
	return e.total.count > 0
}

// unrecorded returns the estimate of a step of a command without a
// recorded peak: the root-mean-square of all recorded step peaks.
func (e *stepEstimates) unrecorded() machineresources.Bytes {
	return e.total.rms()
}

// estimate returns the estimate of step.
func (e *stepEstimates) estimate(step slotStep) machineresources.Bytes {
	if sp, ok := e.steps[step.output]; ok {
		return sp.peak
	}
	if cmd, ok := e.byCommand[step.command]; ok {
		return cmd.rms()
	}
	return e.unrecorded()
}

// measured sets the most memory that step used in a run, and returns the
// peak recorded for the step and true when it changed. A zero peak is
// ignored. The peak of a completed run replaces any recorded peak and
// updates the RMS estimates for its command and overall. The peak of an
// incomplete run records the peak if none was recorded yet or raises an
// already-recorded peak, as an incomplete run may not have reached its
// full memory use.
func (e *stepEstimates) measured(step slotStep, peak machineresources.Bytes, completed bool) (machineresources.Bytes, bool) {
	prev, ok := e.steps[step.output]
	if peak == 0 {
		return prev.peak, false
	}
	if ok && peak == prev.peak {
		return prev.peak, false
	}
	if !completed && ok && peak <= prev.peak {
		return prev.peak, false
	}
	e.record(step, peak)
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
	if _, ok := estimates.byCommand[step.command]; ok {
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
