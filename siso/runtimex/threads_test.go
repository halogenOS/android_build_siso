// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package runtimex

import (
	"context"
	"errors"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"testing"
)

// Calls never run more at once than the share has free threads, so calls
// that block in the file system stay under the thread limit of the
// runtime.
func TestCallOnBlockingThread_StaysInShare(t *testing.T) {
	const free, calls = 4, 64
	reserveShareBut(t, free)

	var running, peak atomic.Int64
	started := make(chan struct{}, calls)
	proceed := make(chan struct{})
	var wg sync.WaitGroup
	for range calls {
		wg.Go(func() {
			err := CallOnBlockingThread(t.Context(), func() error {
				recordPeak(&peak, running.Add(1))
				started <- struct{}{}
				<-proceed
				running.Add(-1)
				return nil
			})
			if err != nil {
				t.Error(err)
			}
		})
	}
	for range free {
		<-started
	}
	close(proceed)
	wg.Wait()

	if got := peak.Load(); got != free {
		t.Errorf("calls running on a thread at once, peak=%d, want %d", got, free)
	}
}

// A call completes while blocking workers use the whole share, and the
// calls waiting behind it run one at a time.
func TestCallOnBlockingThread_RunsOneCallAtATimeWhenShareIsUsedUp(t *testing.T) {
	const calls = 8
	reserveShareBut(t, 0)

	var running, peak atomic.Int64
	release := holdCallThread(t)
	var wg sync.WaitGroup
	for range calls {
		wg.Go(func() {
			err := CallOnBlockingThread(t.Context(), func() error {
				recordPeak(&peak, running.Add(1))
				running.Add(-1)
				return nil
			})
			if err != nil {
				t.Error(err)
			}
		})
	}
	release()
	wg.Wait()

	if got := peak.Load(); got != 1 {
		t.Errorf("calls running on a thread at once, peak=%d, want 1", got)
	}
}

// A call whose context ends while it waits returns the cause without
// running and leaves the queue, so it uses no thread of the share.
func TestCallOnBlockingThread_CancelledCallLeavesQueue(t *testing.T) {
	reserveShareBut(t, 0)
	release := holdCallThread(t)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := CallOnBlockingThread(ctx, func() error {
		t.Error("the cancelled call ran")
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("CallOnBlockingThread(cancelled)=%v, want %v", err, context.Canceled)
	}
	release()

	threads.mu.Lock()
	calls, waiting := threads.calls, len(threads.waiting)
	threads.mu.Unlock()
	if calls != 0 || waiting != 0 {
		t.Errorf("after the calls: calls=%d waiting=%d, want 0 and 0", calls, waiting)
	}
}

// A waiting call gets a thread as soon as the share has one free: when
// the blocking workers give a reserved thread back, and when the thread
// limit rises.
func TestCallOnBlockingThread_AdmittedWhenShareHasRoom(t *testing.T) {
	for _, tc := range []struct {
		name string
		// makeRoom frees a thread of the share, in which the test has
		// reserved extra threads.
		makeRoom func(t *testing.T, extra int)
	}{
		{
			name: "release",
			makeRoom: func(_ *testing.T, extra int) {
				ReleaseBlockingThreads(extra)
			},
		},
		{
			name: "raise",
			makeRoom: func(t *testing.T, extra int) {
				limit := ThreadLimit()
				t.Cleanup(func() {
					ReleaseBlockingThreads(extra)
					threads.mu.Lock()
					defer threads.mu.Unlock()
					debug.SetMaxThreads(limit)
					threads.limit = limit
				})
				RaiseThreadLimit(limit + 2)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The held call uses one of the two free threads, and
			// extra reserves the other.
			reserveShareBut(t, 2)
			release := holdCallThread(t)
			defer release()
			extra := ReserveBlockingThreads(1)
			if extra != 1 {
				t.Fatalf("ReserveBlockingThreads(1)=%d, want 1", extra)
			}
			w := queueWaitingCall(t)

			tc.makeRoom(t, extra)
			select {
			case <-w.admitted:
				releaseCallThread()
			default:
				t.Errorf("the waiting call did not get the thread made free")
			}
		})
	}
}

// reserveShareBut reserves all threads of the share but free until the
// test ends.
func reserveShareBut(t *testing.T, free int) {
	t.Helper()
	want := BlockingThreadLimit() - free
	reserved := ReserveBlockingThreads(want)
	t.Cleanup(func() { ReleaseBlockingThreads(reserved) })
	if reserved != want {
		t.Fatalf("ReserveBlockingThreads(%d)=%d, want all of them", want, reserved)
	}
}

// holdCallThread starts a call that uses a thread of the share until the
// returned function is called, which waits for the call to return.
func holdCallThread(t *testing.T) (release func()) {
	t.Helper()
	holding := make(chan struct{})
	proceed := make(chan struct{})
	done := make(chan error)
	go func() {
		done <- CallOnBlockingThread(t.Context(), func() error {
			close(holding)
			<-proceed
			return nil
		})
	}()
	<-holding
	return func() {
		close(proceed)
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
}

// queueWaitingCall queues a call that waits for a thread, as
// CallOnBlockingThread does when the share has no thread for it.
func queueWaitingCall(t *testing.T) *waitingCall {
	t.Helper()
	threads.mu.Lock()
	defer threads.mu.Unlock()
	if admitsCallLocked() {
		t.Fatalf("the share has a free thread: reserved=%d calls=%d limit=%d", threads.reserved, threads.calls, threads.limit)
	}
	w := &waitingCall{admitted: make(chan struct{})}
	threads.waiting = append(threads.waiting, w)
	return w
}

func recordPeak(peak *atomic.Int64, n int64) {
	for p := peak.Load(); n > p; p = peak.Load() {
		if peak.CompareAndSwap(p, n) {
			return
		}
	}
}
