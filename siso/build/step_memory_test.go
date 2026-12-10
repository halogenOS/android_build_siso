// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package build

import (
	"context"
	"fmt"
	"math"
	"math/big"
	"sync"
	"testing"

	"go.chromium.org/build/siso/machineresources"
	"go.chromium.org/build/siso/stepcgroup"
	"go.chromium.org/build/siso/sync/semaphore"
)

const mib machineresources.Bytes = 1 << 20

func digestByte(b byte) CommandDigest {
	var d CommandDigest
	d[0] = b
	return d
}

func bytesPtr(b machineresources.Bytes) *machineresources.Bytes {
	return &b
}

func expectedRMS(peaks ...machineresources.Bytes) machineresources.Bytes {
	sumSq := new(big.Int)
	for _, p := range peaks {
		v := new(big.Int).SetUint64(uint64(p))
		sumSq.Add(sumSq, new(big.Int).Mul(v, v))
	}
	n := big.NewInt(int64(len(peaks)))
	q, rem := new(big.Int).QuoRem(sumSq, n, new(big.Int))
	r := new(big.Int).Sqrt(q)
	sq := new(big.Int).Mul(r, r)
	if sq.Cmp(q) != 0 || rem.Sign() != 0 {
		r.Add(r, big.NewInt(1))
	}
	return machineresources.Bytes(r.Uint64())
}

func TestStepEstimates_RMSAndLargestForTakeComing(t *testing.T) {
	cmdUniform := digestByte(1)
	cmdSkewed := digestByte(2)
	cmdLink := digestByte(3)
	cmdUnseen := digestByte(4)

	var recorded []recordedStep
	var allPeaks []machineresources.Bytes
	for i := range 10 {
		p := 50 * mib
		allPeaks = append(allPeaks, p)
		recorded = append(recorded, recordedStep{
			step:  slotStep{output: StepOutput(fmt.Sprintf("obj/uniform_%d.o", i)), command: cmdUniform},
			usage: stepUsage{peak: bytesPtr(p)},
		})
	}
	skewedPeaks := []machineresources.Bytes{2048 * mib}
	allPeaks = append(allPeaks, 2048*mib)
	recorded = append(recorded, recordedStep{
		step:  slotStep{output: "obj/huge.o", command: cmdSkewed},
		usage: stepUsage{peak: bytesPtr(2048 * mib)},
	})
	for i := range 10 {
		p := 50 * mib
		skewedPeaks = append(skewedPeaks, p)
		allPeaks = append(allPeaks, p)
		recorded = append(recorded, recordedStep{
			step:  slotStep{output: StepOutput(fmt.Sprintf("obj/small_%d.o", i)), command: cmdSkewed},
			usage: stepUsage{peak: bytesPtr(p)},
		})
	}
	for i := range 10000 {
		p := 50 * mib
		allPeaks = append(allPeaks, p)
		recorded = append(recorded, recordedStep{
			step:  slotStep{output: StepOutput(fmt.Sprintf("obj/bulk_%d.o", i)), command: cmdUniform},
			usage: stepUsage{peak: bytesPtr(p)},
		})
	}
	allPeaks = append(allPeaks, 18432*mib)
	recorded = append(recorded, recordedStep{
		step:  slotStep{output: "bin/huge_link", command: cmdLink},
		usage: stepUsage{peak: bytesPtr(18432 * mib)},
	})

	est := newStepEstimates(recorded)
	if !est.hasEstimates() {
		t.Fatalf("hasEstimates() = false, want true")
	}

	if got, want := est.estimate(slotStep{output: "obj/huge.o", command: cmdSkewed}), 2048*mib; got != want {
		t.Errorf("estimate(huge.o) = %d, want %d", got, want)
	}
	if got, want := est.estimate(slotStep{output: "obj/small_0.o", command: cmdSkewed}), 50*mib; got != want {
		t.Errorf("estimate(small_0.o) = %d, want %d", got, want)
	}
	if got, want := est.estimate(slotStep{output: "bin/huge_link", command: cmdLink}), 18432*mib; got != want {
		t.Errorf("estimate(huge_link) = %d, want %d", got, want)
	}
	if got, want := est.estimate(slotStep{output: "obj/uniform_new.o", command: cmdUniform}), 50*mib; got != want {
		t.Errorf("estimate(uniform_new.o) = %d, want %d", got, want)
	}

	wantSkewedRMS := expectedRMS(skewedPeaks...)
	if got := est.estimate(slotStep{output: "obj/skewed_new.o", command: cmdSkewed}); got != wantSkewedRMS {
		t.Errorf("estimate(skewed_new.o) = %d, want %d", got, wantSkewedRMS)
	}

	wantOverallRMS := expectedRMS(allPeaks...)
	if got := est.estimate(slotStep{output: "gen/contexts", command: cmdUnseen}); got != wantOverallRMS {
		t.Errorf("estimate(unrecorded command) = %d, want %d", got, wantOverallRMS)
	}

	var hold memoryHold
	tightBudget := newMemoryBudget(&est, &hold, memoryUse{free: 10240 * mib}, 0)
	if tightBudget.takeComing() {
		t.Errorf("takeComing() with 10 GiB free and 18 GiB largest = true, want false")
	}
	wideBudget := newMemoryBudget(&est, &hold, memoryUse{free: 20480 * mib}, 0)
	if !wideBudget.takeComing() {
		t.Fatalf("takeComing() with 20 GiB free and 18 GiB largest = false, want true")
	}
	if wantLeft := (20480 - 18432) * mib; wideBudget.left != wantLeft {
		t.Errorf("wideBudget.left after takeComing() = %d, want %d", wideBudget.left, wantLeft)
	}
}

