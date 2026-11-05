// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package build

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"go.chromium.org/build/siso/o11y/clog"
	"go.chromium.org/build/siso/runtimex"
	"go.chromium.org/build/siso/sync/semaphore"
)

// inputReadAhead reads the input files that local steps waiting for a
// slot need into the page cache, so that each step finds the files it needs
// there when it starts. A step starts when it gets a slot, whether those
// files were read ahead or not.
//
// For each semaphore, it reads ahead for the waiting steps in rank order,
// as semaphore.Tagged.NextWaiting returns them. A step passed over because
// it does not fit in the free memory keeps its rank, so it takes a place in
// the window while steps behind it get a slot first. A step that gets a
// slot without waiting is not read ahead. The window of a semaphore is the
// number of steps that are read ahead. A step must be in the window
// one read time before it starts for the files it needs to be read when it
// starts, so the window contains as many steps as start within one read
// time. A waiting step that gets a slot before a step in the window
// replaces the step in the window that gets a slot last, which goes back to
// waiting.
//
// The window starts at the next step. A round ends when as many steps
// started as the window contains. Then the window becomes the largest
// number of steps that started within one read time before any step of the
// round started, and the read time becomes the average duration of the
// read operations of the round. A read operation cut short by the start of
// its step counts with the time it took up to the start, as the read would
// have taken at least that long.
//
// Each step in the window is read by a worker of its own, which has a
// blocking thread reserved through runtimex. A semaphore has at most as
// many workers as its window contains. A worker stops between two blocks of
// a file once its step started or left the window. Two workers do not read
// the same file at once.
type inputReadAhead struct {
	// ctx is canceled when the build stops.
	ctx    context.Context
	cancel context.CancelFunc

	mu      sync.Mutex
	stopped bool
	workers sync.WaitGroup
	queues  map[*slotSemaphore]*readAheadQueue
	// reading contains the files that workers read.
	reading map[string]bool
}

// readAheadQueue contains the steps that wait for a slot of one semaphore.
type readAheadQueue struct {
	sema *slotSemaphore
	// tickets are the steps that wait for a slot or got one and did not
	// start yet, by the rank of their requests.
	tickets map[semaphore.Rank]*readAheadTicket
	// inWindow are the tickets in the window.
	inWindow map[semaphore.Rank]*readAheadTicket
	window   int
	// workers counts the workers that read for steps of the queue,
	// including workers of steps that left the window and did not stop
	// yet.
	workers int
	// readTime is the average duration of the read operations in the last
	// round that had any, or the duration of the first read operation
	// before such a round ended.
	readTime time.Duration
	// recentStarts are the times at which steps started within readTime
	// before the latest start, oldest first.
	recentStarts []time.Time
	round        readAheadRound
}

// readAheadRound is what one round measured.
type readAheadRound struct {
	starts int
	// mostStarts is the largest number of steps started within readTime
	// before any step of the round started.
	mostStarts int
	reads      int
	readTime   time.Duration // the sum of the read durations
}

// readAheadTicket follows one step from the moment it waits for a slot until
// it started or stopped waiting.
type readAheadTicket struct {
	readAhead *inputReadAhead
	queue     *readAheadQueue
	waiter    semaphore.Waiter
	rank      semaphore.Rank
	execRoot  string
	inputs    []string
	state     readAheadState
	readBegan time.Time
	// stopReading stops the worker of the step. It is nil when no worker
	// reads for the step.
	stopReading context.CancelFunc
}

// readAheadState is where a step is in the read-ahead.
type readAheadState struct{ name string }

var (
	// readAheadWaiting: the step waits outside the window.
	readAheadWaiting = readAheadState{"waiting"}
	// readAheadReading: the step is in the window, and a worker reads the
	// files it needs.
	readAheadReading = readAheadState{"reading"}
	// readAheadRead: the step is in the window, and the files it needs
	// were read.
	readAheadRead = readAheadState{"read"}
	// readAheadLeft: the step got a slot or stopped waiting.
	readAheadLeft = readAheadState{"left"}
)

// startInputReadAhead starts the read-ahead for one build with the exec
// root execRoot, which ends when ctx is done or stop is called. It fails
// when the file system of execRoot reports no block size for I/O.
func startInputReadAhead(ctx context.Context, execRoot string) (*inputReadAhead, error) {
	fi, err := os.Stat(execRoot)
	if err != nil {
		return nil, err
	}
	_, err = ioBlockSize(fi)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	return &inputReadAhead{
		ctx:     ctx,
		cancel:  cancel,
		queues:  make(map[*slotSemaphore]*readAheadQueue),
		reading: make(map[string]bool),
	}, nil
}

