// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package build

import (
	"context"
	"fmt"
	"iter"
	"path/filepath"
	"slices"
	"strings"

	"go.chromium.org/build/siso/hashfs"
)

// RelocatedText is the command, the rspfile content and the content of
// the path files of a step in the delta of a delta build, with the paths
// that the relocation moves spelled in the delta dir.
type RelocatedText struct {
	Command        string
	RspfileContent string
	// PathFiles are the contents of the path files in the order of the
	// path_files binding.
	PathFiles []string
}

// Relocation moves the files of the delta of a delta build from the base
// dir to the delta dir: the outputs, depfiles and rspfiles of the steps in
// the delta, and the files listed in their path_files bindings. In the
// commands and rspfile contents of the steps, it also moves every other
// path below the base dir unless the state of the base build records it
// or files below it.
type Relocation struct {
	// baseDir and deltaDir are relative to the exec root, or absolute
	// outside of it, as are files and dirs.
	baseDir, deltaDir string
	execRoot          string
	base              *hashfs.BaseState

	// files are the files of the delta.
	files map[string]bool
	// dirs are the directories below the base dir that contain files.
	dirs map[string]bool
}

func newRelocation(execRoot string, base *hashfs.BaseState, opts *DeltaOptions) *Relocation {
	return &Relocation{
		baseDir:  opts.baseDir,
		deltaDir: opts.dir,
		execRoot: execRoot,
		base:     base,
		files:    make(map[string]bool),
		dirs:     make(map[string]bool),
	}
}

// addStepFiles moves the outputs, the depfile and the rspfile of def, a
// step in the delta.
func (r *Relocation) addStepFiles(ctx context.Context, def StepDef) error {
	files := def.Outputs(ctx)
	for _, fname := range []string{def.Depfile(ctx), def.Rspfile(ctx)} {
		if fname != "" {
			files = append(files, fname)
		}
	}
	for _, fname := range files {
		err := r.addFile(fname)
		if err != nil {
			return fmt.Errorf("could not move a file of the step: %w", err)
		}
	}
	return nil
}

// addFile moves fname to the delta dir as a file of the delta.
func (r *Relocation) addFile(fname string) error {
	name := relocationName(fname)
	err := checkMovablePath(name, r.baseDir, r.deltaDir)
	if err != nil {
		return err
	}
	r.files[name] = true
	for dir := filepath.Dir(name); dir != r.baseDir && !r.dirs[dir]; dir = filepath.Dir(dir) {
		r.dirs[dir] = true
	}
	return nil
}

// relocationName returns the name of fname in files and dirs: its clean
// path, as relocateText spells the paths that it finds. Ninja writes an
// absolute output path with a double slash.
func relocationName(fname string) string {
	return filepath.ToSlash(filepath.Clean(fname))
}

// isFile reports whether fname is a file of the delta.
func (r *Relocation) isFile(fname string) bool {
	return r.files[relocationName(fname)]
}

// belowBaseDir reports whether fname lies below the base dir.
func (r *Relocation) belowBaseDir(fname string) bool {
	return belowDir(fname, r.baseDir)
}

// checkMovablePath fails when fname, a path that a delta build gives a
// place in deltaDir, does not lie below baseDir, or when it lies in
// deltaDir or contains it. Each path is relative to the exec root, or
// absolute outside of it.
func checkMovablePath(fname, baseDir, deltaDir string) error {
	if !belowDir(fname, baseDir) || hashfs.InDir(fname, deltaDir) || hashfs.InDir(deltaDir, fname) {
		return fmt.Errorf("%s must lie below the delta base dir %s, and neither in nor above the delta dir %s", fname, baseDir, deltaDir)
	}
	return nil
}

// belowDir reports whether fname lies below dir.
func belowDir(fname, dir string) bool {
	return fname != dir && hashfs.InDir(fname, dir)
}

// PathInDeltaDir returns the path of fname in the delta dir if fname is a
// file of the delta, and fname otherwise.
func (r *Relocation) PathInDeltaDir(fname string) string {
	if !r.isFile(fname) {
		return fname
	}
	return r.inDeltaDir(fname)
}

// inDeltaDir returns the place of fname, a path below the base dir, in
// the delta dir.
func (r *Relocation) inDeltaDir(fname string) string {
	return r.deltaDir + strings.TrimPrefix(fname, r.baseDir)
}

// belongsToDelta reports whether fname is a file of the delta or a
// directory that contains one.
func (r *Relocation) belongsToDelta(fname string) bool {
	name := relocationName(fname)
	return r.files[name] || r.dirs[name]
}

// movesPath reports whether the relocation moves fname, a path below the
// base dir in a command of a step in the delta: fname belongs to the
// delta, or it is a path outside the delta dir that the state of the base
// build records neither as a file nor as a directory of its files. The
// state records the outputs of the base build and the files that its
// steps read, but no directory and no file that a step writes without
// declaring it, so such a file moves with the step that writes it. A
// directory of files of the base build that no step in the delta writes
// into does not move, so a step that searches it finds the files of the
// base build.
func (r *Relocation) movesPath(fname string) bool {
	switch {
	case r.belongsToDelta(fname):
		return true
	case hashfs.InDir(fname, r.deltaDir):
		return false
	}
	abs := absFromExecRoot(r.execRoot, fname)
	return !r.base.Records(abs) && !r.base.RecordsFilesIn(abs)
}

