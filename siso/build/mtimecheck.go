// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"iter"
	"slices"
	"time"

	log "github.com/golang/glog"

	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/o11y/clog"
	"go.chromium.org/build/siso/o11y/trace"
)

type targetState struct {
	dirtyErr error
	mtime    time.Time
	changed  bool
	// source is set for a file whose state records no command, so no
	// step generated it. The state of a name or of an output is no
	// source.
	source bool
}

// needToRun checks whether step needs to run or not.
func (b *Builder) needToRun(ctx context.Context, stepDef StepDef, stepManifest *stepManifest) bool {
	if stepDef.IsPhony() {
		b.recordNames(ctx, stepManifest.outputs, inputMtime(ctx, b, stepDef))
		// nothing to run for phony target.
		return false
	}
	return !b.checkUpToDate(ctx, stepDef, stepManifest)
}

// recordNames records the state of names, outputs of a step that are not
// files, for the steps that read them: the time of the newest input of the
// step, and dirty when an input is dirty, from in, the state of its
// inputs.
func (b *Builder) recordNames(ctx context.Context, names []string, in inputState) {
	var dirtyErr error
	if errors.Is(in.err, errDirty) {
		// if phony's inputs are dirty, mark this phony's output as dirty.
		dirtyErr = in.err
	}
	for _, outpath := range names {
		b.targets.Store(outpath, targetState{
			dirtyErr: dirtyErr,
			mtime:    in.mtime,
		})
		if dirtyErr != nil || log.V(1) {
			clog.Infof(ctx, "phony output %s dirty=%v mtime=%v", outpath, dirtyErr, in.mtime)
		}
	}
}

// checkUpToDate returns true if outputs are already up-to-date and
// no need to run command.
func (b *Builder) checkUpToDate(ctx context.Context, stepDef StepDef, stepManifest *stepManifest) bool {
	ctx, span := trace.NewSpan(ctx, "mtime-check")
	defer span.Close(nil)

	out := loadOutputState(ctx, b, stepManifest.outputs, hashfs.OutputFinishOf(stepDef.Binding("restat")))
	in := inputMtime(ctx, b, stepDef)

	// TODO(b/288419130): make sure it covers all cases as ninja does.

	outname := b.path.MaybeToWD(ctx, out.name)
	switch {
	case b.inputsOutdated(ctx, span, outname, out, in):
		return false
	case b.commandChanged(ctx, span, outname, stepDef, out, stepManifest):
		return false
	case b.edgeChanged(ctx, outname, stepDef, out, stepManifest):
		return false
	case b.clobber:
		clog.Infof(ctx, "need: clobber")
		span.SetAttr("run-reason", "clobber")
		// explain once at the beginning of the build.
		return false
	case b.flushLocalOutputs(ctx, span, outname, stepDef, stepManifest) != nil:
		return false
	}

	if log.V(1) {
		clog.Infof(ctx, "skip: in:%s modified %s before the step generating %s started", in.name, out.inputCutoff.Sub(in.mtime), out.name)
	}
	span.SetAttr("skip", true)
	return true
}

// inputsOutdated reports and explains whether the outputs of a step are
// out of date against its inputs: its recorded deps are missing or stale,
// an input is missing or changed in this build, an output is missing, or
// an input changed after the step that generated the outputs started.
func (b *Builder) inputsOutdated(ctx context.Context, span *trace.Span, outname string, out outputState, in inputState) bool {
	if in.err != nil {
		clog.Infof(ctx, "need %v", in.err)
		reason := "missing-inputs"
		switch {
		case errors.Is(in.err, ErrMissingDeps):
			reason = "missing-deps"
		case errors.Is(in.err, ErrStaleDeps):
			reason = "stale-deps"
		case errors.Is(in.err, errDirty):
			reason = "dirty"
		}
		span.SetAttr("run-reason", reason)
		fmt.Fprintf(b.explainWriter, "deps for %s %s: %v\n", outname, reason, in.err)
		return true
	}
	if b.outputMissing(ctx, span, out) {
		return true
	}
	if out.inputNewer(in) {
		clog.Infof(ctx, "need: in:%s modified %s after the step generating %s started: in:%s start:%s", in.name, in.mtime.Sub(out.inputCutoff), out.name, in.mtime, out.inputCutoff)
		span.SetAttr("run-reason", "dirty")
		fmt.Fprintf(b.explainWriter, "input %s modified %s after the step generating %s started at %s\n", b.path.MaybeToWD(ctx, in.name), in.mtime.Sub(out.inputCutoff), outname, out.inputCutoff.Format(time.RFC3339))
		return true
	}
	return false
}

