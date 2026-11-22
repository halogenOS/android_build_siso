// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package execute

import (
	"testing"
	"time"

	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/reapi/digest"
	"go.chromium.org/build/siso/reapi/merkletree"
)

// TestComputeOutputEntries_StartedTime checks that every output entry
// records the start of the step, also a restat output that the command
// left unchanged, so the next build compares the inputs with that start.
func TestComputeOutputEntries_StartedTime(t *testing.T) {
	start := time.Date(2025, time.November, 22, 23, 41, 0, 0, time.UTC)
	finish := start.Add(13 * time.Minute)
	previousRun := start.Add(-time.Hour)
	data := digest.FromBytes("out/gen.out", []byte("generated"))
	for _, tc := range []struct {
		name        string
		cmd         *Cmd
		entry       hashfs.UpdateEntry
		wantChanged bool
	}{
		{
			name:        "output written",
			cmd:         &Cmd{},
			entry:       hashfs.UpdateEntry{Name: "out/gen.out"},
			wantChanged: true,
		},
		{
			name: "restat output left untouched",
			cmd: &Cmd{
				Restat:           true,
				preOutputEntries: []hashfs.UpdateEntry{{Name: "out/gen.out", ModTime: previousRun}},
			},
			entry:       hashfs.UpdateEntry{Name: "out/gen.out", ModTime: previousRun, IsLocal: true},
			wantChanged: false,
		},
		{
			name: "restat content written again",
			cmd: &Cmd{
				RestatContent: true,
				preOutputEntries: []hashfs.UpdateEntry{{
					Name:    "out/gen.out",
					Entry:   &merkletree.Entry{Name: "out/gen.out", Data: data},
					ModTime: previousRun,
				}},
			},
			entry:       hashfs.UpdateEntry{Name: "out/gen.out", Entry: &merkletree.Entry{Name: "out/gen.out", Data: data}},
			wantChanged: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ents := tc.cmd.computeOutputEntries([]hashfs.UpdateEntry{tc.entry}, finish, hashfs.StepStartAt(start), nil)
			if len(ents) != 1 {
				t.Fatalf("computeOutputEntries returned %d entries; want 1", len(ents))
			}
			ent := ents[0]
			if ent.IsChanged != tc.wantChanged {
				t.Errorf("IsChanged=%t; want %t", ent.IsChanged, tc.wantChanged)
			}
			if got, ok := ent.StartedTime.Time(); !ok || !got.Equal(start) {
				t.Errorf("StartedTime=%s, %t; want %s, true", got, ok, start)
			}
		})
	}
}

// TestRecordOutputs_NoStartTime checks that recording the outputs of a cmd
// without a start fails, as the next build could not tell whether an
// input changed while the step ran.
func TestRecordOutputs_NoStartTime(t *testing.T) {
	cmd := &Cmd{ID: "stepid"}
	now := time.Date(2025, time.November, 22, 23, 54, 32, 0, time.UTC)
	if err := cmd.RecordOutputs(t.Context(), nil, now); err == nil {
		t.Errorf("RecordOutputs=nil; want error")
	}
	if err := cmd.RecordOutputsFromLocal(t.Context(), now); err == nil {
		t.Errorf("RecordOutputsFromLocal=nil; want error")
	}
}
