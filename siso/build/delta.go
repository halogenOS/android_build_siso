// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package build

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/o11y/clog"
)

// DeltaVariables are the names of the Ninja variables that a delta build
// sets to other values than the base build that it continues from.
type DeltaVariables struct {
	names []string
}

// ParseDeltaVariables returns the delta variables in value, a
// comma-separated list of names. It fails when the list contains an empty
// name.
func ParseDeltaVariables(value string) (DeltaVariables, error) {
	names := strings.Split(value, ",")
	if slices.Contains(names, "") {
		return DeltaVariables{}, fmt.Errorf("the delta variables %q contain an empty name", value)
	}
	return DeltaVariables{names: names}, nil
}

// CheckDefined fails with UndefinedDeltaVariableError for the first delta
// variable for which defined reports false.
func (v DeltaVariables) CheckDefined(defined func(name string) bool) error {
	for _, name := range v.names {
		if !defined(name) {
			return UndefinedDeltaVariableError{Name: name}
		}
	}
	return nil
}

// UndefinedDeltaVariableError is the error of a build whose Ninja file
// does not define a delta variable at its top level.
type UndefinedDeltaVariableError struct {
	Name string
}

func (e UndefinedDeltaVariableError) Error() string {
	return fmt.Sprintf("the Ninja file does not define the delta variable %s at its top level. "+
		"Define it there, or leave it out of -delta_variables", e.Name)
}

// DeltaWholeDirOutputs are the outputs of steps that also write files
// into the parent directory of the output without declaring them, such as
// a step that extracts an archive next to its output. A delta build that
// copies such an output from the base build copies every file and symlink
// in that directory.
type DeltaWholeDirOutputs struct {
	// paths are relative to the working directory, or absolute.
	paths []string
}

// Add adds value, one output. It fails when value is empty.
func (o *DeltaWholeDirOutputs) Add(value string) error {
	if value == "" {
		return errors.New("the output whose directory a delta build copies as a whole is empty")
	}
	o.paths = append(o.paths, value)
	return nil
}

// Empty reports whether o has no output.
func (o DeltaWholeDirOutputs) Empty() bool {
	return len(o.paths) == 0
}

// DeltaMode is the part that a build takes in delta builds: a delta build
// (DeltaOptions), or a build that prepares one (DeltaPreparationOptions).
type DeltaMode interface {
	// CheckWriteDir checks that the build may write into dir, relative
	// to the exec root or absolute outside of it.
	CheckWriteDir(dir string) error
	// ContinuesBaseBuild reports whether the build continues from the
	// state of a base build.
	ContinuesBaseBuild() bool
	// newSelector returns the selector of the steps that b builds.
	newSelector(ctx context.Context, b *Builder) stepSelector
}

// DeltaConfig is the configuration of a delta build, as its flags give it.
type DeltaConfig struct {
	// BaseDir is the build directory of the base build. Dir receives
	// the outputs of the steps in the delta at their paths relative to
	// BaseDir. Both are relative to the exec root, or absolute outside
	// of it.
	BaseDir, Dir string
	Variables    DeltaVariables
	// WholeDirOutputs are the outputs whose parent directories the delta
	// build copies as a whole.
	WholeDirOutputs DeltaWholeDirOutputs
	// InputTime is the delta variable that the delta build sets to the
	// newest modification time of the files read by its delta, or nil.
	InputTime *DeltaInputTime
}

// DeltaOptions configures a delta build: a build that continues from the
// state of a base build and runs only the steps of its delta, as
// deltaMembership decides. The steps in the delta write their outputs into
// the delta dir in place of the base dir. Every other step that the
// targets need has to be current in the base build, and the delta build
// fails before any step runs when one is not.
type DeltaOptions struct {
	// baseDir is the build directory of the base build. dir receives
	// the outputs of the steps in the delta at their paths relative to
	// baseDir. Both are relative to the exec root, or absolute outside
	// of it.
	baseDir, dir string
	variables    DeltaVariables
	// wholeDirOutputs are the outputs whose parent directories the delta
	// build copies as a whole, relative to the exec root or absolute
	// outside of it.
	wholeDirOutputs map[string]bool
	// inputTime is the delta variable that the delta build sets to the
	// newest modification time of the files read by its delta, or nil.
	inputTime *DeltaInputTime
}

