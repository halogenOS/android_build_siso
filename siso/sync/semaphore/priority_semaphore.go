// Copyright 2025 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package semaphore

import (
	"container/heap"
	"context"
	"iter"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc/status"

	"go.chromium.org/build/siso/o11y/clog"
	"go.chromium.org/build/siso/o11y/trace"
)

const (
	stateWaiting = iota
	stateAcquired
	stateCanceled
)

// request represents a pending request in the priority queue.
type request[T any] struct {
	requestState
	tag   T // see DoReportingWaiter
	ready chan int
	index int // The index of the request in the heap.
}

// requestState is the part of a request that a Waiter reads.
type requestState struct {
	rank  Rank
	state atomic.Int32
}

// Rank is the place of a waiting request in the order in which a
// Tagged semaphore grants slots.
type Rank struct {
	weight int
	// seq orders requests of equal weight by the time they began to
	// wait.
	seq uint64
}

// Before reports whether the semaphore grants a slot to the request of r
// before the request of o: the higher weight first, and of equal weights
// the request that began to wait first.
func (r Rank) Before(o Rank) bool {
	if r.weight != o.weight {
		return r.weight > o.weight
	}
	return r.seq < o.seq
}

// Waiter is a request that waits for a slot of a Tagged semaphore.
type Waiter struct {
	req *requestState
}

// Rank returns the place of the request in the order in which the
// semaphore grants slots.
func (w Waiter) Rank() Rank {
	return w.req.rank
}

// Waiting reports whether the request still waits: it neither got a slot
// nor stopped waiting.
func (w Waiter) Waiting() bool {
	return w.req.state.Load() == stateWaiting
}

// priorityQueue implements heap.Interface and holds requests.
// For now, it's a placeholder.
type priorityQueue[T any] []*request[T]

func (pq priorityQueue[T]) Len() int { return len(pq) }

func (pq priorityQueue[T]) Less(i, j int) bool {
	return pq[i].rank.Before(pq[j].rank)
}

func (pq priorityQueue[T]) Swap(i, j int) {
	pq[i], pq[j] = pq[j], pq[i]
	pq[i].index = i
	pq[j].index = j
}

func (pq *priorityQueue[T]) Push(x any) {
	n := len(*pq)
	req := x.(*request[T])
	req.index = n
	*pq = append(*pq, req)
}

func (pq *priorityQueue[T]) Pop() any {
	old := *pq
	n := len(old)
	req := old[n-1]
	old[n-1] = nil // avoid memory leak
	req.index = -1 // for safety
	*pq = old[0 : n-1]
	return req
}

// Tagged is a semaphore that prioritizes waiters by weight, and waiters of
// equal weight by the order in which they began to wait. Its capacity can
// change while it is in use. Each request carries a tag of type T, a value
// chosen by the caller that AddSlot and LimitToHeld return for the request.
type Tagged[T any] struct {
	name string

	mu       sync.Mutex
	capacity int
	used     countOverTime // held slots
	queued   countOverTime // requests waiting for a slot
	freeTIDs []int
	// heldTags are the tags of the requests that got the slots in use, by
	// the thread id of the slot.
	heldTags map[int]T
	pq       priorityQueue[T]
	// nextSeq is the seq of the next request that waits.
	nextSeq uint64
	// released is called after a released slot was removed, as
	// RemoveReleasedSlots describes. While it is nil, a released slot goes
	// to the next waiter.
	released func()

	waitSpanName string
	servSpanName string

	waits atomic.Int64
	reqs  atomic.Int64
}

// countOverTime is a count together with its sum over time: the time each
// value of the count lasted, multiplied by the value.
type countOverTime struct {
	n     int
	sum   time.Duration
	since time.Time // when n last changed
}

// set changes the count to n at now.
func (c *countOverTime) set(n int, now time.Time) {
	c.sum = c.total(now)
	c.n = n
	c.since = now
}

