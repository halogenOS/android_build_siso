// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package build

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.chromium.org/build/siso/hashfs"
)

// deltaStep is a step of a delta build that the walk over the graph
// scheduled.
type deltaStep struct {
	scheduledStep
	// inDelta reports whether the step is in the delta.
	inDelta bool
	// stale is why the step is not current in the base build, when its
	// verdict is deltaVerdictNeedsBase.
	stale staleStep
	// moved are the paths that the relocated command, rspfile content
	// and path files of the step move.
	moved []string
	// pathFileIndexes are the indexes of the path files of the step in
	// deltaRun.pathFiles.
	pathFileIndexes []int
}

// add records st for finish.
func (d *deltaRun) add(ctx context.Context, sched *scheduler, graph Graph, st scheduledStep) error {
	d.membership.add(ctx, st)
	d.steps = append(d.steps, deltaStep{scheduledStep: st})
	return nil
}

// finish selects the steps of the delta once the walk is done, and checks
// every other step against the base build. It fails when steps outside
// the delta are not current in the base build. Otherwise it sets the
// variable of the delta input time, relocates the path files and the
// steps of the delta, marks the outputs of the other steps as sources,
// adds the steps of the delta to the plan of sched, and then drops what
// only the other steps needed.
func (d *deltaRun) finish(ctx context.Context, sched *scheduler, graph Graph) error {
	err := d.membership.selectSteps(ctx, graph, func(i int) (deltaVerdict, error) {
		stale, ok := d.base.checkBaseStep(ctx, d.steps[i].edge.StepDef)
		if !ok {
			return deltaVerdictOutside, nil
		}
		d.steps[i].stale = stale
		return deltaVerdictNeedsBase, nil
	}, func(i int, verdict deltaVerdict, reason deltaReason) error {
		return d.record(ctx, i, verdict, reason)
	})
	if err != nil {
		return err
	}
	if len(d.needsBase) > 0 {
		return NeedsBaseBuildError{steps: d.needsBase}
	}
	if d.inputTime != nil {
		err = d.setInputTime(ctx, graph)
		if err != nil {
			return err
		}
	}
	err = d.addPathFiles(ctx, graph)
	if err != nil {
		return err
	}
	err = d.relocatePathFiles()
	if err != nil {
		return err
	}
	err = d.relocateSteps(ctx, graph)
	if err != nil {
		return err
	}
	d.copies, err = d.filesToCopy(ctx, graph)
	if err != nil {
		return err
	}
	for _, st := range d.steps {
		if !st.inDelta {
			for _, out := range st.edge.Outputs {
				sched.plan.targets[out].source = true
			}
		}
	}
	for _, st := range d.steps {
		if st.inDelta {
			sched.addScheduled(ctx, graph, st.scheduledStep)
		}
	}
	return d.dropStepsOutsideDelta(ctx, sched, graph)
}

// outputPath returns where a step in the delta writes its output fname.
func (d *deltaRun) outputPath(fname string) string {
	return d.relocation.PathInDeltaDir(fname)
}

// record records the verdict on the step with index i, and writes the
// reason into the explain file.
func (d *deltaRun) record(ctx context.Context, i int, verdict deltaVerdict, reason deltaReason) error {
	st := &d.steps[i]
	def := st.edge.StepDef
	if reason != nil {
		reason.explain(ctx, d.explain, d.path, d.membership.firstOutput(ctx, i))
	}
	switch verdict {
	case deltaVerdictNeedsBase:
		fmt.Fprintln(d.explain, st.stale.describe())
		d.needsBase = append(d.needsBase, st.stale)
	case deltaVerdictDelta:
		st.inDelta = true
		for _, out := range def.Outputs(ctx) {
			d.deltaOutputs[out] = true
		}
		if !def.IsPhony() {
			return d.relocation.addStepFiles(ctx, def)
		}
	}
	return nil
}

func (r refersToVariable) explain(ctx context.Context, w io.Writer, path *Path, outname string) {
	fmt.Fprintf(w, "%s refers to the delta variable %s\n", outname, r.variable)
}

func (r readsDeltaOutput) explain(ctx context.Context, w io.Writer, path *Path, outname string) {
	fmt.Fprintf(w, "%s reads %s, an output of a step in the delta\n", outname, path.MaybeToWD(ctx, r.input))
}