// outputMissing reports and explains whether an output of a step is
// missing.
func (b *Builder) outputMissing(ctx context.Context, span *trace.Span, out outputState) bool {
	if out.missing == "" {
		return false
	}
	clog.Infof(ctx, "need: output doesn't exist")
	span.SetAttr("run-reason", "no-output")
	fmt.Fprintf(b.explainWriter, "output %s doesn't exist\n", b.path.MaybeToWD(ctx, out.missing))
	return true
}

// commandChanged reports whether, and why, the command of a step differs
// from the command that produced its outputs, or that command is not
// recorded, and writes why into the explain file. The command of a
// generator step always counts as the same.
func (b *Builder) commandChanged(ctx context.Context, span *trace.Span, outname string, stepDef StepDef, out outputState, stepManifest *stepManifest) bool {
	if stepDef.Binding("generator") != "" || bytes.Equal(out.cmdHash, stepManifest.cmdHash) {
		return false
	}
	clog.Infof(ctx, "need: cmdhash differ %q -> %q", base64.StdEncoding.EncodeToString(out.cmdHash), base64.StdEncoding.EncodeToString(stepManifest.cmdHash))
	span.SetAttr("run-reason", "cmdhash-update")
	if len(out.cmdHash) == 0 {
		fmt.Fprintf(b.explainWriter, "command line not found in log for %s\n", outname)
	} else {
		fmt.Fprintf(b.explainWriter, "command line changed for %s\n", outname)
	}
	return true
}

// edgeChanged reports and explains whether the inputs, outputs or
// sandboxing of a step changed since it produced its outputs.
func (b *Builder) edgeChanged(ctx context.Context, outname string, stepDef StepDef, out outputState, stepManifest *stepManifest) bool {
	if len(out.edgeHash) == 0 {
		// old version of siso didn't record edgehash...
		// TODO: remove this condition?
		clog.Warningf(ctx, "missing edgehash in output")
		return false
	}
	if bytes.Equal(out.edgeHash, stepManifest.edgeHash) {
		return false
	}
	reasonLog := fmt.Sprintf("edgehash differ %q -> %q", base64.StdEncoding.EncodeToString(out.edgeHash), base64.StdEncoding.EncodeToString(stepManifest.edgeHash))
	reasonExplain := "edge changed"
	if sandbox := stepDef.Sandbox(); len(sandbox) > 0 {
		// we might just toggle sandboxing on?
		edgehashNoSandbox := calculateEdgeHash(stepManifest.inputs, stepManifest.outputs, nil)
		if bytes.Equal(out.edgeHash, edgehashNoSandbox) {
			reasonLog = "toggle sandbox on: " + reasonLog
			reasonExplain = "toggle sandbox on"
		}
	} else {
		// we might just toggle sandboxing off?
		edgehashWithSandbox := calculateEdgeHash(stepManifest.inputs, stepManifest.outputs, []string{"sandbox"})
		if bytes.Equal(out.edgeHash, edgehashWithSandbox) {
			reasonLog = "toggle sandbox off: " + reasonLog
			reasonExplain = "toggle sandbox off"
		}
	}
	clog.Infof(ctx, "need: %s", reasonLog)
	fmt.Fprintf(b.explainWriter, "%s for %s\n", reasonExplain, outname)
	return true
}