func TestPeakRMS_EdgeCasesAndSaturation(t *testing.T) {
	if got := (peakRMS{}).rms(); got != 0 {
		t.Errorf("empty peakRMS.rms() = %d, want 0", got)
	}
	if got := (peakRMS{}).minus(100); got != (peakRMS{}) {
		t.Errorf("empty peakRMS.minus() = %+v, want zero", got)
	}

	for _, p := range []machineresources.Bytes{1, 123456789, math.MaxUint64} {
		if got := (peakRMS{}).plus(p).rms(); got != p {
			t.Errorf("single peakRMS(%d).rms() = %d, want %d", p, got, p)
		}
	}

	for _, tc := range []struct {
		name  string
		peaks []machineresources.Bytes
		want  machineresources.Bytes
	}{
		{name: "non_square_1_2", peaks: []machineresources.Bytes{1, 2}, want: 2},
		{name: "non_square_3_4", peaks: []machineresources.Bytes{3, 4}, want: 4},
		{name: "non_square_10_11", peaks: []machineresources.Bytes{10, 11}, want: 11},
		{name: "above_float64_precision", peaks: []machineresources.Bytes{(1 << 55) + 1, (1 << 55) + 3}, want: expectedRMS((1<<55)+1, (1<<55)+3)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var acc peakRMS
			for _, p := range tc.peaks {
				acc = acc.plus(p)
			}
			if got := acc.rms(); got != tc.want {
				t.Errorf("rms() = %d, want %d", got, tc.want)
			}
		})
	}

	blZeroWithRem := peakRMS{sumSq: uint128{lo: 1}, count: 2}
	if got := blZeroWithRem.rms(); got != 1 {
		t.Errorf("bl==0 with rem>0 rms() = %d, want 1", got)
	}
	blZeroNoRem := peakRMS{sumSq: uint128{}, count: 2}
	if got := blZeroNoRem.rms(); got != 0 {
		t.Errorf("bl==0 with rem==0 rms() = %d, want 0", got)
	}

	saturated := peakRMS{sumSq: uint128{hi: math.MaxUint64, lo: math.MaxUint64}, count: 1}
	if got := saturated.rms(); got != math.MaxUint64 {
		t.Errorf("saturated peakRMS.rms() = %d, want MaxUint64", got)
	}
	if got := (peakRMS{}).plus(math.MaxUint64).plus(math.MaxUint64); got.sumSq != (uint128{hi: math.MaxUint64, lo: math.MaxUint64}) {
		t.Errorf("uint128 overflow sumSq = %+v, want saturated MaxUint128", got.sumSq)
	}
	if got := (uint128{lo: 5}).sub(uint128{lo: 10}); got != (uint128{}) {
		t.Errorf("uint128 underflow sub = %+v, want zero", got)
	}

	const oneTiB machineresources.Bytes = 1 << 40
	var large peakRMS
	for range 1_000_000 {
		large = large.plus(oneTiB)
	}
	if got := large.rms(); got != oneTiB {
		t.Errorf("1,000,000 x 1 TiB rms() = %d, want %d", got, oneTiB)
	}
}