func (r readsNeedsBaseOutput) explain(ctx context.Context, w io.Writer, path *Path, outname string) {
	fmt.Fprintf(w, "%s reads %s, an output of a step that the base build has to build first\n", outname, path.MaybeToWD(ctx, r.input))
}

// stepsInDelta returns the steps in the delta, in the order of the walk.
func (d *deltaRun) stepsInDelta() []*deltaStep {
	var inDelta []*deltaStep
	for i := range d.steps {
		if d.steps[i].inDelta {
			inDelta = append(inDelta, &d.steps[i])
		}
	}
	return inDelta
}

// relocateSteps gives the steps in the delta their relocated step
// definitions, as many at a time as forEachStat allows. It runs after
// relocatePathFiles.
func (d *deltaRun) relocateSteps(ctx context.Context, graph Graph) error {
	inDelta := d.stepsInDelta()
	errs := make([]error, len(inDelta))
	forEachStat(len(inDelta), func(i int) {
		st := inDelta[i]
		def := st.edge.StepDef
		command, movedByCommand, err := relocateText(d.relocation, d.spellings, nil, def.Binding("command"), d.relocation.movesPath)
		if err != nil {
			errs[i] = fmt.Errorf("could not relocate the command of %s: %w", targetPath(ctx, graph, st.target), err)
			return
		}
		rspfileContent, movedByRspfile, err := relocateText(d.relocation, d.spellings, nil, def.Binding("rspfile_content"), d.relocation.movesPath)
		if err != nil {
			errs[i] = fmt.Errorf("could not relocate the rspfile content of %s: %w", targetPath(ctx, graph, st.target), err)
			return
		}
		pathFiles := make([]string, len(st.pathFileIndexes))
		st.moved = append(movedByCommand, movedByRspfile...)
		for j, index := range st.pathFileIndexes {
			pathFiles[j] = d.pathFiles[index].content
			st.moved = append(st.moved, d.pathFiles[index].moved...)
		}
		st.step.def = def.Relocate(d.relocation, RelocatedText{
			Command:        command,
			RspfileContent: rspfileContent,
			PathFiles:      pathFiles,
		})
	})
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// filesToCopy returns the files of the base build that steps in the
// delta read at their places in the delta dir, in the order of the walk:
// their inputs below a path that their relocated command moves, and the
// paths that it moves. Files that steps in the delta write are already
// there. When one of these files is listed in wholeDirOutputs, the result
// also contains every other file and symlink in its parent directory,
// after the files of the walk, in lexical order for each directory. It
// fails when it cannot list such a directory.
func (d *deltaRun) filesToCopy(ctx context.Context, graph Graph) ([]string, error) {
	var copies []string
	seen := make(map[string]bool)
	add := func(fname string) {
		if seen[fname] || d.writtenByDelta(fname) {
			return
		}
		seen[fname] = true
		copies = append(copies, fname)
	}
	for _, st := range d.steps {
		if !st.inDelta || len(st.moved) == 0 {
			continue
		}
		moved := make(map[string]bool, len(st.moved))
		for _, fname := range st.moved {
			moved[fname] = true
		}
		for _, in := range st.edge.Inputs {
			fname := targetPath(ctx, graph, in)
			for dir := filepath.Dir(fname); d.relocation.belowBaseDir(dir); dir = filepath.Dir(dir) {
				if moved[dir] {
					add(fname)
					break
				}
			}
		}
		for _, fname := range st.moved {
			add(fname)
		}
	}
	for _, dir := range d.wholeDirsIn(copies) {
		files, err := d.filesInDir(dir)
		if err != nil {
			return nil, err
		}
		for _, fname := range files {
			add(fname)
		}
	}
	return copies, nil
}

// wholeDirsIn returns the parent directories of the files in files that
// wholeDirOutputs lists, once each, in the order of files.
func (d *deltaRun) wholeDirsIn(files []string) []string {
	var dirs []string
	for _, fname := range files {
		if dir := filepath.Dir(fname); d.wholeDirOutputs[fname] && !slices.Contains(dirs, dir) {
			dirs = append(dirs, dir)
		}
	}
	return dirs
}

// writtenByDelta reports whether a step in the delta writes fname, as a
// file or as a name: a step in the delta has fname as an output, fname is
// a file of the delta, or it lies in the parent directory of a file of the
// delta that wholeDirOutputs lists.
func (d *deltaRun) writtenByDelta(fname string) bool {
	if d.deltaOutputs[fname] || d.relocation.isFile(fname) {
		return true
	}
	for out := range d.wholeDirOutputs {
		if d.relocation.isFile(out) && hashfs.InDir(fname, filepath.Dir(out)) {
			return true
		}
	}
	return false
}

// filesInDir returns the files, symlinks and empty directories below dir,
// a directory in the base dir, in lexical order, with dir as their prefix.
func (d *deltaRun) filesInDir(dir string) ([]string, error) {
	abs := absFromExecRoot(d.path.ExecRoot, dir)
	type walked struct {
		name  string
		isDir bool
	}
	var entries []walked
	notEmpty := make(map[string]bool)
	err := filepath.WalkDir(abs, func(name string, entry fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case name == abs:
			return nil
		}
		entries = append(entries, walked{name: name, isDir: entry.IsDir()})
		notEmpty[filepath.Dir(name)] = true
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("could not list the files in %s to copy the directory as a whole from the base build: %w. "+
			"Run the base build again, which writes the directory", dir, err)
	}
	var files []string
	for _, entry := range entries {
		if !entry.isDir || !notEmpty[entry.name] {
			files = append(files, dir+filepath.ToSlash(strings.TrimPrefix(entry.name, abs)))
		}
	}
	return files, nil
}

// staleReason is why a step outside the delta is not current in the base
// build.
type staleReason struct{ name string }

var (
	// staleOutputMissing: the base build did not write the file.
	staleOutputMissing = staleReason{"output missing"}
	// staleInputNewer: the file, an input, changed after the step that
	// generated the outputs started.
	staleInputNewer = staleReason{"input newer"}
	// staleInputsUnchecked: the inputs could not be checked.
	staleInputsUnchecked = staleReason{"inputs unchecked"}
	// staleCommandNotRecorded: the base build did not record a command for
	// an output file.
	staleCommandNotRecorded = staleReason{"command not recorded"}
	// staleCommandChanged: the command differs from the one recorded by
	// the last run of the base build, which failed.
	staleCommandChanged = staleReason{"command changed"}
	// staleCommandUnlistedValue: the command differs from the one
	// recorded by the completed base build, so a value that is not a
	// delta variable differs between the builds.
	staleCommandUnlistedValue = staleReason{"command unlisted value"}
	// staleEdgeChanged: the inputs, the outputs or the sandboxing differ
	// from the base build.
	staleEdgeChanged = staleReason{"edge changed"}
)

// staleStep is a step outside the delta that is not current in the base
// build, with the reason.
type staleStep struct {
	// output is the first output of the step, relative to the working
	// directory.
	output string
	reason staleReason
	// file is the output or the input that the reason is about, relative
	// to the working directory.
	file string
	// err is why the inputs could not be checked.
	err error
}

// describe returns a line that tells why the step is not current.
func (s staleStep) describe() string {
	switch s.reason {
	case staleOutputMissing:
		return fmt.Sprintf("%s: the base build did not write %s", s.output, s.file)
	case staleInputNewer:
		return fmt.Sprintf("%s: the input %s changed after the step started in the base build", s.output, s.file)
	case staleInputsUnchecked:
		return fmt.Sprintf("%s: the inputs could not be checked: %v", s.output, s.err)
	case staleCommandNotRecorded:
		return fmt.Sprintf("%s: the base build did not record a command for the output %s", s.output, s.file)
	case staleCommandChanged:
		return fmt.Sprintf("%s: the command differs from the one recorded by the base build", s.output)
	case staleCommandUnlistedValue:
		return fmt.Sprintf("%s: the command differs from the completed base build for a value that is not a delta variable", s.output)
	case staleEdgeChanged:
		return fmt.Sprintf("%s: the inputs, the outputs or the sandboxing differ from the base build", s.output)
	}
	return fmt.Sprintf("%s: %s", s.output, s.reason.name)
}

// checkBaseStep reports why def, a step outside the delta, is not current
// in the base build, and false when it is current: the base build wrote
// every file that def writes, with the command, the inputs, the outputs
// and the sandboxing of def, and no input changed after the step that
// generated those files started, apart from the inputs that
// skipSourcesEditedInPreparedRun leaves out.
// It records the state of the names that def writes for the steps that
// read them.
func (b *Builder) checkBaseStep(ctx context.Context, def StepDef) (staleStep, bool) {
	manifest := newStepManifest(ctx, def)
	names, files := splitNames(def, manifest.outputs)
	if len(names) > 0 {
		// Steps in the delta read the names too, so the names get the
		// time of every input.
		b.recordNames(ctx, names, inputMtime(ctx, b, def))
		return staleStep{}, false
	}
	output := b.path.MaybeToWD(ctx, manifest.outputs[0])
	in := newestStepInput(ctx, b, def, b.skipSourcesEditedInPreparedRun(ctx, output))
	stale := func(reason staleReason, file string) (staleStep, bool) {
		return staleStep{output: output, reason: reason, file: b.path.MaybeToWD(ctx, file)}, true
	}
	out := loadOutputState(ctx, b, files, hashfs.OutputFinishOf(def.Binding("restat")))
	switch {
	case out.missing != "":
		return stale(staleOutputMissing, out.missing)
	case in.err != nil:
		return staleStep{output: output, reason: staleInputsUnchecked, err: in.err}, true
	case out.inputNewer(in):
		return stale(staleInputNewer, in.name)
	}
	for _, fname := range files {
		fi, err := b.hashFS.Stat(ctx, b.path.ExecRoot, fname)
		if err != nil {
			return stale(staleOutputMissing, fname)
		}
		switch {
		case def.Binding("generator") != "":
			// The command of a generator step always counts as the
			// same, as in checkUpToDate.
		case len(fi.CmdHash()) == 0:
			return stale(staleCommandNotRecorded, fname)
		case !bytes.Equal(fi.CmdHash(), manifest.cmdHash):
			return stale(b.commandChangeReason(), fname)
		}
		if len(fi.EdgeHash()) > 0 && !bytes.Equal(fi.EdgeHash(), manifest.edgeHash) {
			return stale(staleEdgeChanged, fname)
		}
	}
	return staleStep{}, false
}

// skipSourcesEditedInPreparedRun returns the skip function for the
// inputs of a step outside the delta, with output as its first output.
// When the completed last run of the base build prepared this delta
// build, it leaves out each source whose modification time lies within
// that run, and writes a line for it into the explain file. That run
// checked every step that the delta build needs, so it either ran the
// step after the edit, or checked the step before the edit. In the second
// case the delta build uses base outputs made from the file before the
// edit, until the base build runs again. An input that a step generates
// keeps its time, so an output that the run rebuilt still makes the steps
// that read it stale. The run took its start and finish from the clock of
// siso, and the file its modification time from the clock that stamped
// it, so the check relies on both clocks agreeing.
func (b *Builder) skipSourcesEditedInPreparedRun(ctx context.Context, output string) skipFunc {
	run, ok := b.hashFS.Base().PreparedRun()
	if !ok {
		return keepEveryInput
	}
	return func(in string, ts targetState) bool {
		if !ts.source || !run.Covers(ts.mtime) {
			return false
		}
		fmt.Fprintf(b.explainWriter, "%s: the input %s, modified at %s, is left out: the base build that prepared this delta build ran from %s to %s\n",
			output, b.path.MaybeToWD(ctx, in), ts.mtime.Format(time.RFC3339Nano), run.Start.Format(time.RFC3339Nano), run.Finish.Format(time.RFC3339Nano))
		return true
	}
}

// commandChangeReason returns why the command of a step differs from the
// command recorded by the base build: after a completed run of the base
// build, a value that is not a delta variable differs.
func (b *Builder) commandChangeReason() staleReason {
	if b.hashFS.Base().Completed() {
		return staleCommandUnlistedValue
	}
	return staleCommandChanged
}

// splitNames splits outputs, the outputs of def, into the names and the
// files that def writes. The outputs of a phony step and of a phony_output
// step are names.
func splitNames(def StepDef, outputs []string) (names, files []string) {
	if def.IsPhony() || isPhonyOutput(def) {
		return outputs, nil
	}
	return nil, outputs
}
