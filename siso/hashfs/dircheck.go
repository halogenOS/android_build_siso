// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package hashfs

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"

	"go.chromium.org/build/siso/o11y/clog"
)

// dirInfoer is implemented by a FileInfoer that also checks names
// relative to an open directory. A network file system looks up every
// part of a full path again, so a check relative to the directory costs
// one lookup per name instead of one per part of the path.
type dirInfoer interface {
	// openDir opens the directory name. It fails with ENOTDIR when name
	// is a symlink.
	openDir(ctx context.Context, name string) (dirInfo, error)
}

// dirInfo is an open directory.
type dirInfo interface {
	// info returns what os.Lstat returns for the directory.
	info(ctx context.Context) (fs.FileInfo, error)
	// lstat returns what os.Lstat returns for the name in the directory.
	lstat(ctx context.Context, name string) (fs.FileInfo, error)
	// openDir opens the directory name in the directory, as
	// dirInfoer.openDir does.
	openDir(ctx context.Context, name string) (dirInfo, error)
	io.Closer
}

// checkedDir is a directory that contains entries of the state, or
// directories that do.
type checkedDir struct {
	name    string
	parent  *checkedDir   // nil for the root directory
	subdirs []*checkedDir // the directories in this one
	// entries are the entries of the state in the directory.
	entries []*entryState
	// recorded is the entry of the state for the directory itself, nil
	// when the state has none.
	recorded *entryState
	// info is what lstat returned for the directory: the check of
	// recorded, or for a directory without one, the last check in the
	// directory. It is nil when the check did not get it.
	info fs.FileInfo

	// mu guards the open directory. The first lookup counted in the
	// directory opens it, and the last one closes it. A lookup counted
	// after that opens it again.
	mu     sync.Mutex
	opened bool
	// dir and openErr are set by dirLookup.open and kept until the last
	// counted lookup releases the directory.
	dir     dirInfo // nil when the directory could not be opened
	openErr error
	// unchecked counts the lookups in the directory that have not
	// finished.
	unchecked int64

	// aboveChecked is set once the check on first use has checked the
	// recorded entries of this directory and of the directories above.
	aboveChecked atomic.Bool
	// belowChecked runs the check on first use of every entry below
	// this directory, when the directory is missing on the disk.
	belowChecked sync.Once
}

// subtree returns d and every directory below it, top down.
func (d *checkedDir) subtree() []*checkedDir {
	dirs := []*checkedDir{d}
	for i := 0; i < len(dirs); i++ {
		dirs = append(dirs, dirs[i].subdirs...)
	}
	return dirs
}

// checkedDirs are the directories of the entries of the state and of
// their parents.
type checkedDirs struct {
	byName map[string]*checkedDir
	list   []*checkedDir
}

// groupByDir returns the directories that contain entries, or
// directories that do.
func groupByDir(alloc []entryState) *checkedDirs {
	g := &checkedDirs{byName: make(map[string]*checkedDir)}
	for i := range alloc {
		es := &alloc[i]
		d := g.add(parentName(es.ent.Name))
		d.entries = append(d.entries, es)
	}
	for i := range alloc {
		if d, ok := g.byName[alloc[i].ent.Name]; ok {
			d.recorded = &alloc[i]
		}
	}
	return g
}

func (g *checkedDirs) add(name string) *checkedDir {
	if d, ok := g.byName[name]; ok {
		return d
	}
	d := g.addTop(name)
	if parent := parentName(name); parent != name {
		d.parent = g.add(parent)
		d.parent.subdirs = append(d.parent.subdirs, d)
	}
	return d
}

// addTop adds the directory name without the directories above it, so
// add stops at name and every directory added below it has a parent.
func (g *checkedDirs) addTop(name string) *checkedDir {
	d := &checkedDir{name: name}
	g.byName[name] = d
	g.list = append(g.list, d)
	return d
}

