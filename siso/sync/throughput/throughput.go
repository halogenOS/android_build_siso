// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package throughput

import (
	"cmp"
	"context"
	"math"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"

	"go.chromium.org/build/siso/runtimex"
	"go.chromium.org/build/siso/sync/semaphore"
)

// Run calls do for every index in [0, n) and returns the worker count that
// gave the most completions per second. name labels the worker slots in
// traces.
//
// The pool starts with runtimex.NumCPU() workers and searches for the
// worker count with the most completions per second for as long as it
// runs, with workerCountSearch.
// This keeps enough calls in flight when each call waits on a storage round
// trip, as stat does on a network file system, and follows the storage
// when its best count changes during the run.
//
// The workers reserve no threads of the blocking thread share in runtimex,
// because each call in do that blocks a thread waits for a thread of the
// share itself, as the calls of osfs do. At most as many workers run as
// the share has threads.
func Run(ctx context.Context, name string, n int, do func(context.Context, int) error) (int, error) {
	if n == 0 {
		return 0, nil
	}
	highest := int64(min(n, runtimex.BlockingThreadLimit()))
	search := newWorkerCountSearch(min(int64(runtimex.NumCPU()), highest), highest)
	first := search.start()
	p := &pool{
		n:        int64(n),
		slots:    semaphore.NewPrioritized(name, int(first.workers)),
		report:   make(chan struct{}, 1),
		finished: make(chan struct{}),
	}
	p.reportAt.Store(first.completions)
	eg, ctx := errgroup.WithContext(ctx)
	// A search needs a second count to compare with.
	if highest > 1 {
		eg.Go(func() error {
			return p.coordinate(ctx, search)
		})
	}
	var dispatchErr error
	for _, i := range stridedOrder(n, int(first.workers)) {
		_, release, err := p.slots.WaitAcquire(ctx, 0)
		if err != nil {
			dispatchErr = err
			break
		}
		eg.Go(func() error {
			err := do(ctx, i)
			release(err)
			if err != nil {
				return err
			}
			p.completed()
			return nil
		})
	}
	return int(search.base), cmp.Or(eg.Wait(), dispatchErr)
}

// stridedOrder returns the order in which Run calls do: it splits [0, n)
// into contiguous ranges and takes the next index of each range in turn.
// Callers list names of one directory next to each other, and a FUSE file
// system looks up the names of one directory one after another, so calls
// that run at the same time wait less for each other when they come from
// different ranges. Each range is still visited in order.
func stridedOrder(n, ranges int) []int {
	ranges = max(1, min(ranges, n))
	order := make([]int, 0, n)
	for step := 0; len(order) < n; step++ {
		for r := range ranges {
			if i := n*r/ranges + step; i < n*(r+1)/ranges {
				order = append(order, i)
			}
		}
	}
	return order
}

type pool struct {
	n     int64
	slots *semaphore.Prioritized // one slot per worker

	done     atomic.Int64 // number of completed calls
	reportAt atomic.Int64 // number of completed calls that wakes the coordinator

	report   chan struct{}
	finished chan struct{} // closed when every call has completed
}

func (p *pool) completed() {
	completed := p.done.Add(1)
	if completed == p.n {
		close(p.finished)
	}
	// Only the call that swaps reportAt sends, and the coordinator sets
	// reportAt again only after it has received, so the send never blocks.
	at := p.reportAt.Load()
	if completed >= at && p.reportAt.CompareAndSwap(at, math.MaxInt64) {
		p.report <- struct{}{}
	}
}

// coordinate measures the rate of completions over each window that search
// asks for and runs the next window with the worker count it asks for.
func (p *pool) coordinate(ctx context.Context, search *workerCountSearch) error {
	windowStart, windowStartDone := time.Now(), int64(0)
	for {
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-p.finished:
			return nil
		case <-p.report:
		}
		now, done := time.Now(), p.done.Load()
		// The monotonic clock counts nanoseconds, so a window that ended
		// after it started lasts at least one.
		elapsed := max(now.Sub(windowStart), time.Nanosecond)
		next := search.afterWindow(float64(done-windowStartDone) / elapsed.Seconds())
		p.slots.SetCapacity(int(next.workers))
		windowStart, windowStartDone = now, done
		p.reportAt.Store(done + next.completions)
	}
}

// searchStep is the next window that a workerCountSearch asks for.
type searchStep struct {
	workers     int64
	completions int64 // completions that end the window
}

// workerCountSearch searches for the worker count with the highest rate of
// completions. It compares a base count with a probe count one step away,
// in pairs of windows. The order alternates from pair to pair, so a steady
// change of the rate over time cancels out in the mean gain, and each pair
// starts at the count where the one before ended.
//
// A window ends after as many completions as the larger count of the pair
// has workers. By Little's law, that takes about one call latency, so both
// windows of a pair average the same number of calls. A window right after
// a change of the worker count is not measured: in it, added workers
// complete their first call and removed workers their last one.
//
// A probe that is faster becomes the base, and a second win in the same
// direction doubles the step. A probe that is slower, or one whose gain is
// smaller than the spread of one pair, turns the search around and halves
// the step, which never gets smaller than one worker. The base stays on a
// tie: a step too small for one pair to show its gain would otherwise move
// the base one step at a time in the same direction without any evidence.
type workerCountSearch struct {
	highest int64 // the highest count, set by the blocking thread share
	base    int64
	probe   int64
	step    int64 // signed: the probe is at base+step, within [1, highest]
	lastWon bool  // whether the last decision moved the base in the direction of step

	current    int64 // the count of the running window
	settling   bool  // whether the running window follows a change of count
	probeFirst bool  // whether the current pair starts at the probe
	inPair     bool  // whether the running window is the second of its pair
	firstRate  float64
	// gain is the rate at the probe minus the rate at the base, one sample
	// per pair of windows.
	gain sampleMean
}