// stop stops the reads and waits for the workers.
func (r *inputReadAhead) stop() {
	r.mu.Lock()
	r.stopped = true
	r.mu.Unlock()
	r.cancel()
	r.workers.Wait()
}

// do runs f under sema with weight for the step of ticket with the inputs
// below execRoot, and reads those input files into the page cache while the
// step waits for a slot. The request for the slot is tagged with ticket.
// When the step has to wait, it calls waiting with the request, as
// semaphore.Tagged.DoReportingWaiter describes. With a nil r, it only runs
// f under sema.
func (r *inputReadAhead) do(ctx context.Context, sema *slotSemaphore, ticket *slotTicket, waiting func(semaphore.Waiter), weight int, execRoot string, inputs []string, f func(ctx context.Context) error) error {
	if r == nil {
		return sema.DoReportingWaiter(ctx, weight, ticket, waiting, f)
	}
	var t *readAheadTicket
	defer func() {
		if t != nil {
			t.leave()
		}
	}()
	return sema.DoReportingWaiter(ctx, weight, ticket, func(waiter semaphore.Waiter) {
		// waiting may wait while the sizer sizes the slots, which can give
		// the step a slot. A step that got one is not read ahead, so
		// waiting runs first.
		waiting(waiter)
		t = r.queue(sema, waiter, execRoot, inputs)
	}, func(ctx context.Context) error {
		if t != nil {
			t.start()
		}
		return f(ctx)
	})
}

