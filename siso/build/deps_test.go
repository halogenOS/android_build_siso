// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/go-cmp/cmp"

	"go.chromium.org/build/siso/execute"
	"go.chromium.org/build/siso/execute/remoteexec"
	"go.chromium.org/build/siso/execute/reproxyexec"
	"go.chromium.org/build/siso/hashfs"
)

func TestDepsExpandInputs(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()

	hfs, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hfs.Close(ctx)

	setupFile := func(fname string) {
		t.Helper()
		fullpath := filepath.Join(dir, fname)
		err := os.MkdirAll(filepath.Dir(fullpath), 0755)
		if err != nil {
			t.Fatal(err)
		}
		err = os.WriteFile(fullpath, nil, 0644)
		if err != nil {
			t.Fatal(err)
		}
	}
	setupFile("components/file1")
	setupFile("components/file2")

	b := &Builder{
		hashFS: hfs,
		path:   NewPath(dir, "out/siso"),
	}
	step := &Step{
		def: &fakeStepDef{
			expandedInputs: func(context.Context) []string {
				return []string{
					"components/file1",
					"components/file2",
				}
			},
		},
		cmd: &execute.Cmd{
			Inputs: []string{
				"components:label",
				"non-existing-file",
			},
		},
	}
	depsExpandInputs(ctx, b, step)

	// expanded and no label and no existing file
	want := []string{
		"components/file1",
		"components/file2",
	}
	if diff := cmp.Diff(step.cmd.Inputs, want); diff != "" {
		t.Errorf("depsExpandInputs: diff -want +got:\n%s", diff)
	}
}

// wrapperStepDef is a step def whose rule sets use_remote_exec_wrapper.
type wrapperStepDef struct {
	fakeStepDef
}

func (f wrapperStepDef) Binding(b string) string {
	if b == "use_remote_exec_wrapper" {
		return "rewrapper"
	}
	return f.fakeStepDef.Binding(b)
}

// Test mayRunRemote is true only for step that siso may run remotely,
// so checkDeps keeps refusing absolute path dep for such step.
func TestMayRunRemote(t *testing.T) {
	ctx := t.Context()
	platform := map[string]string{"OSFamily": "Linux"}
	for _, tc := range []struct {
		name string
		b    *Builder
		def  StepDef
		cmd  *execute.Cmd
		want bool
	}{
		{
			name: "remote exec wrapper",
			b:    &Builder{},
			def:  wrapperStepDef{},
			cmd:  &execute.Cmd{},
			want: true,
		},
		{
			name: "reproxy",
			b:    &Builder{reproxyExec: reproxyexec.New(ctx, "localhost:1234")},
			def:  fakeStepDef{},
			cmd:  &execute.Cmd{REProxyConfig: &execute.REProxyConfig{}},
			want: true,
		},
		{
			name: "remote exec",
			b:    &Builder{remoteExec: remoteexec.New(ctx, nil)},
			def:  fakeStepDef{},
			cmd:  &execute.Cmd{Platform: platform},
			want: true,
		},
		{
			name: "platform without remote exec",
			b:    &Builder{},
			def:  fakeStepDef{},
			cmd:  &execute.Cmd{Platform: platform},
			want: false,
		},
		{
			name: "platform with reproxy disabled",
			b:    &Builder{reproxyExec: reproxyexec.New(ctx, "")},
			def:  fakeStepDef{},
			cmd: &execute.Cmd{
				Platform:      platform,
				REProxyConfig: &execute.REProxyConfig{},
			},
			want: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			step := &Step{def: tc.def, cmd: tc.cmd}
			got := tc.b.mayRunRemote(step)
			if got != tc.want {
				t.Errorf("mayRunRemote=%t; want %t", got, tc.want)
			}
		})
	}
}

// Test checkDeps refuses absolute path dep of step that may run
// remotely, when the platform does not set InputRootAbsolutePath.
func TestCheckDeps_AbsDepRemote(t *testing.T) {
	ctx := t.Context()
	hfs, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatal(err)
	}
	defer hfs.Close(ctx)

	b := &Builder{
		hashFS:     hfs,
		path:       NewPath(t.TempDir(), "out/siso"),
		remoteExec: remoteexec.New(ctx, nil),
	}
	step := &Step{
		def: fakeStepDef{},
		cmd: &execute.Cmd{
			Outputs:  []string{"out/siso/obj/foo.o"},
			Platform: map[string]string{"OSFamily": "Linux"},
		},
	}
	dep := filepath.Join(t.TempDir(), "gen/gen.h")
	err = checkDeps(ctx, b, step, []string{dep})
	if !errors.Is(err, errNotRelocatable) {
		t.Errorf("checkDeps(ctx, b, step, {%q})=%v; want %v", dep, err, errNotRelocatable)
	}
}