var _ DeltaMode = (*DeltaOptions)(nil)

// DeltaBuild returns the delta build of targets that o configures, as the
// state of the base build records the delta build that it prepared.
func (o *DeltaOptions) DeltaBuild(targets []string) hashfs.DeltaBuild {
	return hashfs.DeltaBuild{Targets: targets, Variables: o.variables.names}
}

// NewDeltaOptions returns the options of the delta build that config
// describes. It fails when the delta build could not write its outputs
// separately from the files of the base build, when the parent directory
// of one of the whole dir outputs does not lie below the base dir, or lies
// in the delta dir or contains it, or when the variable of the input time
// is not one of the delta variables.
func NewDeltaOptions(path *Path, config DeltaConfig) (*DeltaOptions, error) {
	baseDir, dir := config.BaseDir, config.Dir
	switch {
	case config.InputTime != nil && !slices.Contains(config.Variables.names, config.InputTime.variable):
		return nil, fmt.Errorf("the delta input time sets %s, which is not one of the delta variables. "+
			"Add it to -delta_variables", config.InputTime.variable)
	case hashfs.InDir(path.ExecRoot, absFromExecRoot(path.ExecRoot, baseDir)):
		return nil, fmt.Errorf("delta base dir %s must not contain the exec root %s", baseDir, path.ExecRoot)
	case hashfs.InDir(path.Dir, baseDir):
		return nil, fmt.Errorf("delta base dir %s must not contain the working directory %s", baseDir, path.Dir)
	case hashfs.InDir(baseDir, dir):
		return nil, fmt.Errorf("delta dir %s must not be or contain the delta base dir %s", dir, baseDir)
	}
	outputs := make(map[string]bool, len(config.WholeDirOutputs.paths))
	for _, given := range config.WholeDirOutputs.paths {
		fname, err := path.FromWD(filepath.Clean(given))
		if err != nil {
			return nil, fmt.Errorf("could not resolve the output %s: %w", given, err)
		}
		err = checkMovablePath(filepath.Dir(fname), baseDir, dir)
		if err != nil {
			return nil, fmt.Errorf("could not copy the parent directory of %s as a whole: %w", given, err)
		}
		outputs[fname] = true
	}
	return &DeltaOptions{
		baseDir:         baseDir,
		dir:             dir,
		variables:       config.Variables,
		wholeDirOutputs: outputs,
		inputTime:       config.InputTime,
	}, nil
}

// ContinuesBaseBuild reports true.
func (o *DeltaOptions) ContinuesBaseBuild() bool { return true }

func (o *DeltaOptions) newSelector(ctx context.Context, b *Builder) stepSelector {
	return newDeltaRun(ctx, b.path, b.hashFS, o, b.explainWriter, b)
}

// CheckWriteDir checks that the delta build may write into dir, relative
// to the exec root or absolute outside of it: dir lies in the delta dir or
// outside the base dir.
func (o *DeltaOptions) CheckWriteDir(dir string) error {
	if hashfs.InDir(dir, o.baseDir) && !hashfs.InDir(dir, o.dir) {
		return fmt.Errorf("must lie in the delta dir %s or outside the delta base dir %s", o.dir, o.baseDir)
	}
	return nil
}

// NeedsBaseBuildError is an error of a delta build when its targets need
// steps outside the delta that are not current in the base build.
type NeedsBaseBuildError struct {
	// steps are the first steps of each chain of such steps. The steps
	// that read their outputs follow them.
	steps []staleStep
}