// flushLocalOutputs flushes the outputs of a step that need to be on the
// local disk, and explains the error when it fails.
func (b *Builder) flushLocalOutputs(ctx context.Context, span *trace.Span, outname string, stepDef StepDef, stepManifest *stepManifest) error {
	if b.outputLocal == nil {
		return nil
	}
	numOuts := len(stepManifest.outputs)
	depFile := stepDef.Depfile(ctx)
	if depFile != "" {
		numOuts++
	}
	localOutputs := make([]string, 0, numOuts)
	seen := make(map[string]bool)
	for _, outPath := range stepManifest.outputs {
		if seen[outPath] {
			continue
		}
		seen[outPath] = true
		if !b.outputLocal(ctx, outPath) {
			continue
		}
		localOutputs = append(localOutputs, outPath)
	}
	if depFile != "" {
		switch stepDef.Binding("deps") {
		case "gcc", "msvc":
		default:
			if b.outputLocal(ctx, depFile) {
				localOutputs = append(localOutputs, depFile)
			}
		}
	}
	if len(localOutputs) == 0 {
		return nil
	}
	err := b.hashFS.Flush(ctx, b.path.ExecRoot, localOutputs)
	if err != nil {
		clog.Infof(ctx, "need: no local outputs %q: %v", localOutputs, err)
		span.SetAttr("run-reason", "missing-local-outputs")
		fmt.Fprintf(b.explainWriter, "output %s flush error %s: %v", outname, localOutputs, err)
		return fmt.Errorf("could not flush the outputs %q: %w", localOutputs, err)
	}
	if log.V(1) {
		clog.Infof(ctx, "flush all outputs %s", localOutputs)
	}
	return nil
}

// outputState is what the last build recorded for the outputs of a step.
type outputState struct {
	// name is the output with the earliest inputCutoff, or the first
	// missing one when no output exists.
	name        string
	inputCutoff time.Time
	// missing is the first missing output, or empty when every output
	// exists.
	missing string
	// cmdHash and edgeHash are the command hash and the edge hash
	// that produced the outputs.
	cmdHash, edgeHash []byte
}

// inputNewer reports whether in, the state of the inputs, has an input
// newer than the input cutoff of the outputs.
func (out outputState) inputNewer(in inputState) bool {
	return in.mtime.After(out.inputCutoff)
}

// loadOutputState returns the state of outputs, with finish as the
// recorded time that tells when their step finished.
func loadOutputState(ctx context.Context, b *Builder, outputs []string, finish hashfs.OutputFinish) outputState {
	var missing string
	var cutoff time.Time
	var outcmdhash []byte
	var edgehash []byte
	out0 := ""
	for i, outPath := range outputs {
		fi, err := b.hashFS.Stat(ctx, b.path.ExecRoot, outPath)
		if err != nil {
			if missing == "" {
				missing = outPath
			}
			continue
		}
		if log.V(1) {
			clog.Infof(ctx, "out-cmdhash %d:%s %s", i, outPath, base64.StdEncoding.EncodeToString(fi.CmdHash()))
		}
		if i == 0 {
			outcmdhash = fi.CmdHash()
			edgehash = fi.EdgeHash()
		}
		if !bytes.Equal(outcmdhash, fi.CmdHash()) {
			if log.V(1) {
				clog.Infof(ctx, "out-cmdhash differ %s %s->%s", outPath, base64.StdEncoding.EncodeToString(outcmdhash), base64.StdEncoding.EncodeToString(fi.CmdHash()))
			}
			outcmdhash = nil
		}
		t := fi.InputCutoff(finish)
		if out0 == "" || cutoff.After(t) {
			cutoff = t
			out0 = outPath
		}
	}
	if out0 == "" {
		out0 = missing
	}
	return outputState{
		name:        out0,
		inputCutoff: cutoff,
		missing:     missing,
		cmdHash:     outcmdhash,
		edgeHash:    edgehash,
	}
}

var errDirty = errors.New("dirty")

// inputState is the state of the inputs of a step.
type inputState struct {
	// name is the most recently modified input, and mtime its time.
	name  string
	mtime time.Time
	// err tells why the inputs could not be checked. It is errDirty
	// when an input has been updated in the build session.
	err error
}

// newer reports whether s has a newer input than other, or an input as
// new whose name sorts first, so the newest input does not depend on the
// order in which the inputs are visited.
func (s inputState) newer(other inputState) bool {
	return s.mtime.After(other.mtime) || s.mtime.Equal(other.mtime) && s.name < other.name
}

// inputMtime returns the state of the inputs of stepDef.
func inputMtime(ctx context.Context, b *Builder, stepDef StepDef) inputState {
	return newestStepInput(ctx, b, stepDef, keepEveryInput)
}

// skipFunc reports whether to leave out in, an input of a step, from ts,
// its state.
type skipFunc func(in string, ts targetState) bool

// keepEveryInput leaves out no input.
func keepEveryInput(string, targetState) bool { return false }