// plainDirs returns the checked directories to store as plain
// directories ahead of the entries in them: those with a stored entry
// below them, apart from the root and from directories whose recorded
// entry is stored. A directory whose info the check did not get, or got
// for something other than a directory, is left to the store, which looks
// it up itself.
func (g *checkedDirs) plainDirs(alloc []entryState) []*checkedDir {
	aboveStored := make(map[*checkedDir]bool)
	for i := range alloc {
		es := &alloc[i]
		if es.ftype == "" {
			continue
		}
		for d := g.byName[parentName(es.ent.Name)]; d != nil && !aboveStored[d]; d = d.parent {
			aboveStored[d] = true
		}
	}
	var dirs []*checkedDir
	for _, d := range g.list {
		storedByEntry := d.recorded != nil && d.recorded.ftype == "dir"
		if aboveStored[d] && d.parent != nil && !storedByEntry && d.info != nil && d.info.IsDir() {
			dirs = append(dirs, d)
		}
	}
	return dirs
}

// nameCheck is one check of the update from the disk: one entry, or the
// info of a directory that contains no entries.
type nameCheck struct {
	es *entryState // nil when the check only gets the info of dir
	// dir is the directory that contains es, nil when es is checked by
	// its full path.
	dir *checkedDir
	// records is the directory that es is the recorded entry of.
	records *checkedDir
}

// nameChecks returns one check per entry of the state, and one for the
// info of each directory without entries or a recorded entry.
func (g *checkedDirs) nameChecks(alloc []entryState) []nameCheck {
	checks := make([]nameCheck, 0, len(alloc))
	for i := range alloc {
		es := &alloc[i]
		checks = append(checks, nameCheck{
			es:      es,
			dir:     g.byName[parentName(es.ent.Name)],
			records: g.byName[es.ent.Name],
		})
	}
	for _, d := range g.list {
		if len(d.entries) == 0 && d.recorded == nil {
			checks = append(checks, nameCheck{dir: d})
		}
	}
	for _, check := range checks {
		if check.dir != nil {
			check.dir.count(1)
		}
	}
	return checks
}

// count counts n lookups in d, each of which ends with dirLookup.release.
func (d *checkedDir) count(n int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.unchecked += n
}

// dirFallbacks counts the directories that could not be opened and the
// lookups of names in them, which are made by full path.
type dirFallbacks struct {
	dirs  atomic.Int64
	names atomic.Int64
}

// dirLookup looks names up relative to their open directory where fsm
// can, and by their full path otherwise.
type dirLookup struct {
	// di is nil when fsm cannot look names up relative to an open
	// directory.
	di dirInfoer
	// fsm looks a name up by its full path.
	fsm       FileInfoer
	fallbacks dirFallbacks
	// inParent opens a directory that has a parent relative to the open
	// parent, so a network file system looks up only the last part of
	// the path. A directory without a parent opens by full path. Each
	// directory with a parent counts as one lookup in the parent, which
	// ends when the directory has no lookup left, so the parent is open
	// whenever a directory below it opens.
	inParent bool
	// opened, when set, is called with each directory right after it
	// opens, before any lookup in it.
	opened func(ctx context.Context, d *checkedDir)
}

func newDirLookup(fsm FileInfoer) *dirLookup {
	l := &dirLookup{fsm: fsm}
	if di, ok := fsm.(dirInfoer); ok {
		l.di = di
	}
	return l
}

// open opens d for the lookups counted in it, unless it is open already.
// With inParent, the directory above d opens first, and d fails to open
// as that directory did when it cannot open.
func (l *dirLookup) open(ctx context.Context, d *checkedDir) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.opened {
		return
	}
	d.opened = true
	if parent := d.parent; l.inParent && parent != nil {
		l.open(ctx, parent)
		if parent.dir == nil {
			// The names in d are looked up as those in the parent.
			d.openErr = parent.openErr
			return
		}
		d.dir, d.openErr = parent.dir.openDir(ctx, filepath.Base(d.name))
	} else {
		d.dir, d.openErr = l.di.openDir(ctx, d.name)
	}
	if d.openErr != nil {
		l.fallBack(ctx, d)
		return
	}
	if l.opened != nil {
		l.opened(ctx, d)
	}
}

// lstat returns what os.Lstat returns for es, which lies in d, as a lookup
// counted in d.
func (l *dirLookup) lstat(ctx context.Context, d *checkedDir, es *entryState) (fs.FileInfo, error) {
	return l.lstatIn(ctx, d, es.ent.Name, func(ctx context.Context) (fs.FileInfo, error) {
		return l.fsm.FileInfo(ctx, es.ent)
	})
}