// total returns the sum of the count over time up to now.
func (c *countOverTime) total(now time.Time) time.Duration {
	return c.sum + time.Duration(c.n)*now.Sub(c.since)
}

// Prioritized is a Tagged semaphore whose requests carry no tag.
type Prioritized = Tagged[struct{}]

// NewPrioritized creates a new priority semaphore with a name and capacity.
func NewPrioritized(name string, n int) *Prioritized {
	return NewTagged[struct{}](name, n)
}

// NewTagged creates a new priority semaphore with a name and capacity,
// whose requests carry tags of type T.
func NewTagged[T any](name string, n int) *Tagged[T] {
	now := time.Now()
	s := &Tagged[T]{
		name:         name,
		capacity:     n,
		used:         countOverTime{since: now},
		queued:       countOverTime{since: now},
		freeTIDs:     newTIDs(n),
		heldTags:     make(map[int]T),
		waitSpanName: "wait:" + name,
		servSpanName: "serv:" + name,
	}
	heap.Init(&s.pq)
	return s
}

// newTIDs reserves n thread ids for trace rows of slots.
func newTIDs(n int) []int {
	startTID := int(tidCounter.Add(int64(n))) - n
	tids := make([]int, 0, n)
	for i := range n {
		tids = append(tids, startTID+i)
	}
	return tids
}

// takeFreeTIDLocked takes a slot for a request with tag and returns its
// thread id. s.mu must be held.
func (s *Tagged[T]) takeFreeTIDLocked(tag T) int {
	tid := s.freeTIDs[len(s.freeTIDs)-1]
	s.freeTIDs = s.freeTIDs[:len(s.freeTIDs)-1]
	s.heldTags[tid] = tag
	s.used.set(s.used.n+1, time.Now())
	return tid
}

// WaitAcquire acquires a semaphore slot, waiting if necessary.
// Higher weight requests are prioritized.
func (s *Tagged[T]) WaitAcquire(ctx context.Context, weight int) (context.Context, func(error), error) {
	var none T
	return s.waitAcquire(ctx, weight, none, func(Waiter) {})
}

// waitAcquire is WaitAcquire for a request with tag, and calls waiting with
// the request when the request has to wait for a slot, before it waits.
func (s *Tagged[T]) waitAcquire(ctx context.Context, weight int, tag T, waiting func(Waiter)) (context.Context, func(error), error) {
	_, waitSpan := trace.NewSpan(ctx, s.waitSpanName)
	waitSpan.SetAttr("weight", weight)
	s.waits.Add(1)
	defer waitSpan.Close(nil)
	defer s.waits.Add(-1)
	now := time.Now()

	s.mu.Lock()
	// If there's capacity, acquire immediately.
	if s.used.n < s.capacity {
		tid := s.takeFreeTIDLocked(tag)
		s.mu.Unlock()
		s.reqs.Add(1)
		ctx, servSpan := trace.NewSpan(ctx, s.servSpanName)
		servSpan.SetAttr("tid", tid)
		servSpan.SetAttr("weight", weight)
		return ctx, s.onServeCompleteFunc(servSpan, tid), nil
	}

	// Otherwise, wait in the priority queue.
	req := &request[T]{
		requestState: requestState{rank: Rank{weight: weight, seq: s.nextSeq}},
		tag:          tag,
		// A request gets one slot, so the send under s.mu never blocks.
		// The caller can then call NextWaiting from waiting.
		ready: make(chan int, 1),
	}
	s.nextSeq++
	heap.Push(&s.pq, req)
	s.queued.set(s.queued.n+1, time.Now())
	s.mu.Unlock()
	waiting(Waiter{req: &req.requestState})

	select {
	case tid := <-req.ready:
		// Acquired the semaphore.
		s.reqs.Add(1)
		if dur := time.Since(now); dur > 1*time.Second {
			clog.Infof(ctx, "wait-priority %s for %s (weight: %d)", s.name, dur, weight)
		}
		ctx, servSpan := trace.NewSpan(ctx, s.servSpanName)
		servSpan.SetAttr("tid", tid)
		servSpan.SetAttr("weight", weight)
		return ctx, s.onServeCompleteFunc(servSpan, tid), nil
	case <-ctx.Done():
		oerr := context.Cause(ctx)
		// Attempt to atomically cancel the request.
		if !req.state.CompareAndSwap(stateWaiting, stateCanceled) {
			// The request was already acquired. We lost the race.
			// Block until the ready signal is sent to maintain invariants.
			tid := <-req.ready
			s.reqs.Add(1)
			ctx, servSpan := trace.NewSpan(ctx, s.servSpanName)
			servSpan.SetAttr("tid", tid)
			servSpan.SetAttr("weight", weight)
			return ctx, s.onServeCompleteFunc(servSpan, tid), nil
		}

		// We successfully canceled. Remove from the queue.
		s.mu.Lock()
		if req.index != -1 {
			heap.Remove(&s.pq, req.index)
		}
		s.queued.set(s.queued.n-1, time.Now())
		s.mu.Unlock()
		return ctx, func(error) {}, oerr
	}
}

