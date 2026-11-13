// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package build

import (
	"errors"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// recordedStepsGraph is a graph whose steps are the targets of byPath, so
// that the usage recorded for each target applies to that step.
type recordedStepsGraph struct {
	lookupTargetGraph
}

func (g recordedStepsGraph) StepCommandDigest(output StepOutput) (CommandDigest, bool) {
	_, ok := g.byPath[string(output)]
	return CommandDigest{}, ok
}

// A run time weighs its milliseconds, clamped to [1, maxStepWeight].
func TestRunTimeWeight(t *testing.T) {
	for _, tc := range []struct {
		runTime time.Duration
		want    int
	}{
		{runTime: 0, want: 1},
		{runTime: 999 * time.Microsecond, want: 1},
		{runTime: time.Millisecond, want: 1},
		{runTime: 7 * time.Minute, want: 420000},
		{runTime: maxStepWeight * time.Millisecond, want: maxStepWeight},
		{runTime: (maxStepWeight + 1) * time.Millisecond, want: maxStepWeight},
		{runTime: math.MaxInt64, want: maxStepWeight},
	} {
		if got := runTimeWeight(tc.runTime); got != tc.want {
			t.Errorf("runTimeWeight(%v) = %d, want %d", tc.runTime, got, tc.want)
		}
	}
}

func TestSelectStepWeights_RecordedRunTimes(t *testing.T) {
	ctx := t.Context()
	const (
		tLint Target = iota + 1
		tDex
		tFast
		tNew
	)
	g := recordedStepsGraph{lookupTargetGraph{byPath: map[string]Target{
		"gen/api_lint.timestamp": tLint,
		"gen/classes.dex":        tDex,
		"obj/fast.o":             tFast,
		"obj/new.o":              tNew,
	}}}
	usageFile := filepath.Join(t.TempDir(), "step_usage")
	ran := func(runTime time.Duration) stepUsage { return stepUsage{runTime: &runTime} }

	// The earlier build is killed: it records the run times, but does
	// not close the file.
	earlier := NewStepUsageFile(usageFile)
	t.Cleanup(func() {
		if err := earlier.Close(); err != nil {
			t.Errorf("earlier.Close() failed: %v", err)
		}
	})
	earlier.record(ctx, "gen/api_lint.timestamp", ran(7*time.Minute))
	earlier.record(ctx, "gen/classes.dex", ran(3*time.Minute))
	earlier.record(ctx, "obj/fast.o", ran(300*time.Microsecond))

	weightsFile := filepath.Join(t.TempDir(), "weights.json")
	if err := os.WriteFile(weightsFile, []byte(`{"outputs":{"gen/api_lint.timestamp":5}}`), 0644); err != nil {
		t.Fatalf("os.WriteFile(%q) failed: %v", weightsFile, err)
	}

	for _, tc := range []struct {
		name        string
		weightsFile string
		want        map[Target]int
	}{
		{
			name: "recorded_run_times",
			want: map[Target]int{
				tLint: int((7 * time.Minute).Milliseconds()),
				tDex:  int((3 * time.Minute).Milliseconds()),
				tFast: 1,
				tNew:  1,
			},
		},
		{
			// The records do not fill in the steps that the weights
			// file does not list.
			name:        "weights_file_wins",
			weightsFile: weightsFile,
			want: map[Target]int{
				tLint: 5,
				tDex:  1,
				tFast: 1,
				tNew:  1,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := &Builder{weightsFile: tc.weightsFile}
			sw, err := b.selectStepWeights(NewStepUsageFile(usageFile).recordedIn(ctx, g))
			if err != nil {
				t.Fatalf("selectStepWeights() failed: %v", err)
			}
			fn, _ := newStepWeightFn(g, sw, nil)
			if fn == nil {
				t.Fatalf("newStepWeightFn() = nil, want non-nil")
			}
			for target, want := range tc.want {
				step := NewStepForTest(1, fakeStepDef{actionName: "action"})
				step.outputs = []Target{target}
				if got := fn(step); got != want {
					t.Errorf("stepWeightFn(outputs=%v) = %d, want %d", step.outputs, got, want)
				}
			}
		})
	}
}

func TestSelectStepWeights_NothingRecorded(t *testing.T) {
	b := &Builder{}
	if sw, err := b.selectStepWeights(nil); sw != nil || err != nil {
		t.Errorf("selectStepWeights(nil) = %v, %v, want nil, nil", sw, err)
	}
}

func TestSelectStepWeights_WeightsFileMissing(t *testing.T) {
	weightsFile := filepath.Join(t.TempDir(), "weights.json")
	b := &Builder{weightsFile: weightsFile}
	sw, err := b.selectStepWeights(nil)
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("selectStepWeights() = %v, %v, want an error that %q does not exist", sw, err, weightsFile)
	}
}
