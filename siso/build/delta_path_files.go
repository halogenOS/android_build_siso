// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package build

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// pathFilesBinding is the binding of a step that lists, separated by
// spaces, the path files of the step: input files that contain build
// paths, such as a manifest from which a tool reads what to run. Only
// delta builds read it.
const pathFilesBinding = "path_files"

// relocatedPathFile is a path file of steps in the delta, with its content
// relocated. The steps read it at its place in the delta dir.
type relocatedPathFile struct {
	fname string
	// reader is the target through which the walk scheduled the first
	// step that lists the file, for messages.
	reader string
	// roots are the path roots listed by the steps that list the file.
	roots pathRoots
	// base describes the file of the base build that content was read
	// from.
	base fs.FileInfo
	// content is the content of the file of the base build with the
	// paths that belong to the delta spelled in the delta dir.
	content string
	// moved are the paths that content moves.
	moved []string
}

// addPathFiles moves the path files of the steps in the delta to the delta
// dir. It runs once the outputs, depfiles and rspfiles of the steps in the
// delta are known.
func (d *deltaRun) addPathFiles(ctx context.Context, graph Graph) error {
	indexes := make(map[string]int)
	for i := range d.steps {
		st := &d.steps[i]
		if !st.inDelta {
			continue
		}
		roots := newPathRoots(st.edge.StepDef)
		for word := range strings.FieldsSeq(st.edge.StepDef.Binding(pathFilesBinding)) {
			fname := d.path.MaybeFromWD(ctx, filepath.Clean(word))
			index, ok := indexes[fname]
			if !ok {
				reader := targetPath(ctx, graph, st.target)
				err := d.addPathFile(fname)
				if err != nil {
					return fmt.Errorf("could not move %s from the %s binding of %s: %w", fname, pathFilesBinding, reader, err)
				}
				index = len(d.pathFiles)
				indexes[fname] = index
				d.pathFiles = append(d.pathFiles, relocatedPathFile{fname: fname, reader: reader})
			}
			d.pathFiles[index].roots = d.pathFiles[index].roots.union(roots)
			if !slices.Contains(st.pathFileIndexes, index) {
				st.pathFileIndexes = append(st.pathFileIndexes, index)
			}
		}
	}
	return nil
}

// addPathFile moves fname, a path file, to the delta dir. It fails when a
// step in the delta writes fname, because the delta build relocates the
// content of a path file before any step runs.
func (d *deltaRun) addPathFile(fname string) error {
	if d.relocation.isFile(fname) {
		return errors.New("a step in the delta writes it, but the paths in a path file are relocated before any step runs")
	}
	return d.relocation.addFile(fname)
}

// relocatePathFiles reads each path file of the base build and relocates
// the paths in it that belong to the delta, as many at a time as
// forEachStat allows. The files of the base build remain unchanged.
func (d *deltaRun) relocatePathFiles() error {
	errs := make([]error, len(d.pathFiles))
	forEachStat(len(d.pathFiles), func(i int) {
		file := &d.pathFiles[i]
		err := d.relocatePathFile(file)
		if err != nil {
			errs[i] = fmt.Errorf("could not relocate %s, a path file of %s: %w", file.fname, file.reader, err)
		}
	})
	return errors.Join(errs...)
}

// relocatePathFile sets the base file, the relocated content and the
// moved paths of file.
func (d *deltaRun) relocatePathFile(file *relocatedPathFile) error {
	src := absFromExecRoot(d.path.ExecRoot, file.fname)
	r, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("could not open %s: %w", src, err)
	}
	defer r.Close()
	file.base, err = r.Stat()
	if err != nil {
		return fmt.Errorf("could not stat %s: %w", src, err)
	}
	content, err := io.ReadAll(r)
	if err != nil {
		return fmt.Errorf("could not read %s: %w", src, err)
	}
	file.content, file.moved, err = relocateText(d.relocation, d.spellings, file.roots, string(content), d.relocation.belongsToDelta)
	return err
}

// writePathFiles writes the relocated path files at their places in the
// delta dir, as many at a time as forEachStat allows. Each file has the
// mode and the modification time of its file of the base build, as a
// copy has, so a step that reads it runs again only when its command
// hash, which includes the relocated content, changes.
func (d *deltaRun) writePathFiles(ctx context.Context) error {
	written := make([]string, len(d.pathFiles))
	created := make([][]createdDir, len(d.pathFiles))
	errs := make([]error, len(d.pathFiles))
	forEachStat(len(d.pathFiles), func(i int) {
		file := &d.pathFiles[i]
		written[i] = d.pathFileInDeltaDir(file)
		var err error
		created[i], err = prepareDestination(written[i])
		if err == nil {
			err = writeFile(written[i], strings.NewReader(file.content), file.base)
		}
		if err != nil {
			errs[i] = fmt.Errorf("could not write %s, a path file of %s: %w", written[i], file.reader, err)
		}
	})
	d.createdDirs = append(d.createdDirs, slices.Concat(created...)...)
	// The state of the build may have an entry for a file that an
	// earlier delta build wrote at the same place.
	d.hashFS.Forget(ctx, d.path.ExecRoot, written)
	return errors.Join(errs...)
}

// deletePathFiles deletes the relocated path files from the delta dir.
func (d *deltaRun) deletePathFiles() error {
	var errs []error
	for i := range d.pathFiles {
		fname := d.pathFileInDeltaDir(&d.pathFiles[i])
		err := os.Remove(fname)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, fmt.Errorf("could not delete the path file %s: %w", fname, err))
		}
	}
	return errors.Join(errs...)
}

// pathFileInDeltaDir returns the full path of the place of file in the
// delta dir.
func (d *deltaRun) pathFileInDeltaDir(file *relocatedPathFile) string {
	return absFromExecRoot(d.path.ExecRoot, d.relocation.inDeltaDir(file.fname))
}
