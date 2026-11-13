// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package e2etests

import (
	"bufio"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"google.golang.org/protobuf/encoding/protodelim"

	"go.chromium.org/build/siso/build"
	"go.chromium.org/build/siso/build/ninjabuild"
	pb "go.chromium.org/build/siso/build/proto"
	"go.chromium.org/build/siso/hashfs"
)

// The run time of a step that runs locally is recorded also when siso does
// not size the local slots. The next build weighs the step by it.
func TestBuild_Local_RecordsRunTimeWithoutSlotSizing(t *testing.T) {
	if !runInSubProcess(t) {
		return
	}
	ctx := t.Context()
	dir := tempDir(t)
	writeFile := func(fname, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(fname), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(fname, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(filepath.Join(dir, "build/config/siso/main.star"), `
load("@builtin//encoding.star", "json")
load("@builtin//struct.star", "module")

def init(ctx):
    return module(
        "config",
        step_config = json.encode({"rules": []}),
        filegroups = {},
        handlers = {},
    )
`)
	writeFile(filepath.Join(dir, "out/siso/build.ninja"), `
rule touch
  command = touch ${out}

build gen/foo.stamp: touch

build build.ninja: phony
`)
	usageFile := filepath.Join(dir, "out/siso/.siso_step_peaks")

	func() {
		opt, graph, cleanup := setupBuild(ctx, t, dir, hashfs.Option{StateFile: ".siso_fs_state"})
		defer cleanup()
		// The local slots are sized only with LocalSizing.
		if opt.Limits.LocalSizing != nil {
			t.Fatalf("opt.Limits.LocalSizing = %v, want nil", opt.Limits.LocalSizing)
		}
		opt.StepUsage = build.NewStepUsageFile(usageFile)
		stats, err := ninjabuild.Run(ctx, graph, opt, []string{"gen/foo.stamp"}, ninjabuild.RunNinjaOpts{})
		if err != nil {
			t.Fatalf("ninja err: %v", err)
		}
		if stats.Local != 1 {
			t.Errorf("local=%d; want 1: %#v", stats.Local, stats)
		}
		if err := opt.StepUsage.Close(); err != nil {
			t.Fatalf("StepUsage.Close() failed: %v", err)
		}
	}()

	records := readStepUsageRecords(t, usageFile)
	record, ok := records["gen/foo.stamp"]
	if !ok {
		t.Fatalf("records = %v, want a record of gen/foo.stamp", records)
	}
	if record.GetRunTime().AsDuration() <= 0 {
		t.Errorf("run time of gen/foo.stamp = %v, want positive", record.GetRunTime())
	}
}

// readStepUsageRecords returns the last record of each step in file.
func readStepUsageRecords(t *testing.T, file string) map[string]*pb.StepUsage {
	t.Helper()
	f, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	r := bufio.NewReader(f)
	if _, err := r.ReadString('\n'); err != nil {
		t.Fatalf("could not read the signature of %s: %v", file, err)
	}
	records := make(map[string]*pb.StepUsage)
	for {
		record := &pb.StepUsage{}
		err := protodelim.UnmarshalFrom(r, record)
		if errors.Is(err, io.EOF) {
			return records
		}
		if err != nil {
			t.Fatalf("could not decode a record of %s: %v", file, err)
		}
		records[record.GetOutput()] = record
	}
}
