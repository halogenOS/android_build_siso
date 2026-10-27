// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package ninjabuild

import (
	"context"
	"crypto/sha256"
	"iter"

	"go.chromium.org/build/siso/build"
	"go.chromium.org/build/siso/execute"
	"go.chromium.org/build/siso/toolsupport/ninjautil"
)

// relocatedStepDef is a step of the delta of a delta build. Its outputs,
// depfile, rspfile and path files lie in the delta dir, and its command,
// rspfile content and path files refer to them there.
type relocatedStepDef struct {
	*StepDef
	relocation *build.Relocation
	text       build.RelocatedText
	cmdHash    []byte

	depsIter iter.Seq[string]
	depsErr  error
}

var _ build.StepDef = (*relocatedStepDef)(nil)

// Relocate returns the step with its outputs, depfile, rspfile and path
// files moved to the delta dir of r, and with the command, rspfile content
// and path files in text.
func (s *StepDef) Relocate(r *build.Relocation, text build.RelocatedText) build.StepDef {
	return &relocatedStepDef{
		StepDef:    s,
		relocation: r,
		text:       text,
		cmdHash:    relocatedCmdHash(text),
	}
}

// relocatedCmdHash returns the command hash of a step with text. It
// includes the path files, which the delta build writes with the
// modification times of the files of the base build, so the step runs
// again when the relocation of one of them changes.
func relocatedCmdHash(text build.RelocatedText) []byte {
	cmdHash := ninjautil.CmdHash([]byte(text.Command), []byte(text.RspfileContent))
	if len(text.PathFiles) == 0 {
		return cmdHash
	}
	h := sha256.New()
	h.Write(cmdHash)
	for _, content := range text.PathFiles {
		contentHash := sha256.Sum256([]byte(content))
		h.Write(contentHash[:])
	}
	return h.Sum(nil)
}

// relocatePaths returns paths with the files of the delta in the delta
// dir.
func (s *relocatedStepDef) relocatePaths(paths []string) []string {
	relocated := make([]string, len(paths))
	for i, path := range paths {
		relocated[i] = s.relocation.PathInDeltaDir(path)
	}
	return relocated
}

// Args returns command line arguments of the step.
func (s *relocatedStepDef) Args(ctx context.Context) []string {
	return s.args(ctx, s.text.Command)
}

// CmdHash returns command hash of the step.
func (s *relocatedStepDef) CmdHash() []byte {
	return s.cmdHash
}

// Binding returns a binding of the step.
func (s *relocatedStepDef) Binding(name string) string {
	switch name {
	case "command":
		return s.text.Command
	case "rspfile_content":
		return s.text.RspfileContent
	}
	return s.StepDef.Binding(name)
}

// Depfile returns exec-root relative depfile path or empty if not set.
func (s *relocatedStepDef) Depfile(ctx context.Context) string {
	return s.relocation.PathInDeltaDir(s.StepDef.Depfile(ctx))
}

// Rspfile returns exec-root relative rspfile path or empty if not set.
func (s *relocatedStepDef) Rspfile(ctx context.Context) string {
	return s.relocation.PathInDeltaDir(s.StepDef.Rspfile(ctx))
}

// Inputs returns inputs of the step.
func (s *relocatedStepDef) Inputs(ctx context.Context) []string {
	return s.relocatePaths(s.StepDef.Inputs(ctx))
}

// TriggerInputs returns inputs of the step that would trigger the step's action.
func (s *relocatedStepDef) TriggerInputs(ctx context.Context) []string {
	return s.relocatePaths(s.StepDef.TriggerInputs(ctx))
}

// DepInputs returns inputs stored in depfile / depslog. The step records
// them in the deps log of the delta build, under its output in the delta
// dir.
func (s *relocatedStepDef) DepInputs(ctx context.Context) (iter.Seq[string], error) {
	if s.depsIter == nil && s.depsErr == nil {
		var output string
		if outputs := s.Outputs(ctx); len(outputs) > 0 {
			output = s.globals.path.MaybeToWD(ctx, outputs[0])
		}
		s.depsIter, s.depsErr = depInputs(ctx, s.StepDef, stepDeps{
			source:  s.globals.relocatedDeps,
			output:  output,
			depfile: s.Depfile(ctx),
		})
	}
	return s.depsIter, s.depsErr
}

// DepsBaseInputs returns inputs of the step, which will be combined with scandeps results.
func (s *relocatedStepDef) DepsBaseInputs(ctx context.Context, toolInputs []string) []string {
	return s.relocatePaths(s.StepDef.DepsBaseInputs(ctx, toolInputs))
}

// ExpandedInputs returns expanded inputs of the step.
func (s *relocatedStepDef) ExpandedInputs(ctx context.Context) []string {
	return s.relocatePaths(s.StepDef.ExpandedInputs(ctx))
}

// Handle runs a handler for the cmd.
func (s *relocatedStepDef) Handle(ctx context.Context, cmd *execute.Cmd) error {
	return s.handle(ctx, cmd, s.ExpandedInputs)
}

// Outputs returns outputs of the step.
func (s *relocatedStepDef) Outputs(ctx context.Context) []string {
	return s.relocatePaths(s.StepDef.Outputs(ctx))
}

// LocalOutputs returns outputs of the step that should be written to local disk.
func (s *relocatedStepDef) LocalOutputs(ctx context.Context) []string {
	return s.relocatePaths(s.StepDef.LocalOutputs(ctx))
}