// relocateText returns s, a command, rspfile content or path file, with
// the paths below the base dir for which moves reports true spelled in
// the delta dir, and the paths that it moved. A path starts a word of s
// or follows one of roots at the start of a word. Only a path file has
// roots. It fails when s contains a path that belongs to the delta at
// another place of a word, where the path can't be told apart from the
// word.
func relocateText(r *Relocation, spellings dirSpellings, roots pathRoots, s string, moves func(string) bool) (string, []string, error) {
	type locatedPath struct {
		namedPath
		fname string
	}
	var paths []locatedPath
	for named := range spellings.pathsIn(s) {
		fname := relocationName(filepath.Join(r.baseDir, named.rel))
		if !r.belowBaseDir(fname) {
			continue
		}
		if named.prefix != "" && !roots.contain(named.prefix) {
			if r.belongsToDelta(fname) {
				return "", nil, fmt.Errorf("%s of the delta is part of the word %q, so it can't be moved to the delta dir", fname, named.word)
			}
			continue
		}
		if moves(fname) {
			paths = append(paths, locatedPath{namedPath: named, fname: fname})
		}
	}
	var sb strings.Builder
	var moved []string
	last := 0
	for _, p := range paths {
		moved = append(moved, p.fname)
		sb.WriteString(s[last:p.start])
		sb.WriteString(p.spelling.delta)
		last = p.start + len(p.spelling.base)
	}
	if last == 0 {
		return s, moved, nil
	}
	sb.WriteString(s[last:])
	return sb.String(), moved, nil
}

// pathRootsBinding is the binding of a step that lists path roots,
// separated by spaces: words that a build path may follow in the path
// files listed by the step, such as the placeholder for a sandbox
// directory into which a tool copies build files. A build path that
// follows a path root and a slash at the start of a word is relocated like
// a path that starts a word. Only delta builds read it.
const pathRootsBinding = "path_roots"

// pathRoots are the texts that may stand before a path in a word of a
// path file: each path root with the slash that separates it from the
// path.
type pathRoots []string

// newPathRoots returns the path roots that def lists.
func newPathRoots(def StepDef) pathRoots {
	var roots pathRoots
	for word := range strings.FieldsSeq(def.Binding(pathRootsBinding)) {
		roots = append(roots, word+"/")
	}
	return roots
}

// contain returns whether prefix, the part of a word before a path, is
// one of roots.
func (roots pathRoots) contain(prefix string) bool {
	return slices.Contains(roots, prefix)
}

// union returns roots together with each root in other that roots does
// not contain.
func (roots pathRoots) union(other pathRoots) pathRoots {
	for _, root := range other {
		if !roots.contain(root) {
			roots = append(roots, root)
		}
	}
	return roots
}

// dirSpelling is a spelling of the base dir in commands, with the same
// spelling of the delta dir. Both end with a slash.
type dirSpelling struct {
	base, delta string
}

// dirSpellings are the spellings of the base dir in commands: relative to
// the working directory, and absolute.
type dirSpellings []dirSpelling

func newDirSpellings(ctx context.Context, path *Path, opts *DeltaOptions) dirSpellings {
	relative := dirSpelling{
		base:  path.MaybeToWD(ctx, opts.baseDir) + "/",
		delta: path.MaybeToWD(ctx, opts.dir) + "/",
	}
	absolute := dirSpelling{
		base:  filepath.ToSlash(absFromExecRoot(path.ExecRoot, opts.baseDir)) + "/",
		delta: filepath.ToSlash(absFromExecRoot(path.ExecRoot, opts.dir)) + "/",
	}
	if absolute == relative {
		return dirSpellings{relative}
	}
	return dirSpellings{relative, absolute}
}

// namedPath is a path in a text that starts with a spelling of the base
// dir.
type namedPath struct {
	// start is the offset of the path in the text.
	start    int
	spelling dirSpelling
	// rel is the path relative to the base dir.
	rel string
	// prefix is the part of word before the path. It is empty when the
	// path starts the word.
	prefix string
	// word is the word of the text that contains the path.
	word string
}

// pathsIn yields the paths in s that start with a spelling of the base
// dir, in the order of s.
func (sp dirSpellings) pathsIn(s string) iter.Seq[namedPath] {
	return func(yield func(namedPath) bool) {
		wordStart := 0
		for i := 0; i < len(s); i++ {
			if i > 0 && startsPath(s[i-1]) {
				wordStart = i
			}
			for _, spelling := range sp {
				if !strings.HasPrefix(s[i:], spelling.base) {
					continue
				}
				end := i + len(spelling.base)
				for end < len(s) && !endsPath(s[end]) {
					end++
				}
				rel := strings.TrimRight(s[i+len(spelling.base):end], "/")
				if rel != "" && !yield(namedPath{
					start:    i,
					spelling: spelling,
					rel:      rel,
					prefix:   s[wordStart:i],
					word:     s[wordStart:end],
				}) {
					return
				}
				i = end - 1
				break
			}
		}
	}
}

// endsPath reports whether c is a byte that ends a path in a command.
func endsPath(c byte) bool {
	return strings.IndexByte(" \t\n\r'\"`;|&<>(){}$,:=*?[]\\#!", c) >= 0
}

// startsPath reports whether a path in a command may start after c.
func startsPath(c byte) bool {
	return endsPath(c) || c == '@'
}