func (s *Tagged[T]) onServeCompleteFunc(servSpan *trace.Span, tid int) func(error) {
	return func(err error) {
		if servSpan != nil {
			st, ok := status.FromError(err)
			if !ok {
				st = status.FromContextError(err)
			}
			servSpan.Close(st.Proto())
		}
		s.privateRelease(tid)
	}
}

// privateRelease releases a semaphore slot.
func (s *Tagged[T]) privateRelease(tid int) {
	s.mu.Lock()
	released := s.released
	// A slot held beyond a reduced capacity is not handed on.
	if withinCapacity := s.used.n <= s.capacity; withinCapacity && released == nil {
		if req := s.popWaiterLocked(); req != nil {
			s.heldTags[tid] = req.tag
			req.ready <- tid
			s.mu.Unlock()
			return
		}
	} else if withinCapacity {
		s.capacity--
	}
	delete(s.heldTags, tid)
	s.freeTIDs = append(s.freeTIDs, tid)
	s.used.set(s.used.n-1, time.Now())
	s.mu.Unlock()
	if released != nil {
		released()
	}
}

// RemoveReleasedSlots makes the semaphore remove each slot that a request
// releases, in place of handing it to the next waiter, and call released
// once the slot is removed, without the lock of s held. AddSlot then decides
// every slot that a waiter gets. With a nil released, a released slot goes
// to the next waiter again.
func (s *Tagged[T]) RemoveReleasedSlots(released func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.released = released
}

// popWaiterLocked removes the waiting request with the highest weight from
// the queue, marks it acquired and returns it. It returns nil when no
// request waits. s.mu must be held.
func (s *Tagged[T]) popWaiterLocked() *request[T] {
	for s.pq.Len() > 0 {
		req := heap.Pop(&s.pq).(*request[T])
		if req.state.CompareAndSwap(stateWaiting, stateAcquired) {
			s.queued.set(s.queued.n-1, time.Now())
			return req
		}
		// The request was canceled, try the next one.
	}
	return nil
}

// NextWaiting returns the ranks of at most n waiting requests, in rank
// order, the order in which AddSlot asks about them. A request that AddSlot
// passes over stays in the queue, so a request behind it can get a slot
// first. It returns none for an n below 1.
func (s *Tagged[T]) NextWaiting(n int) []Rank {
	if n < 1 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	next := make([]Rank, 0, min(n, s.pq.Len()))
	for req := range s.waitingLocked() {
		next = append(next, req.rank)
		if len(next) == n {
			break
		}
	}
	return next
}

