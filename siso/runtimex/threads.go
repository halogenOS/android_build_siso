// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package runtimex

import (
	"context"
	"fmt"
	"math"
	"runtime/debug"
	"sync"
)

// threads owns the OS thread limit of the Go runtime and the share of it
// used by threads that block: the workers of pools that each block a
// thread, such as local steps waiting for the process they run, and single
// calls that block a thread, such as a file system call.
var threads struct {
	mu sync.Mutex
	// limit is the thread limit of the runtime. Only RaiseThreadLimit
	// changes it after init has read it.
	limit    int
	reserved int // threads reserved for blocking workers
	calls    int // threads used by calls of CallOnBlockingThread
	// waiting are the calls that wait for a thread, in the order they
	// began to wait.
	waiting []*waitingCall
}

// waitingCall is a call of CallOnBlockingThread that waits for a thread.
type waitingCall struct {
	admitted chan struct{} // closed when the call gets a thread
	// cancelled is set when the call stopped waiting before it got a
	// thread. It is read and set with threads.mu locked.
	cancelled bool
}

// init reads the limit, which the runtime only reports when it is set.
func init() {
	threads.limit = debug.SetMaxThreads(math.MaxInt32)
	debug.SetMaxThreads(threads.limit)
}

// ThreadLimit returns the number of OS threads the Go runtime allows.
func ThreadLimit() int {
	threads.mu.Lock()
	defer threads.mu.Unlock()
	return threads.limit
}

// RaiseThreadLimit raises the number of OS threads the Go runtime allows
// to n. A lower n leaves the limit as it is.
func RaiseThreadLimit(n int) {
	threads.mu.Lock()
	defer threads.mu.Unlock()
	if n > threads.limit {
		debug.SetMaxThreads(n)
		threads.limit = n
		admitWaitingLocked()
	}
}

// BlockingThreadShare returns how many of limit OS threads the blocking
// workers and calls may use together. The other half is left to the rest
// of the process, which also blocks threads in file system calls and in
// calls to remote services, and which the runtime ends when it needs a
// thread over the limit.
func BlockingThreadShare(limit int) int {
	return limit / 2
}

// BlockingThreadLimit returns how many OS threads the blocking workers and
// calls may use together under the thread limit of the runtime.
func BlockingThreadLimit() int {
	threads.mu.Lock()
	defer threads.mu.Unlock()
	return BlockingThreadShare(threads.limit)
}

// ReserveBlockingThreads reserves up to n threads of the share for blocking
// workers and returns how many it reserved.
func ReserveBlockingThreads(n int) int {
	threads.mu.Lock()
	defer threads.mu.Unlock()
	free := max(0, BlockingThreadShare(threads.limit)-threads.reserved-threads.calls)
	reserved := min(n, free)
	threads.reserved += reserved
	return reserved
}

// ReleaseBlockingThreads returns n reserved threads to the share.
func ReleaseBlockingThreads(n int) {
	threads.mu.Lock()
	defer threads.mu.Unlock()
	threads.reserved -= n
	admitWaitingLocked()
}

// CallOnBlockingThread calls call, which blocks the OS thread it runs on
// as a file system call does, once the share has a free thread for it,
// and returns what call returns. While it waits, it blocks no thread.
// When the blocking workers use the whole share, one call at a time still
// runs, so the calls complete. When ctx is done before the call gets a
// thread, it returns the cause of ctx without calling call.
//
// call must not call CallOnBlockingThread: with the share used up, the
// inner call would wait for the thread used by the outer call.
func CallOnBlockingThread(ctx context.Context, call func() error) error {
	if err := waitForCallThread(ctx); err != nil {
		return fmt.Errorf("could not get a thread for a blocking call: %w", err)
	}
	defer releaseCallThread()
	return call()
}

// waitForCallThread waits until the share has a thread for a call, first
// come first served, and counts the thread as used by the call.
func waitForCallThread(ctx context.Context) error {
	threads.mu.Lock()
	if len(threads.waiting) == 0 && admitsCallLocked() {
		threads.calls++
		threads.mu.Unlock()
		return nil
	}
	w := &waitingCall{admitted: make(chan struct{})}
	threads.waiting = append(threads.waiting, w)
	threads.mu.Unlock()
	select {
	case <-w.admitted:
		return nil
	case <-ctx.Done():
	}
	threads.mu.Lock()
	defer threads.mu.Unlock()
	select {
	case <-w.admitted:
		// The call got its thread before it stopped waiting.
		return nil
	default:
		w.cancelled = true
		return context.Cause(ctx)
	}
}

func releaseCallThread() {
	threads.mu.Lock()
	defer threads.mu.Unlock()
	threads.calls--
	admitWaitingLocked()
}

// admitWaitingLocked admits the waiting calls, first come first served,
// while the share has threads for them, and drops the calls that stopped
// waiting. threads.mu must be held.
func admitWaitingLocked() {
	for len(threads.waiting) > 0 && admitsCallLocked() {
		w := threads.waiting[0]
		threads.waiting[0] = nil
		threads.waiting = threads.waiting[1:]
		if !w.cancelled {
			threads.calls++
			close(w.admitted)
		}
	}
}

// admitsCallLocked reports whether a call may use a thread now: one of
// the share is free, or no other call runs. threads.mu must be held.
func admitsCallLocked() bool {
	return threads.reserved+threads.calls < BlockingThreadShare(threads.limit) || threads.calls == 0
}
