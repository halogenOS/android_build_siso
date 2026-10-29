// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package runtimex

import (
	"math"
	"runtime/debug"
	"sync"
)

// threads owns the OS thread limit of the Go runtime and the share of it
// held by pools whose workers each block a thread, such as local steps
// waiting for the process they run and workers in stat calls.
var threads struct {
	mu       sync.Mutex
	blocking int // threads reserved for blocking workers
}

// ThreadLimit returns the number of OS threads the Go runtime allows.
func ThreadLimit() int {
	threads.mu.Lock()
	defer threads.mu.Unlock()
	return threadLimitLocked()
}

// threadLimitLocked reads the limit, which the runtime only reports when
// it is set. threads.mu must be held.
func threadLimitLocked() int {
	limit := debug.SetMaxThreads(math.MaxInt32)
	debug.SetMaxThreads(limit)
	return limit
}

// RaiseThreadLimit raises the number of OS threads the Go runtime allows
// to n. A lower n leaves the limit as it is.
func RaiseThreadLimit(n int) {
	threads.mu.Lock()
	defer threads.mu.Unlock()
	if n > threadLimitLocked() {
		debug.SetMaxThreads(n)
	}
}

// BlockingThreadShare returns how many of limit OS threads the blocking
// workers may use together. The other half is left to the rest of the
// process, which also blocks threads in file system calls and in calls to
// remote services, and which the runtime ends when it needs a thread over
// the limit.
func BlockingThreadShare(limit int) int {
	return limit / 2
}

// ReserveBlockingThreads reserves up to n threads of the share for blocking
// workers and returns how many it reserved.
func ReserveBlockingThreads(n int) int {
	threads.mu.Lock()
	defer threads.mu.Unlock()
	free := max(0, BlockingThreadShare(threadLimitLocked())-threads.blocking)
	reserved := min(n, free)
	threads.blocking += reserved
	return reserved
}

// ReleaseBlockingThreads returns n reserved threads to the share.
func ReleaseBlockingThreads(n int) {
	threads.mu.Lock()
	defer threads.mu.Unlock()
	threads.blocking -= n
}