// waitingLocked returns the waiting requests in rank order. The queue must
// not change while the sequence is walked. s.mu must be held.
func (s *Tagged[T]) waitingLocked() iter.Seq[*request[T]] {
	return func(yield func(*request[T]) bool) {
		// candidates are the indexes in s.pq whose parent was visited.
		// The request that ranks first is on top.
		candidates := heapIndexes[T]{pq: s.pq}
		if s.pq.Len() > 0 {
			candidates.indexes = []int{0}
		}
		for candidates.Len() > 0 {
			i := heap.Pop(&candidates).(int)
			if req := s.pq[i]; req.state.Load() == stateWaiting && !yield(req) {
				return
			}
			for _, child := range []int{2*i + 1, 2*i + 2} {
				if child < s.pq.Len() {
					heap.Push(&candidates, child)
				}
			}
		}
	}
}

// heapIndexes implements heap.Interface on indexes into pq, ordered as pq
// orders the requests at those indexes.
type heapIndexes[T any] struct {
	pq      priorityQueue[T]
	indexes []int
}

func (h *heapIndexes[T]) Len() int { return len(h.indexes) }

func (h *heapIndexes[T]) Less(i, j int) bool { return h.pq.Less(h.indexes[i], h.indexes[j]) }

func (h *heapIndexes[T]) Swap(i, j int) { h.indexes[i], h.indexes[j] = h.indexes[j], h.indexes[i] }

func (h *heapIndexes[T]) Push(x any) { h.indexes = append(h.indexes, x.(int)) }

func (h *heapIndexes[T]) Pop() any {
	n := len(h.indexes)
	i := h.indexes[n-1]
	h.indexes = h.indexes[:n-1]
	return i
}

// SetCapacity sets the number of slots to n. When n grows, waiters get the
// added slots right away. When n shrinks, held slots remain held until they
// are released, and no waiter gets a slot until fewer than n are held.
func (s *Tagged[T]) SetCapacity(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.capacity = n
	s.addMissingTIDsLocked()
	for s.used.n < s.capacity {
		req := s.popWaiterLocked()
		if req == nil {
			return
		}
		req.ready <- s.takeFreeTIDLocked(req.tag)
	}
}

// LimitToHeld sets the capacity to the slots in use, or to most when that
// is lower, and returns the tags of the requests that got the slots in use,
// one for each slot, in the order of the thread ids of the slots. Until
// AddSlot adds a slot, a waiter gets a slot only when a slot in use is
// released.
func (s *Tagged[T]) LimitToHeld(most int) []T {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.capacity = min(s.used.n, most)
	held := make([]T, 0, len(s.heldTags))
	for _, tid := range slices.Sorted(maps.Keys(s.heldTags)) {
		held = append(held, s.heldTags[tid])
	}
	return held
}

// Admission is the answer of an Admitter for a waiting request.
type Admission struct{ name string }

var (
	// Refuse adds no slot. It is the zero value of Admission.
	Refuse = Admission{}
	// Admit gives the added slot to the request.
	Admit = Admission{"admit"}
	// PassOver leaves the request in the queue, and asks about the request
	// after it.
	PassOver = Admission{"pass over"}
)

// Admitter chooses the request that gets the slot that AddSlot adds.
// AddSlot calls its methods under the lock that also covers the grant, so
// they must not call methods of the semaphore.
type Admitter[T any] interface {
	// Waiting returns the admission of the waiting request with tag, at
	// rank.
	Waiting(tag T, rank Rank) Admission
	// Granted is called once the request with tag, at rank, that Waiting
	// admitted got the slot.
	Granted(tag T, rank Rank)
	// FreeSlot reports whether to add a slot while no request waits. The
	// slot is then free for a request to come.
	FreeSlot() bool
}