func TestStepEstimates_RecordCommandChange(t *testing.T) {
	cmdA := digestByte(1)
	cmdB := digestByte(2)
	cmdUnseen := digestByte(3)

	est := newStepEstimates(nil)
	est.record(slotStep{output: "a.o", command: cmdA}, 1000*mib)
	est.record(slotStep{output: "a.o", command: cmdB}, 200*mib)

	if _, ok := est.byCommand[cmdA]; ok {
		t.Errorf("byCommand[cmdA] still present after its only step moved to cmdB")
	}
	if got, want := est.estimate(slotStep{output: "other_b.o", command: cmdB}), 200*mib; got != want {
		t.Errorf("estimate(other_b.o) = %d, want %d", got, want)
	}
	if got, want := est.estimate(slotStep{output: "unseen", command: cmdUnseen}), 200*mib; got != want {
		t.Errorf("estimate(unseen) = %d, want %d", got, want)
	}
}

func TestStepEstimates_MeasuredEdgeCases(t *testing.T) {
	cmd := digestByte(1)
	stepA := slotStep{output: "a.o", command: cmd}
	stepB := slotStep{output: "b.o", command: cmd}
	stepUnseen := slotStep{output: "c.o", command: cmd}

	est := newStepEstimates(nil)
	if est.hasEstimates() {
		t.Fatalf("empty stepEstimates hasEstimates() = true, want false")
	}

	if peak, changed := est.measured(stepA, 0, true); changed || peak != 0 {
		t.Errorf("measured(stepA, 0, true) = (%d, %v), want (0, false)", peak, changed)
	}
	if est.hasEstimates() {
		t.Errorf("hasEstimates() after zero peak = true, want false")
	}

	if peak, changed := est.measured(stepA, 500*mib, false); !changed || peak != 500*mib {
		t.Fatalf("measured(unrecorded, 500MiB, incomplete) = (%d, %v), want (%d, true)", peak, changed, 500*mib)
	}
	if got, want := est.estimate(stepA), 500*mib; got != want {
		t.Errorf("estimate(stepA) after incomplete first run = %d, want %d", got, want)
	}

	if peak, changed := est.measured(stepA, 0, true); changed || peak != 500*mib {
		t.Errorf("measured(recorded, 0, true) = (%d, %v), want (%d, false)", peak, changed, 500*mib)
	}
	if est.smallest != 500*mib {
		t.Errorf("smallest after zero peak = %d, want %d", est.smallest, 500*mib)
	}

	if peak, changed := est.measured(stepA, 1000*mib, true); !changed || peak != 1000*mib {
		t.Fatalf("measured(stepA, 1000MiB, true) = (%d, %v), want (%d, true)", peak, changed, 1000*mib)
	}
	if peak, changed := est.measured(stepB, 200*mib, true); !changed || peak != 200*mib {
		t.Fatalf("measured(stepB, 200MiB, true) = (%d, %v), want (%d, true)", peak, changed, 200*mib)
	}
	if got, want := est.estimate(stepUnseen), expectedRMS(1000*mib, 200*mib); got != want {
		t.Errorf("estimate(stepUnseen) = %d, want %d", got, want)
	}

	if peak, changed := est.measured(stepA, 100*mib, true); !changed || peak != 100*mib {
		t.Fatalf("measured(stepA, 100MiB, true) = (%d, %v), want (%d, true)", peak, changed, 100*mib)
	}
	if got, want := est.estimate(stepA), 100*mib; got != want {
		t.Errorf("estimate(stepA) after replacement = %d, want %d", got, want)
	}
	if got, want := est.estimate(stepUnseen), expectedRMS(100*mib, 200*mib); got != want {
		t.Errorf("estimate(stepUnseen) after replacement = %d, want %d", got, want)
	}
	if est.smallest != 100*mib {
		t.Errorf("smallest = %d, want %d", est.smallest, 100*mib)
	}

	if peak, changed := est.measured(stepA, 50*mib, false); changed || peak != 100*mib {
		t.Errorf("measured(stepA, 50MiB, false) = (%d, %v), want (%d, false)", peak, changed, 100*mib)
	}
	if peak, changed := est.measured(stepA, 400*mib, false); !changed || peak != 400*mib {
		t.Errorf("measured(stepA, 400MiB, false) = (%d, %v), want (%d, true)", peak, changed, 400*mib)
	}
	if got, want := est.estimate(stepUnseen), expectedRMS(400*mib, 200*mib); got != want {
		t.Errorf("estimate(stepUnseen) after incomplete raise = %d, want %d", got, want)
	}
}

