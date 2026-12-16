// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package soongutil

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	pb "go.chromium.org/build/siso/toolsupport/soongutil/proto"
)

type gatedWriter struct {
	firstWrite chan struct{}
	unblock    chan struct{}
	once       sync.Once
	mu         sync.Mutex
	buf        bytes.Buffer
}

func (w *gatedWriter) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.firstWrite) })
	<-w.unblock
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func decodeMessages(t *testing.T, raw []byte) []*pb.Status {
	t.Helper()
	var msgs []*pb.Status
	for len(raw) > 0 {
		size, n := protowire.ConsumeVarint(raw)
		if n < 0 {
			t.Fatalf("invalid varint: %v", protowire.ParseError(n))
		}
		raw = raw[n:]
		if uint64(len(raw)) < size {
			t.Fatalf("truncated message: have %d bytes, want %d", len(raw), size)
		}
		m := &pb.Status{}
		if err := proto.Unmarshal(raw[:size], m); err != nil {
			t.Fatalf("proto.Unmarshal: %v", err)
		}
		msgs = append(msgs, m)
		raw = raw[size:]
	}
	return msgs
}

func TestFrontendDoesNotBlockWhenWriterStalls(t *testing.T) {
	t.Parallel()
	w := &gatedWriter{
		firstWrite: make(chan struct{}),
		unblock:    make(chan struct{}),
	}
	f := NewFrontend(context.Background(), w)

	// Send far more messages than the old 10,000-element channel capacity
	// while the FIFO writer is completely blocked.
	const total = 15000
	f.PlanHasTotalSteps(1)
	<-w.firstWrite
	for i := 2; i <= total; i++ {
		f.PlanHasTotalSteps(i)
	}

	// Unblock writer and verify all messages arrive in exact FIFO order.
	close(w.unblock)
	f.Close()

	msgs := decodeMessages(t, w.buf.Bytes())
	if len(msgs) != total {
		t.Fatalf("decoded %d messages, want %d", len(msgs), total)
	}
	for i, m := range msgs {
		got := m.GetTotalEdges().GetTotalEdges()
		want := uint32(i + 1)
		if got != want {
			t.Fatalf("message[%d] TotalEdges = %d, want %d", i, got, want)
		}
	}
}

type failWriter struct {
	err error
}

func (w failWriter) Write([]byte) (int, error) {
	return 0, w.err
}

func TestFrontendWriterFailureDropsSubsequentMessagesWithoutBlocking(t *testing.T) {
	t.Parallel()
	f := NewFrontend(context.Background(), failWriter{err: errors.New("broken pipe")})
	f.PlanHasTotalSteps(1)
	<-f.done

	// Subsequent sends and Close must not block or panic after writer failure.
	for i := 2; i <= 100; i++ {
		f.PlanHasTotalSteps(i)
	}
	f.Close()
	f.Close()
}

func TestFrontendConcurrentEnqueuesAndClose(t *testing.T) {
	t.Parallel()
	f := NewFrontend(context.Background(), io.Discard)
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 500 {
				f.Infof("worker %d msg %d", id, i)
			}
		}(g)
	}
	wg.Wait()
	f.Close()
}