// AddSlot adds one slot when admitter admits a request for it, or while no
// request waits, when admitter.FreeSlot accepts a free slot. It reports
// whether it added one. admitter.Waiting gets the waiting requests in rank
// order, and the first request that it admits gets the added slot. A
// request that it passes over is still in the queue. When it returns Refuse
// for a request, or PassOver for every waiting request, no slot is added.
// The requests of Do and WaitAcquire carry the zero value of T.
func (s *Tagged[T]) AddSlot(admitter Admitter[T]) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	passedOver := false
	for req := range s.waitingLocked() {
		switch admitter.Waiting(req.tag, req.rank) {
		case Refuse:
			return false
		case PassOver:
			passedOver = true
		case Admit:
			// A request that stopped waiting after it was visited is
			// removed by the waitAcquire call that queued it, and the
			// next request is asked.
			if req.state.CompareAndSwap(stateWaiting, stateAcquired) {
				heap.Remove(&s.pq, req.index)
				s.queued.set(s.queued.n-1, time.Now())
				s.addSlotLocked()
				req.ready <- s.takeFreeTIDLocked(req.tag)
				admitter.Granted(req.tag, req.rank)
				return true
			}
		}
	}
	if passedOver || !admitter.FreeSlot() {
		return false
	}
	s.addSlotLocked()
	return true
}

// addSlotLocked raises the capacity to one slot above the slots in use, or
// by one slot when it is above them already. s.mu must be held.
func (s *Tagged[T]) addSlotLocked() {
	s.capacity = max(s.capacity, s.used.n) + 1
	s.addMissingTIDsLocked()
}

// addMissingTIDsLocked reserves thread ids for the slots of the capacity
// that have none. s.mu must be held.
func (s *Tagged[T]) addMissingTIDsLocked() {
	if missing := s.capacity - s.used.n - len(s.freeTIDs); missing > 0 {
		s.freeTIDs = append(s.freeTIDs, newTIDs(missing)...)
	}
}

// Name returns name of the semaphore.
func (s *Tagged[T]) Name() string {
	return s.name
}

// Capacity returns capacity of the semaphore.
func (s *Tagged[T]) Capacity() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.capacity
}

// Usage is the use of a semaphore from its creation up to At, summed over
// time. The growth of a sum over an interval, divided by the interval, is
// the average count over the interval.
type Usage struct {
	At time.Time
	// HeldSlots is the time slots were held, summed over slots.
	HeldSlots time.Duration
	// Queued is the time requests waited for a slot, summed over requests.
	Queued time.Duration
}

// Usage returns the use of the semaphore up to now.
func (s *Tagged[T]) Usage() Usage {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	return Usage{At: now, HeldSlots: s.used.total(now), Queued: s.queued.total(now)}
}

// NumServs returns number of currently served.
func (s *Tagged[T]) NumServs() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.used.n
}

// NumWaits returns number of waiters.
func (s *Tagged[T]) NumWaits() int {
	return int(s.waits.Load())
}

// NumRequests returns total number of requests.
func (s *Tagged[T]) NumRequests() int {
	return int(s.reqs.Load())
}

// Do runs f under the semaphore with the given weight.
func (s *Tagged[T]) Do(ctx context.Context, weight int, f func(ctx context.Context) error) error {
	var none T
	return s.DoReportingWaiter(ctx, weight, none, func(Waiter) {}, f)
}

// DoReportingWaiter runs f under the semaphore with the given weight, for
// a request with tag. When the request has to wait for a slot, it first
// calls waiting with the request, in the goroutine of the caller and before
// f. waiting may call NextWaiting.
func (s *Tagged[T]) DoReportingWaiter(ctx context.Context, weight int, tag T, waiting func(Waiter), f func(ctx context.Context) error) (err error) {
	var done func(error)
	ctx, done, err = s.waitAcquire(ctx, weight, tag, waiting)
	if err != nil {
		return err
	}
	defer func() { done(err) }()

	// After acquiring, check if the context has been canceled.
	if ctx.Err() != nil {
		return ctx.Err()
	}

	err = f(ctx)
	return err
}