// lstatIn returns what os.Lstat returns for the file name, which lies in
// d, as a lookup counted in d: relative to d where it can, and from
// byFullPath otherwise.
func (l *dirLookup) lstatIn(ctx context.Context, d *checkedDir, name string, byFullPath func(context.Context) (fs.FileInfo, error)) (fs.FileInfo, error) {
	if l.di == nil {
		return byFullPath(ctx)
	}
	l.open(ctx, d)
	switch {
	case d.dir != nil:
		return d.dir.lstat(ctx, filepath.Base(name))
	case errors.Is(d.openErr, syscall.ENOENT):
		// A directory that does not exist has no names in it.
		return nil, &fs.PathError{Op: "lstat", Path: name, Err: syscall.ENOENT}
	default:
		l.fallbacks.names.Add(1)
		return byFullPath(ctx)
	}
}

// fallBack counts d as a directory whose names are looked up by full
// path, and logs why when the open failed for an unexpected reason.
// ENOENT is expected for a directory that does not exist, and ENOTDIR for
// a symlink to a directory and for a file.
func (l *dirLookup) fallBack(ctx context.Context, d *checkedDir) {
	if errors.Is(d.openErr, syscall.ENOENT) {
		return
	}
	l.fallbacks.dirs.Add(1)
	if !errors.Is(d.openErr, syscall.ENOTDIR) {
		clog.Warningf(ctx, "look up the names in %s by full path: %v", d.name, d.openErr)
	}
}

// release ends one lookup counted in d. The last one closes d, after
// beforeClose, when not nil, has read the open directory. With inParent,
// it then ends the lookup of d in the directory above.
func (l *dirLookup) release(ctx context.Context, d *checkedDir, beforeClose func(dirInfo)) {
	d.mu.Lock()
	d.unchecked--
	if d.unchecked > 0 {
		d.mu.Unlock()
		return
	}
	dir := d.dir
	d.opened, d.dir, d.openErr = false, nil, nil
	d.mu.Unlock()
	if l.inParent && d.parent != nil {
		defer l.release(ctx, d.parent, nil)
	}
	if dir == nil {
		return
	}
	if beforeClose != nil {
		beforeClose(dir)
	}
	if err := dir.Close(); err != nil {
		clog.Warningf(ctx, "Failed to close %s: %v", d.name, err)
	}
}

// dirCheck updates the entries of the state from the disk, relative to
// their open directory where it can.
type dirCheck struct {
	// dirs is empty when lookup cannot look names up relative to an open
	// directory.
	dirs   *checkedDirs
	lookup *dirLookup
	// update updates the entry from what lstat returned for it.
	update func(ctx context.Context, es *entryState, fi fs.FileInfo, err error) error
}

// run runs one check of dirs.nameChecks.
func (c *dirCheck) run(ctx context.Context, check nameCheck) error {
	if check.dir == nil {
		fi, err := c.lookup.fsm.FileInfo(ctx, check.es.ent)
		return c.update(ctx, check.es, fi, err)
	}
	d := check.dir
	defer c.finish(ctx, d)
	if check.es == nil {
		// finish gets the info of d from the open directory.
		c.lookup.open(ctx, d)
		return nil
	}
	fi, err := c.lookup.lstat(ctx, d, check.es)
	if check.records != nil && err == nil {
		check.records.info = fi
	}
	return c.update(ctx, check.es, fi, err)
}

// finish ends one check in d. The last check gets the info of d when d
// has no recorded entry, because the update may remove stale files in d,
// and closes d.
func (c *dirCheck) finish(ctx context.Context, d *checkedDir) {
	c.lookup.release(ctx, d, func(dir dirInfo) {
		if d.recorded != nil {
			return
		}
		fi, err := dir.info(ctx)
		if err != nil {
			clog.Warningf(ctx, "failed to stat %q: %v", d.name, err)
			return
		}
		d.info = fi
	})
}

// dirLevels are directories to store, bucketed by the number of
// directories above them.
type dirLevels [][]storedDir

// storedDir is a directory to store, and how to store it.
type storedDir struct {
	name  string
	store func(ctx context.Context) error
}

func (l *dirLevels) add(d storedDir) {
	depth := strings.Count(filepath.ToSlash(d.name), "/")
	for len(*l) <= depth {
		*l = append(*l, nil)
	}
	(*l)[depth] = append((*l)[depth], d)
}