func TestLocalSlotSizer_MemoryFitWithoutFalseHoldsAndSafeComingSlots(t *testing.T) {
	ctx := t.Context()
	cmdCpp := digestByte(1)
	cmdLink := digestByte(2)
	cmdSed := digestByte(3)

	var recorded []recordedStep
	for i := range 1000 {
		recorded = append(recorded, recordedStep{
			step:  slotStep{output: StepOutput(fmt.Sprintf("obj/c_%d.o", i)), command: cmdCpp},
			usage: stepUsage{peak: bytesPtr(50 * mib)},
		})
	}
	recorded = append(recorded,
		recordedStep{
			step:  slotStep{output: "obj/outlier.o", command: cmdCpp},
			usage: stepUsage{peak: bytesPtr(2048 * mib)},
		},
		recordedStep{
			step:  slotStep{output: "bin/huge_link", command: cmdLink},
			usage: stepUsage{peak: bytesPtr(18432 * mib)},
		},
	)

	reader := newQuotaReader(t, "100000 100000")
	local := newSlotSemaphore("local", 0)
	s := &localSlotSizer{
		reader:    reader,
		most:      5000,
		initial:   32,
		local:     local,
		cgroups:   &stepcgroup.Pool{},
		estimates: newStepRecords(recorded),
		reading: &slotMeasurement{
			held:     1,
			expected: 1,
			cpu:      machineresources.CPUUse{Used: 0.25},
		},
	}
	t.Cleanup(func() { s.threads.keepFor(0) })

	cppTicket := s.newTicket(slotStep{output: "obj/new_small.o", command: cmdCpp})
	sedTicket := s.newTicket(slotStep{output: "gen/hwservice_contexts", command: cmdSed})

	releaseAll := make(chan struct{})
	errCh := make(chan error, 2)
	var wg sync.WaitGroup
	enqueue := func(ticket *slotTicket) <-chan struct{} {
		queued := make(chan struct{})
		admitted := make(chan struct{})
		wg.Go(func() {
			errCh <- local.DoReportingWaiter(ctx, 1, ticket, func(semaphore.Waiter) {
				close(queued)
			}, func(context.Context) error {
				close(admitted)
				<-releaseAll
				return nil
			})
		})
		<-queued
		return admitted
	}

	cppAdmitted := enqueue(cppTicket)
	sedAdmitted := enqueue(sedTicket)
	defer func() {
		close(releaseAll)
		wg.Wait()
		close(errCh)
		for err := range errCh {
			if err != nil {
				t.Errorf("DoReportingWaiter() failed: %v", err)
			}
		}
	}()

	r := s.limitToHeld()
	_, measured := s.addSlotsForMemory(&r, &memoryUse{free: 10240 * mib})
	if !measured {
		t.Fatalf("addSlotsForMemory() measured = false, want true")
	}
	r.keepProgress()
	s.threads.keepFor(r.granted)

	<-cppAdmitted
	<-sedAdmitted
	if s.hold.held != nil {
		t.Errorf("memoryHold started for %s, want nil", s.hold.held.ticket.step.output)
	}
	if got := local.Capacity(); got != 2 {
		t.Errorf("local.Capacity() = %d, want 2", got)
	}
}
