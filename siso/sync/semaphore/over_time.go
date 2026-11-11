// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package semaphore

import "time"

// OverTime is a value together with its sum over time: the time each value
// lasted, multiplied by the value. The growth of the sum over an interval,
// divided by the interval, is the average value over the interval. The
// zero OverTime is the value 0.
type OverTime[N int | float64] struct {
	value N
	sum   time.Duration
	since time.Time // when value last changed
}

// Value returns the value.
func (o *OverTime[N]) Value() N {
	return o.value
}

// Add adds delta to the value at now.
func (o *OverTime[N]) Add(delta N, now time.Time) {
	o.sum = o.Total(now)
	o.value += delta
	o.since = now
}

// Total returns the sum over time up to now.
func (o *OverTime[N]) Total(now time.Time) time.Duration {
	return o.sum + time.Duration(float64(o.value)*float64(now.Sub(o.since)))
}
