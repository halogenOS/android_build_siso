// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package ninja

import (
	"flag"
	"path/filepath"
	"testing"

	"github.com/google/go-cmp/cmp"

	"go.chromium.org/build/siso/build"
)

func TestParseFlagsFully(t *testing.T) {
	for _, tc := range []struct {
		name      string
		args      []string
		want      []string
		wantDebug debugMode
	}{
		{
			name: "simple",
			args: []string{"-C", "out/siso"},
			want: nil,
		},
		{
			name: "target",
			args: []string{"-C", "out/siso", "-project", "rbe-chrome-untrusted", "chrome"},
			want: []string{"chrome"},
		},
		{
			name: "after-flag",
			args: []string{"-C", "out/siso", "-project", "rbe-chrome-untrusted", "chrome", "-d", "explain"},
			want: []string{"chrome"},
			wantDebug: debugMode{
				Explain: true,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &Command{}
			flagSet := flag.NewFlagSet("ninja", flag.ContinueOnError)
			c.SetFlags(flagSet)
			err := flagSet.Parse(tc.args)
			if err != nil {
				t.Fatalf("flag parse %v; want nil err", err)
			}
			err = parseFlagsFully(flagSet)
			if err != nil {
				t.Fatalf("flag parse fully %v; want nil err", err)
			}
			if diff := cmp.Diff(tc.want, flagSet.Args()); diff != "" {
				t.Errorf("args diff -want +got:\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantDebug, c.debugMode); diff != "" {
				t.Errorf("debugMode diff -want +got:\n%s", diff)
			}
		})
	}
}

func TestResolveWeightsFlag(t *testing.T) {
	wsRoot := t.TempDir()
	absWeights := filepath.Join(wsRoot, "custom", "weights.json.gz")
	buildPath := build.NewPath(wsRoot, "out/Default")

	for _, tc := range []struct {
		name        string
		weightsFile string
		startDir    string
		buildPath   *build.Path
		want        string
	}{
		{
			name:        "empty",
			weightsFile: "",
			startDir:    filepath.Join(wsRoot, "out", "Default"),
			buildPath:   buildPath,
			want:        "",
		},
		{
			name:        "workspace_relative_from_outdir",
			weightsFile: "build/config/siso/weights_linux.json.gz",
			startDir:    filepath.Join(wsRoot, "out", "Default"),
			buildPath:   buildPath,
			want:        filepath.Join(wsRoot, "build", "config", "siso", "weights_linux.json.gz"),
		},
		{
			name:        "parent_relative_from_workspace",
			weightsFile: "../../../siso_weights/weights_linux.json.gz",
			startDir:    filepath.Join(wsRoot, "out", "Default"),
			buildPath:   buildPath,
			want:        filepath.Join(wsRoot, "..", "..", "..", "siso_weights", "weights_linux.json.gz"),
		},
		{
			name:        "absolute_path",
			weightsFile: absWeights,
			startDir:    filepath.Join(wsRoot, "out", "Default"),
			buildPath:   buildPath,
			want:        absWeights,
		},
		{
			name:        "nil_build_path",
			weightsFile: "weights.json.gz",
			startDir:    wsRoot,
			buildPath:   nil,
			want:        "weights.json.gz",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &Command{
				NinjaFlags: NinjaFlags{weightsFile: tc.weightsFile},
				startDir:   tc.startDir,
			}
			if got := c.resolveWeightsFlag(tc.buildPath); got != tc.want {
				t.Errorf("resolveWeightsFlag() = %q, want %q", got, tc.want)
			}
		})
	}
}