func (e NeedsBaseBuildError) Error() string {
	var sb strings.Builder
	sb.WriteString("the targets of the delta build need steps outside the delta that are not current in the base build.")
	missing := slices.DeleteFunc(slices.Clone(e.steps), func(st staleStep) bool { return st.reason == staleCommandUnlistedValue })
	if len(missing) > 0 {
		sb.WriteString("\nThe base build has to build these steps first, which also builds the steps that read their outputs:")
		for _, st := range missing {
			fmt.Fprintf(&sb, "\n  %s", st.describe())
		}
	}
	unlisted := slices.DeleteFunc(slices.Clone(e.steps), func(st staleStep) bool { return st.reason != staleCommandUnlistedValue })
	if len(unlisted) > 0 {
		sb.WriteString("\nThe commands of these steps differ from the completed base build for a value that is not a delta variable. " +
			"Each step has to refer to that value through a delta variable:")
		for _, st := range unlisted {
			fmt.Fprintf(&sb, "\n  %s", st.output)
		}
	}
	return sb.String()
}

// BaseFilesChangedError is an error of a delta build when files in the
// base dir changed on the disk while the delta build ran: files that the
// state of the base build records, or files that the delta build copies
// from there.
type BaseFilesChangedError struct {
	// Files are the full paths of the changed files.
	Files []string
}

func (e BaseFilesChangedError) Error() string {
	return fmt.Sprintf("the delta build changed files of the base build:\n  %s", strings.Join(e.Files, "\n  "))
}

// deltaRun is the delta build of a Builder. It selects the steps of the
// delta by a deltaMembership once the scheduler walked the graph,
// relocates them and their path files, copies the files that they read
// below the paths that it moves, and checks that the files of the base
// build are unchanged after the steps ran.
type deltaRun struct {
	path            *Path
	hashFS          *hashfs.HashFS
	relocation      *Relocation
	spellings       dirSpellings
	membership      *deltaMembership
	wholeDirOutputs map[string]bool
	inputTime       *DeltaInputTime
	// explain receives the reasons of the selection.
	explain io.Writer

	// base is the state of the base build that the delta run continues
	// from.
	base baseBuildState

	// steps are the steps of membership, by the same indexes.
	steps []deltaStep
	// deltaOutputs are the outputs of the steps in the delta.
	deltaOutputs map[string]bool
	// needsBase are the steps that the base build has to build first,
	// in the order of the walk.
	needsBase []staleStep
	// pathFiles are the path files of the steps in the delta, in the
	// order of the walk.
	pathFiles []relocatedPathFile

	// copies are the files and directories of the base build that
	// steps in the delta read at their places in the delta dir, and
	// copiedFiles are the files and symlinks that their copies wrote, as
	// they were right after. createdDirs are the directories created in
	// the delta dir by those copies and by the writes of path files.
	copies      []string
	copiedFiles []fileStamp
	createdDirs []createdDir
	// baseFileNames are the files below the base dir that the state of
	// the base build records, and the files in copies that it does not
	// record, such as files that a step writes without declaring them.
	// baseFiles are their states as they were before the first step ran,
	// stamped once by the first step that runs. A delta build whose steps
	// are all up to date runs no command, so it stamps nothing.
	baseFileNames []string
	stampBase     sync.Once
	baseFiles     []fileStamp
}

var _ stepSelector = (*deltaRun)(nil)

// baseBuildState is the state of the base build that a delta run reads.
type baseBuildState interface {
	// checkBaseStep reports why def, a step outside the delta, is not
	// current in the base build, and false when it is current.
	checkBaseStep(ctx context.Context, def StepDef) (staleStep, bool)
	// loadTargetState returns the state of the file or name in, from the
	// file state of the build.
	loadTargetState(ctx context.Context, in string) (targetState, error)
}

var _ baseBuildState = (*Builder)(nil)

func newDeltaRun(ctx context.Context, path *Path, hashFS *hashfs.HashFS, opts *DeltaOptions, explain io.Writer, base baseBuildState) *deltaRun {
	return &deltaRun{
		path:            path,
		hashFS:          hashFS,
		relocation:      newRelocation(path.ExecRoot, hashFS.Base(), opts),
		spellings:       newDirSpellings(ctx, path, opts),
		membership:      newDeltaMembership(path, opts.variables),
		deltaOutputs:    make(map[string]bool),
		wholeDirOutputs: opts.wholeDirOutputs,
		inputTime:       opts.inputTime,
		explain:         explain,
		base:            base,
	}
}

