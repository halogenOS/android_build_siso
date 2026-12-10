// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package build

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"go.chromium.org/build/siso/machineresources"
	"go.chromium.org/build/siso/sync/semaphore"
)

func newQuotaReader(t *testing.T, cpuMax string) *machineresources.Reader {
	t.Helper()
	cgDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(cgDir, "cpu.max"), []byte(cpuMax+"\n"), 0o644); err != nil {
		t.Fatalf("WriteFile(cpu.max) failed: %v", err)
	}
	reader, err := machineresources.NewReaderIn([]string{cgDir})
	if err != nil {
		t.Fatalf("machineresources.NewReaderIn(%q) failed: %v", cgDir, err)
	}
	return reader
}

func holdSlot(t *testing.T, ctx context.Context, sema *slotSemaphore, ticket *slotTicket) func() {
	t.Helper()
	acquired := make(chan struct{})
	release := make(chan struct{})
	errCh := make(chan error, 1)
	var wg sync.WaitGroup
	wg.Go(func() {
		errCh <- sema.DoReportingWaiter(ctx, 1, ticket, func(semaphore.Waiter) {}, func(context.Context) error {
			close(acquired)
			<-release
			return nil
		})
	})
	<-acquired
	return func() {
		close(release)
		wg.Wait()
		if err := <-errCh; err != nil {
			t.Errorf("DoReportingWaiter() failed: %v", err)
		}
	}
}

func TestTasksPerExpectedCPU(t *testing.T) {
	for _, tc := range []struct {
		name string
		m    slotMeasurement
		want float64
	}{
		{
			name: "zero_expected_returns_one",
			m: slotMeasurement{
				expected: 0,
				cpu:      machineresources.CPUUse{Used: 4, WaitingTasks: 2},
			},
			want: 1,
		},
		{
			name: "zero_runnable_lull_returns_one",
			m: slotMeasurement{
				expected: 8,
				cpu:      machineresources.CPUUse{Used: 0, WaitingTasks: 0},
			},
			want: 1,
		},
		{
			name: "single_threaded_active_reading",
			m: slotMeasurement{
				expected: 16,
				cpu:      machineresources.CPUUse{Used: 16, WaitingTasks: 0},
			},
			want: 1,
		},
		{
			name: "multithreaded_commands_scale_up_tasks_per_cpu",
			m: slotMeasurement{
				expected: 4,
				cpu:      machineresources.CPUUse{Used: 24, WaitingTasks: 8},
			},
			want: 8,
		},
		{
			name: "io_bound_commands_scale_down_tasks_per_cpu",
			m: slotMeasurement{
				expected: 16,
				cpu:      machineresources.CPUUse{Used: 4, WaitingTasks: 0},
			},
			want: 0.25,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.m.tasksPerExpectedCPU(); math.Abs(got-tc.want) > 1e-9 {
				t.Errorf("tasksPerExpectedCPU() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestLocalSlotSizer_SiblingLoadDoesNotCollapseToOneSlot(t *testing.T) {
	ctx := t.Context()
	reader := newQuotaReader(t, "100000 100000")
	local := newSlotSemaphore("local", 4)
	s := &localSlotSizer{
		reader:    reader,
		most:      5000,
		initial:   4,
		local:     local,
		estimates: newStepRecords(nil),
	}
	t.Cleanup(func() { s.threads.keepFor(0) })

	ticket := s.newTicket(slotStep{output: "a.o", command: digestByte(1)})
	ticket.running = &runningStep{step: ticket.step, cpus: 0.25}
	done := holdSlot(t, ctx, local, ticket)
	defer done()

	s.fitToCPU(ctx, slotMeasurement{
		held:     1,
		expected: 0.25,
		cpu:      machineresources.CPUUse{Used: 0.05, WaitingTasks: 0.20},
	})

	if got := local.Capacity(); got != 4 {
		t.Errorf("local.Capacity() under sibling load = %d, want 4", got)
	}
}

func TestLocalSlotSizer_CgroupThreadContentionCapsSlots(t *testing.T) {
	ctx := t.Context()
	reader := newQuotaReader(t, "100000 100000")
	local := newSlotSemaphore("local", 4)
	s := &localSlotSizer{
		reader:    reader,
		most:      5000,
		initial:   4,
		local:     local,
		estimates: newStepRecords(nil),
	}
	t.Cleanup(func() { s.threads.keepFor(0) })

	ticket := s.newTicket(slotStep{output: "mt.o", command: digestByte(1)})
	ticket.running = &runningStep{step: ticket.step, cpus: 0.25}
	done := holdSlot(t, ctx, local, ticket)
	defer done()

	s.fitToCPU(ctx, slotMeasurement{
		held:     1,
		expected: 0.25,
		cpu:      machineresources.CPUUse{Used: 0.25, WaitingTasks: 0.75},
	})

	if got := local.Capacity(); got != 1 {
		t.Errorf("local.Capacity() under cgroup thread contention = %d, want 1", got)
	}
}

func TestLocalSlotSizer_ZeroCPULullBoundedByCPUs(t *testing.T) {
	ctx := t.Context()
	reader := newQuotaReader(t, "100000 100000")
	local := newSlotSemaphore("local", 4)
	s := &localSlotSizer{
		reader:    reader,
		most:      5000,
		initial:   4,
		local:     local,
		estimates: newStepRecords(nil),
	}
	t.Cleanup(func() { s.threads.keepFor(0) })

	ticket := s.newTicket(slotStep{output: "lull.o", command: digestByte(1)})
	ticket.running = &runningStep{step: ticket.step, cpus: 1}
	done := holdSlot(t, ctx, local, ticket)
	defer done()

	s.fitToCPU(ctx, slotMeasurement{
		held:     1,
		expected: 1,
		cpu:      machineresources.CPUUse{Used: 0, WaitingTasks: 0},
	})

	if got := local.Capacity(); got != 1 {
		t.Errorf("local.Capacity() during zero-CPU lull = %d, want 1", got)
	}
}

func TestLocalSlotSizer_ReadingInterval(t *testing.T) {
	quotaReader := newQuotaReader(t, "100000 100000")
	sQuota := &localSlotSizer{
		reader:    quotaReader,
		estimates: newStepRecords(nil),
	}
	sQuota.estimates.cpu.observeTasksPerStep(8)
	if got := sQuota.readingInterval(); got != minReadingInterval {
		t.Errorf("readingInterval() under 1-CPU quota = %v, want %v", got, minReadingInterval)
	}

	hostReader, err := machineresources.NewReaderIn(nil)
	if err != nil {
		t.Fatalf("machineresources.NewReaderIn(nil) failed: %v", err)
	}
	sHost := &localSlotSizer{
		reader:    hostReader,
		estimates: newStepRecords(nil),
	}
	sHost.estimates.cpu.observeTasksPerStep(1)
	wantHost := max(hostReader.CPUResolution(), minReadingInterval)
	if got := sHost.readingInterval(); got != wantHost {
		t.Errorf("readingInterval() on host reader with 1 task = %v, want %v", got, wantHost)
	}

	sHost.estimates.cpu.observeTasksPerStep(hostReader.CPUs() * 2)
	wantClamped := max(time.Duration(float64(hostReader.CPUResolution())/hostReader.CPUs()), minReadingInterval)
	if got := sHost.readingInterval(); got != wantClamped {
		t.Errorf("readingInterval() on host reader with high tasks = %v, want %v", got, wantClamped)
	}
}
