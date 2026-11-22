// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package build

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"go.chromium.org/build/siso/hashfs"
	pb "go.chromium.org/build/siso/hashfs/proto"
	"go.chromium.org/build/siso/reapi/digest"
)

const (
	recordedStepInput  = "src/in.txt"
	recordedStepOutput = "out/gen.out"
)

var recordedStepOutputContent = []byte("generated")

// recordedStepStart and recordedStepFinish are when the last run of the
// step that recordedStepDef defines started and finished.
// recordedStepOutputWritten is when an earlier run wrote the output, which
// the last run of a restat step left untouched.
var (
	recordedStepStart         = time.Date(2025, time.November, 22, 23, 41, 0, 0, time.UTC)
	recordedStepFinish        = time.Date(2025, time.November, 22, 23, 54, 32, 0, time.UTC)
	recordedStepOutputWritten = recordedStepStart.Add(-time.Hour)
)

// recordedStepDef is a step that reads recordedStepInput and writes
// recordedStepOutput.
type recordedStepDef struct {
	fakeStepDef
	restat bool
}

func (recordedStepDef) TriggerInputs(context.Context) []string {
	return []string{recordedStepInput}
}

func (d recordedStepDef) Binding(name string) string {
	if name == "restat" && d.restat {
		return "1"
	}
	return d.fakeStepDef.Binding(name)
}

func newRecordedStepDef(restat bool) recordedStepDef {
	return recordedStepDef{fakeStepDef: fakeStepDef{outputs: []string{recordedStepOutput}}, restat: restat}
}

// recordedStepRun is how the state records the last run of the step that
// recordedStepDef defines, and when the input read by that step was
// modified.
type recordedStepRun struct {
	// recordsStart tells whether the state records recordedStepStart,
	// which a state written by an older siso does not.
	recordsStart bool
	// restat tells whether the step is a restat step, so the output keeps
	// recordedStepOutputWritten as its modification time.
	restat        bool
	inputModified time.Time
}

// writeFileWithMtime writes content into name below dir and gives it
// mtime as its modification time.
func writeFileWithMtime(t *testing.T, dir, name string, content []byte, mtime time.Time) {
	t.Helper()
	fullname := filepath.Join(dir, name)
	err := os.MkdirAll(filepath.Dir(fullname), 0755)
	if err != nil {
		t.Fatal(err)
	}
	err = os.WriteFile(fullname, content, 0644)
	if err != nil {
		t.Fatal(err)
	}
	err = os.Chtimes(fullname, mtime, mtime)
	if err != nil {
		t.Fatal(err)
	}
}

// writeRecordedStepState writes the input and the output that
// recordedStepDef declares below dir, and the state recording run into
// stateFile, with targets as the build targets that it records.
func writeRecordedStepState(t *testing.T, dir, stateFile string, run recordedStepRun, targets *pb.BuildTargets) {
	t.Helper()
	outputModified := recordedStepFinish
	if run.restat {
		outputModified = recordedStepOutputWritten
	}
	writeFileWithMtime(t, dir, recordedStepInput, []byte("source"), run.inputModified)
	writeFileWithMtime(t, dir, recordedStepOutput, recordedStepOutputContent, outputModified)
	d := digest.FromBytes(recordedStepOutput, recordedStepOutputContent).Digest()
	ent := &pb.Entry{
		Id:          &pb.FileID{ModTime: outputModified.UnixNano()},
		Name:        filepath.Join(dir, recordedStepOutput),
		Digest:      &pb.Digest{Hash: d.Hash, SizeBytes: d.SizeBytes},
		CmdHash:     newRecordedStepDef(run.restat).CmdHash(),
		UpdatedTime: recordedStepFinish.UnixNano(),
	}
	if run.recordsStart {
		ent.StartedTime = proto.Int64(recordedStepStart.UnixNano())
	}
	state := &pb.State{
		Entries:      []*pb.Entry{ent},
		BuildTargets: targets,
	}
	err := hashfs.Save(t.Context(), state, hashfs.Option{StateFile: stateFile})
	if err != nil {
		t.Fatal(err)
	}
}

// newRecordedStepBuilder returns a builder on dir that reads the file
// state that opt names.
func newRecordedStepBuilder(t *testing.T, dir string, opt hashfs.Option) *Builder {
	t.Helper()
	hashFS, err := hashfs.New(t.Context(), opt)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// The testing package cancels t.Context before cleanups run.
		err := hashFS.Close(context.Background())
		if err != nil {
			t.Error(err)
		}
	})
	err = hashFS.WaitReady(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return &Builder{
		path:          NewPath(dir, "out"),
		hashFS:        hashFS,
		explainWriter: io.Discard,
	}
}