// beforeSteps prepares the run of the steps of the delta once they are
// scheduled: it deletes the outputs that steps of earlier delta builds
// wrote and that no step of this build writes, records the files of the
// base build for prepareStep, copies the files that the steps read below
// the paths that their commands move, and writes their relocated path
// files last, so the deletion of an old output does not delete one.
func (d *deltaRun) beforeSteps(ctx context.Context) error {
	err := d.deleteOldOutputs(ctx)
	if err != nil {
		return err
	}
	baseDir := absFromExecRoot(d.path.ExecRoot, d.relocation.baseDir)
	deltaDir := absFromExecRoot(d.path.ExecRoot, d.relocation.deltaDir)
	base := d.hashFS.Base()
	files := slices.DeleteFunc(slices.Clone(base.FilesIn(baseDir)), func(fname string) bool {
		return hashfs.InDir(fname, deltaDir)
	})
	for _, fname := range d.copies {
		abs := absFromExecRoot(d.path.ExecRoot, fname)
		if !base.Records(abs) {
			files = append(files, abs)
		}
	}
	d.baseFileNames = files
	err = d.copyFiles(ctx)
	if err != nil {
		return err
	}
	return d.writePathFiles(ctx)
}

// deleteOldOutputs deletes the files in the delta dir that the state of
// earlier delta builds records as step outputs and that are no outputs of
// steps in the delta of this build.
func (d *deltaRun) deleteOldOutputs(ctx context.Context) error {
	deltaDir := absFromExecRoot(d.path.ExecRoot, d.relocation.deltaDir)
	current := make(map[string]bool, len(d.relocation.files))
	for fname := range d.relocation.files {
		current[absFromExecRoot(d.path.ExecRoot, d.relocation.PathInDeltaDir(fname))] = true
	}
	generated, err := d.hashFS.PreviouslyGeneratedFiles(ctx, deltaDir)
	if err != nil {
		return fmt.Errorf("could not list the old outputs in %s: %w", deltaDir, err)
	}
	for _, fname := range generated {
		if current[fname] {
			continue
		}
		clog.Infof(ctx, "delete old output %s", fname)
		err := os.RemoveAll(fname)
		if err != nil {
			return fmt.Errorf("could not delete the old output %s: %w", fname, err)
		}
		err = d.hashFS.Remove(ctx, d.path.ExecRoot, fname)
		if err != nil {
			return fmt.Errorf("could not record the deletion of the old output %s: %w", fname, err)
		}
	}
	return nil
}

// afterSteps deletes the relocated path files and the copies of files of
// the base build in the delta dir that no step changed, and fails with
// the files of the base build that changed since the first step ran.
func (d *deltaRun) afterSteps() error {
	errs := []error{d.deletePathFiles(), d.deleteCopies()}
	if changed := changedFiles(d.baseFiles); len(changed) > 0 {
		errs = append(errs, BaseFilesChangedError{Files: changed})
	}
	return errors.Join(errs...)
}

// prepareStep stamps the files of the base build before the first step
// runs, and deletes the outputs, the depfile and the rspfile of a step in
// the delta before it runs.
func (d *deltaRun) prepareStep(ctx context.Context, step *Step) error {
	d.stampBase.Do(func() {
		started := time.Now()
		d.baseFiles = stampFiles(d.baseFileNames)
		clog.Infof(ctx, "stamped %d files of the base build in %s", len(d.baseFiles), time.Since(started))
	})
	files := slices.Clone(step.cmd.Outputs)
	for _, fname := range []string{step.cmd.Depfile, step.cmd.RSPFile} {
		if fname != "" {
			files = append(files, fname)
		}
	}
	for _, fname := range files {
		err := os.RemoveAll(absFromExecRoot(d.path.ExecRoot, fname))
		if err != nil {
			return fmt.Errorf("could not delete %s: %w", fname, err)
		}
		err = d.hashFS.Remove(ctx, d.path.ExecRoot, fname)
		if err != nil {
			return fmt.Errorf("could not record the deletion of %s: %w", fname, err)
		}
	}
	return nil
}