// newestStepInput returns the state of the inputs of stepDef, with the
// newest of them that skip does not leave out.
func newestStepInput(ctx context.Context, b *Builder, stepDef StepDef, skip skipFunc) inputState {
	ins := stepDef.TriggerInputs(ctx)
	depsIter, err := stepDef.DepInputs(ctx)
	if err != nil {
		return inputState{err: fmt.Errorf("failed to load deps: %w", err)}
	}
	inputs := slices.Collect(appendSeq(ins, depsIter))
	if err := b.hashFS.CheckStored(ctx, b.path.ExecRoot, b.filterUnrecordedInputs(inputs)); err != nil {
		return inputState{err: fmt.Errorf("failed to check the stored inputs: %w", err)}
	}
	return newestInput(ctx, slices.Values(inputs), skip, b.loadUnchangedInput)
}

// filterUnrecordedInputs returns the inputs among ins without a state
// recorded in b.targets. loadTargetState returns a recorded state without
// looking at the file, so checking such an input against the stored state
// is of no use.
func (b *Builder) filterUnrecordedInputs(ins []string) iter.Seq[string] {
	return func(yield func(string) bool) {
		for _, in := range ins {
			if _, recorded := b.targets.Load(in); !recorded && !yield(in) {
				return
			}
		}
	}
}

// newestInput returns the state of ins, the inputs of a step, with the
// newest of them that skip does not leave out, from the states that load
// returns. It stops at the first input that load fails on, with its error.
func newestInput(ctx context.Context, ins iter.Seq[string], skip skipFunc, load func(ctx context.Context, in string) (targetState, error)) inputState {
	var state inputState
	for in := range ins {
		ts, err := load(ctx, in)
		if err != nil {
			state.err = err
			return state
		}
		if skip(in, ts) {
			continue
		}
		if input := (inputState{name: in, mtime: ts.mtime}); input.newer(state) {
			state = input
		}
	}
	return state
}

// loadUnchangedInput returns the state of the input in, like
// loadTargetState. It fails with errDirty when in has been updated in the
// build session.
func (b *Builder) loadUnchangedInput(ctx context.Context, in string) (targetState, error) {
	ts, err := b.loadTargetState(ctx, in)
	if err == nil && ts.changed {
		return targetState{}, fmt.Errorf("input %s: %w", in, errDirty)
	}
	return ts, err
}

// loadTargetState returns the state of the input in: the state recorded
// for a seen or phony target, or else the newest modification time of the
// file and of the symlinks that lead to it, which it records. It fails
// when in has no usable state.
func (b *Builder) loadTargetState(ctx context.Context, in string) (targetState, error) {
	v, ok := b.targets.Load(in)
	if ok {
		// seen/phony target
		ts, ok := v.(targetState)
		if !ok {
			return targetState{}, fmt.Errorf("unexpected value in b.targets for %s: %T", in, v)
		}
		if ts.dirtyErr != nil {
			return targetState{}, fmt.Errorf("input %s: %w", in, ts.dirtyErr)
		}
		return ts, nil
	}
	var mtime time.Time
	var changed, generated bool
	fsys := b.hashFS.FileSystem(ctx, b.path.ExecRoot)
	fi, err := fsys.Stat(in)
	if log.V(1) {
		clog.Infof(ctx, "input %q -> %v", in, err)
	}
	for _, fi := range fsys.Visited(fi) {
		if mtime.Before(fi.ModTime()) {
			mtime = fi.ModTime()
		}
		if !changed {
			changed = fi.IsChanged()
		}
		if len(fi.CmdHash()) > 0 {
			// generated file.
			// we don't resolve symlink.
			// android platform uses dangling
			// symlink for output, so ignore
			// Stat error.
			generated = true
			err = nil
			break
		}
	}
	if err != nil {
		b.targets.Store(in, targetState{
			dirtyErr: err,
		})
		return targetState{}, fmt.Errorf("input %s: %w", in, err)
	}
	ts := targetState{
		mtime:   mtime,
		changed: changed,
		source:  !generated,
	}
	b.targets.Store(in, ts)
	return ts, nil
}

func appendSeq(ins []string, deps iter.Seq[string]) iter.Seq[string] {
	// ins should be unique inputs.
	// deps (deps log) should also be unique inputs,
	// but input in deps may be duplicated with input in ins.
	seen := make(map[string]bool, len(ins))
	return func(yield func(string) bool) {
		for _, in := range ins {
			seen[in] = true
			if !yield(in) {
				return
			}
		}
		deps(func(in string) bool {
			if seen[in] {
				return true
			}
			return yield(in)
		})
	}
}