func newWorkerCountSearch(initial, highest int64) *workerCountSearch {
	s := &workerCountSearch{highest: highest, base: initial, step: initial, current: initial}
	s.placeProbe()
	return s
}

// start returns the first window, at the base count with which the
// workers start.
func (s *workerCountSearch) start() searchStep {
	s.settling = true
	return s.stepAt(s.current)
}

// afterWindow takes the rate of completions of the window that ran and
// returns the next window.
func (s *workerCountSearch) afterWindow(rate float64) searchStep {
	if s.settling {
		s.settling = false
		return s.stepAt(s.current)
	}
	if !s.inPair {
		s.firstRate, s.inPair = rate, true
		return s.moveTo(s.pairCount(!s.probeFirst))
	}
	s.inPair = false
	gain := rate - s.firstRate
	if s.probeFirst {
		gain = -gain
	}
	s.gain.add(gain)
	s.probeFirst = !s.probeFirst
	switch s.gain.verdict() {
	case gainUndecided:
		return s.moveTo(s.pairCount(s.probeFirst))
	case probeFaster:
		if s.lastWon {
			s.step = max(min(2*s.step, s.highest), -s.highest)
		}
		s.base, s.lastWon = s.probe, true
	case probeSlower, gainNegligible:
		s.step = -halfStep(s.step)
		s.lastWon = false
	}
	s.gain, s.probeFirst = sampleMean{}, false
	s.placeProbe()
	return s.moveTo(s.base)
}

// pairCount returns the probe count when atProbe is set, else the base
// count.
func (s *workerCountSearch) pairCount(atProbe bool) int64 {
	if atProbe {
		return s.probe
	}
	return s.base
}

func (s *workerCountSearch) moveTo(count int64) searchStep {
	if count != s.current {
		s.current, s.settling = count, true
	}
	return s.stepAt(count)
}

func (s *workerCountSearch) stepAt(count int64) searchStep {
	return searchStep{workers: count, completions: max(s.base, s.probe)}
}

// placeProbe places the probe one step from the base, within the bounds of
// the count. At a bound, it turns around first.
func (s *workerCountSearch) placeProbe() {
	s.probe = min(max(s.base+s.step, 1), s.highest)
	if s.probe == s.base {
		s.step, s.lastWon = -s.step, false
		s.probe = min(max(s.base+s.step, 1), s.highest)
	}
}

func halfStep(step int64) int64 {
	if step < 0 {
		return min(step/2, -1)
	}
	return max(step/2, 1)
}

// sampleMean is the mean of samples and the sum of their squared
// deviations from it, updated one sample at a time with Welford's method.
type sampleMean struct {
	n    int
	mean float64
	m2   float64
}

func (m *sampleMean) add(x float64) {
	m.n++
	d := x - m.mean
	m.mean += d / float64(m.n)
	m.m2 += d * (x - m.mean)
}

type gainVerdict int

const (
	gainUndecided gainVerdict = iota
	probeFaster
	probeSlower
	// gainNegligible: the confidence interval of the mean gain is narrower
	// than the spread of the gain of one pair and still contains zero, so
	// any gain left is smaller than what one pair can show.
	gainNegligible
)

// verdict decides at 95 percent confidence, two-sided, whether the mean
// gain differs from zero. A wrong move costs a few pairs of windows before
// the search moves back, and at 95 percent one in twenty decisions on a
// count without a real gain moves anyway.
func (m sampleMean) verdict() gainVerdict {
	// The spread of the gains needs two samples.
	if m.n < 2 {
		return gainUndecided
	}
	spread := math.Sqrt(m.m2 / float64(m.n-1))
	halfWidth := studentT975(m.n-1) * spread / math.Sqrt(float64(m.n))
	switch {
	case m.mean > halfWidth:
		return probeFaster
	case -m.mean > halfWidth:
		return probeSlower
	case halfWidth <= spread:
		return gainNegligible
	}
	return gainUndecided
}

// studentT975 returns the 0.975 quantile of the Student t distribution with
// the given degrees of freedom, the critical value of a two-sided test at
// 95 percent confidence. The values for 1 to 30 degrees of freedom are from
// the NIST/SEMATECH e-Handbook of Statistical Methods, section 1.3.6.7.2,
// https://www.itl.nist.gov/div898/handbook/eda/section3/eda3672.htm
// (checked 2026-10-31). Above 30 it returns the value for 30, which is
// larger than the true value, so a decision there needs a little more
// evidence than 95 percent.
func studentT975(degrees int) float64 {
	table := [...]float64{
		12.706, 4.303, 3.182, 2.776, 2.571, 2.447, 2.365, 2.306, 2.262, 2.228,
		2.201, 2.179, 2.160, 2.145, 2.131, 2.120, 2.110, 2.101, 2.093, 2.086,
		2.080, 2.074, 2.069, 2.064, 2.060, 2.056, 2.052, 2.048, 2.045, 2.042,
	}
	return table[min(degrees, len(table))-1]
}