// queue records a step with the inputs below execRoot, which waits for a
// slot of sema as waiter.
func (r *inputReadAhead) queue(sema *slotSemaphore, waiter semaphore.Waiter, execRoot string, inputs []string) *readAheadTicket {
	t := &readAheadTicket{
		readAhead: r,
		waiter:    waiter,
		rank:      waiter.Rank(),
		execRoot:  execRoot,
		inputs:    slices.Clone(inputs),
		state:     readAheadWaiting,
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	q, ok := r.queues[sema]
	if !ok {
		q = &readAheadQueue{
			sema:     sema,
			tickets:  make(map[semaphore.Rank]*readAheadTicket),
			inWindow: make(map[semaphore.Rank]*readAheadTicket),
			window:   1,
		}
		r.queues[sema] = q
	}
	t.queue = q
	q.tickets[t.rank] = t
	r.dispatchLocked(q)
	return t
}

// start records that the step got the slot.
func (t *readAheadTicket) start() {
	r := t.readAhead
	r.mu.Lock()
	defer r.mu.Unlock()
	q := t.queue
	if t.state == readAheadReading {
		q.measureRead(time.Since(t.readBegan))
	}
	q.measureStart(time.Now())
	r.removeLocked(t)
	r.dispatchLocked(q)
}

// leave records that the step no longer waits. It does nothing for a step
// that started.
func (t *readAheadTicket) leave() {
	r := t.readAhead
	r.mu.Lock()
	defer r.mu.Unlock()
	if t.state == readAheadLeft {
		return
	}
	r.removeLocked(t)
	r.dispatchLocked(t.queue)
}

// removeLocked removes the step from the queue it is in and stops its
// worker. r.mu must be held.
func (r *inputReadAhead) removeLocked(t *readAheadTicket) {
	delete(t.queue.tickets, t.rank)
	delete(t.queue.inWindow, t.rank)
	t.stopRead()
	t.state = readAheadLeft
}

// stopRead stops the worker of the step, if one reads for it. r.mu must be
// held.
func (t *readAheadTicket) stopRead() {
	if t.stopReading != nil {
		t.stopReading()
		t.stopReading = nil
	}
}

// dispatchLocked fills the window of q with the waiting steps in rank
// order, as semaphore.Tagged.NextWaiting returns them. It sends the
// steps in the window that wait behind it back to waiting, and starts a
// worker for each step that enters the window, as long as q has fewer
// workers than its window contains and blocking threads can be reserved. A
// step that got a slot is still in the window when it starts. r.mu must be
// held.
func (r *inputReadAhead) dispatchLocked(q *readAheadQueue) {
	if r.stopped {
		return
	}
	next := q.sema.NextWaiting(q.window)
	q.sendBackLocked(next)
	for _, rank := range next {
		// The read-ahead learns of a request only after the request began
		// to wait, so NextWaiting can return a rank that has no ticket yet.
		t, ok := q.tickets[rank]
		if !ok || t.state != readAheadWaiting {
			continue
		}
		if q.workers >= q.window || runtimex.ReserveBlockingThreads(1) == 0 {
			return
		}
		ctx, stopReading := context.WithCancel(r.ctx)
		t.state = readAheadReading
		t.readBegan = time.Now()
		t.stopReading = stopReading
		q.inWindow[rank] = t
		q.workers++
		r.workers.Go(func() {
			r.readInputs(ctx, t)
		})
	}
}

// sendBackLocked moves the steps in the window that still wait for a slot
// and are not among the ranks of next back to waiting. r.mu must be held.
func (q *readAheadQueue) sendBackLocked(next []semaphore.Rank) {
	for rank, t := range q.inWindow {
		if !t.waiter.Waiting() || slices.Contains(next, rank) {
			continue
		}
		t.stopRead()
		t.state = readAheadWaiting
		delete(q.inWindow, rank)
	}
}

// measureRead records a read operation for a step that took d. The first
// one sets the read time.
func (q *readAheadQueue) measureRead(d time.Duration) {
	q.round.reads++
	q.round.readTime += d
	if q.readTime == 0 {
		q.readTime = d
	}
}

// measureStart records a step that started at now, and sets the window and
// the read time at the end of a round.
func (q *readAheadQueue) measureStart(now time.Time) {
	expired := 0
	for expired < len(q.recentStarts) && now.Sub(q.recentStarts[expired]) > q.readTime {
		expired++
	}
	q.recentStarts = append(slices.Delete(q.recentStarts, 0, expired), now)
	q.round.starts++
	q.round.mostStarts = max(q.round.mostStarts, len(q.recentStarts))
	if q.round.starts < q.window {
		return
	}
	q.window = q.round.mostStarts
	if q.round.reads > 0 {
		q.readTime = q.round.readTime / time.Duration(q.round.reads)
	}
	q.round = readAheadRound{}
}

// readInputs reads the input files needed by the step into the page cache,
// other than the files that other workers read, until ctx is done.
func (r *inputReadAhead) readInputs(ctx context.Context, t *readAheadTicket) {
	paths := make([]string, 0, len(t.inputs))
	for _, input := range t.inputs {
		if !filepath.IsAbs(input) {
			input = filepath.Join(t.execRoot, input)
		}
		paths = append(paths, input)
	}
	claimed := r.claim(paths)
	defer r.finishReading(ctx, t, claimed)
	var buf []byte
	for _, path := range claimed {
		if ctx.Err() != nil {
			return
		}
		var err error
		buf, err = readAheadFile(ctx, path, buf)
		if err != nil {
			clog.Warningf(r.ctx, "could not read an input file into the page cache ahead of its step: %v", err)
		}
	}
}

// claim records that the caller reads paths, and returns the paths that
// other workers do not read, once each.
func (r *inputReadAhead) claim(paths []string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var claimed []string
	for _, path := range paths {
		if r.reading[path] {
			continue
		}
		r.reading[path] = true
		claimed = append(claimed, path)
	}
	return claimed
}

// readAheadFile reads the regular file at path to its end, so that it is
// in the page cache, in blocks of the I/O block size that its file system
// reports, and stops between two blocks when ctx is done. It reads into
// buf, and returns buf, grown when a block does not fit. It skips a file
// that it cannot stat or open, as the step reports the inputs it cannot
// read, and anything other than a regular file, as opening a named pipe
// waits for a writer.
func readAheadFile(ctx context.Context, path string, buf []byte) ([]byte, error) {
	fi, err := os.Stat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return buf, nil
	}
	blockSize, err := ioBlockSize(fi)
	if err != nil {
		return buf, fmt.Errorf("could not read %s: %w", path, err)
	}
	if cap(buf) < blockSize {
		buf = make([]byte, blockSize)
	}
	f, err := os.Open(path)
	if err != nil {
		return buf, nil
	}
	defer f.Close()
	for ctx.Err() == nil {
		_, err := f.Read(buf[:blockSize])
		if errors.Is(err, io.EOF) {
			return buf, nil
		}
		if err != nil {
			return buf, err
		}
	}
	return buf, nil
}

// finishReading returns the thread of the worker, releases the files it
// claimed, records the end of the read unless ctx stopped it, and starts
// the next workers.
func (r *inputReadAhead) finishReading(ctx context.Context, t *readAheadTicket, claimed []string) {
	runtimex.ReleaseBlockingThreads(1)
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, path := range claimed {
		delete(r.reading, path)
	}
	q := t.queue
	q.workers--
	// Every change of the state away from reading cancels ctx under r.mu,
	// so the step is still in the window while ctx is not done.
	if ctx.Err() == nil {
		t.stopRead()
		t.state = readAheadRead
		if len(claimed) > 0 {
			q.measureRead(time.Since(t.readBegan))
		}
	}
	r.dispatchLocked(q)
}