// realTempDir returns a temp dir without symlinks in its path, as hashfs
// needs it.
func realTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestCheckUpToDate_StepStart checks that a step is up to date only when
// the input it reads is older than the start of its last run. Comparing
// with the finish of the run instead made an input modified while the
// step ran look older than the output, so the check skipped the step.
func TestCheckUpToDate_StepStart(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		run  recordedStepRun
		want bool
	}{
		{
			name: "input modified while the step ran",
			run:  recordedStepRun{recordsStart: true, inputModified: recordedStepStart.Add(time.Minute)},
			want: false,
		},
		{
			name: "input modified before the step started",
			run:  recordedStepRun{recordsStart: true, inputModified: recordedStepStart.Add(-time.Minute)},
			want: true,
		},
		{
			// Without the start, the state records only the finish
			// of the run.
			name: "state of an older siso without the start",
			run:  recordedStepRun{inputModified: recordedStepStart.Add(time.Minute)},
			want: true,
		},
		{
			// The restat step finished after the input changed, but
			// left the output with an older modification time.
			name: "restat state of an older siso without the start",
			run:  recordedStepRun{restat: true, inputModified: recordedStepStart.Add(time.Minute)},
			want: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := realTempDir(t)
			stateFile := filepath.Join(dir, "out/.siso_fs_state")
			writeRecordedStepState(t, dir, stateFile, tc.run, nil)
			b := newRecordedStepBuilder(t, dir, hashfs.Option{StateFile: stateFile})
			def := newRecordedStepDef(tc.run.restat)

			got := b.checkUpToDate(t.Context(), def, newStepManifest(t.Context(), def))
			if got != tc.want {
				t.Errorf("checkUpToDate=%t; want %t", got, tc.want)
			}
		})
	}
}

// TestCheckUpToDate_RestatRerunMovesStart checks that a restat step whose
// command leaves the output untouched records the start of its latest
// run. If the output kept the start of the run that wrote it, an input
// modified before the latest run would make every later build run the
// step again.
func TestCheckUpToDate_RestatRerunMovesStart(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := realTempDir(t)
	firstStart := recordedStepOutputWritten.Add(-time.Minute)
	secondStart := recordedStepStart
	writeFileWithMtime(t, dir, recordedStepInput, []byte("source"), firstStart.Add(time.Minute))
	writeFileWithMtime(t, dir, recordedStepOutput, recordedStepOutputContent, recordedStepOutputWritten)
	b := newRecordedStepBuilder(t, dir, hashfs.Option{StateFile: filepath.Join(dir, "out/.siso_fs_state")})
	def := newRecordedStepDef(true)

	for _, run := range []struct{ start, finish time.Time }{
		{start: firstStart, finish: recordedStepOutputWritten},
		{start: secondStart, finish: recordedStepFinish},
	} {
		cmd := newCmd(ctx, b, def, newStepManifest(ctx, def), run.start)
		cmd.RecordPreOutputs(ctx)
		err := cmd.RecordOutputsFromLocal(ctx, run.finish)
		if err != nil {
			t.Fatalf("RecordOutputsFromLocal(start=%s)=%v; want nil", run.start, err)
		}
	}

	if !b.checkUpToDate(ctx, def, newStepManifest(ctx, def)) {
		t.Errorf("checkUpToDate=false; want true")
	}
}

// TestCheckBaseStep_StepStart checks that a delta build finds a step
// outside the delta stale when the input it reads was modified after the
// step started in the base build, unless the base run that prepared the
// delta build covers the modification.
func TestCheckBaseStep_StepStart(t *testing.T) {
	t.Parallel()
	run := recordedStepRun{recordsStart: true, inputModified: recordedStepStart.Add(time.Minute)}
	delta := hashfs.DeltaBuild{Targets: []string{"all"}, Variables: []string{"product"}}
	for _, tc := range []struct {
		name      string
		targets   *pb.BuildTargets
		wantStale bool
	}{
		{
			name: "base run that prepared the delta build",
			targets: &pb.BuildTargets{Run: &pb.RunSpan{
				StartTime:      recordedStepStart.Add(-time.Minute).UnixNano(),
				FinishTime:     recordedStepFinish.Add(time.Minute).UnixNano(),
				DeltaTargets:   delta.Targets,
				DeltaVariables: delta.Variables,
			}},
			wantStale: false,
		},
		{
			name:      "base run that did not prepare the delta build",
			targets:   &pb.BuildTargets{},
			wantStale: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := realTempDir(t)
			baseStateFile := filepath.Join(dir, "out/.siso_fs_state")
			writeRecordedStepState(t, dir, baseStateFile, run, tc.targets)
			b := newRecordedStepBuilder(t, dir, hashfs.Option{
				StateFile:     filepath.Join(dir, "delta/.siso_fs_state"),
				BaseStateFile: baseStateFile,
				OutputDir:     filepath.Join(dir, "delta"),
				Delta:         delta,
			})

			stale, gotStale := b.checkBaseStep(t.Context(), newRecordedStepDef(false))
			if gotStale != tc.wantStale {
				t.Errorf("checkBaseStep=%v, %t; want stale %t", stale, gotStale, tc.wantStale)
			}
			if gotStale && stale.reason != staleInputNewer {
				t.Errorf("checkBaseStep reason=%v; want %v", stale.reason, staleInputNewer)
			}
		})
	}
}
