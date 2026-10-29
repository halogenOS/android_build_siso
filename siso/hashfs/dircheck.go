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
	openDir(name string) (dirInfo, error)
}

// dirInfo is an open directory.
type dirInfo interface {
	// info returns what os.Lstat returns for the directory.
	info() (fs.FileInfo, error)
	// lstat returns what os.Lstat returns for the name in the directory.
	lstat(name string) (fs.FileInfo, error)
	io.Closer
}

// checkedDir is a directory that contains entries of the state, or
// directories that do.
type checkedDir struct {
	name   string
	parent *checkedDir // nil for the root directory
	// entries are the entries of the state in the directory.
	entries []*entryState
	// recorded is the entry of the state for the directory itself, nil
	// when the state has none.
	recorded *entryState
	// info is what lstat returned for the directory: the check of
	// recorded, or for a directory without one, the last check in the
	// directory. It is nil when the check did not get it.
	info fs.FileInfo

	open    sync.Once
	dir     dirInfo // nil when the directory could not be opened
	openErr error
	// unchecked counts the checks in the directory that have not
	// finished. The last one closes dir.
	unchecked atomic.Int64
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
		if isCleanName(es.ent.Name) {
			d := g.add(filepath.Dir(es.ent.Name))
			d.entries = append(d.entries, es)
		}
	}
	for i := range alloc {
		if d, ok := g.byName[alloc[i].ent.Name]; ok {
			d.recorded = &alloc[i]
		}
	}
	return g
}

// isCleanName reports whether name is a clean path. Only a check by the
// full path finds other names as os.Lstat does.
func isCleanName(name string) bool {
	return filepath.Clean(name) == name
}

func (g *checkedDirs) add(name string) *checkedDir {
	if d, ok := g.byName[name]; ok {
		return d
	}
	d := &checkedDir{name: name}
	g.byName[name] = d
	g.list = append(g.list, d)
	if parent := filepath.Dir(name); parent != name {
		d.parent = g.add(parent)
	}
	return d
}

// plainDirs returns the checked directories to store as plain
// directories ahead of the entries in them: those with a stored entry
// below them, apart from the root and from directories whose recorded
// entry is stored. A directory whose info the check did not get is left
// to the store, which looks it up itself.
func (g *checkedDirs) plainDirs(alloc []entryState) []*checkedDir {
	aboveStored := make(map[*checkedDir]bool)
	for i := range alloc {
		es := &alloc[i]
		if es.ftype == "" {
			continue
		}
		for d := g.byName[filepath.Dir(es.ent.Name)]; d != nil && !aboveStored[d]; d = d.parent {
			aboveStored[d] = true
		}
	}
	var dirs []*checkedDir
	for _, d := range g.list {
		storedByEntry := d.recorded != nil && d.recorded.ftype == "dir"
		if aboveStored[d] && d.parent != nil && !storedByEntry && d.info != nil {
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
		check := nameCheck{es: es, records: g.byName[es.ent.Name]}
		if isCleanName(es.ent.Name) {
			check.dir = g.byName[filepath.Dir(es.ent.Name)]
		}
		checks = append(checks, check)
	}
	for _, d := range g.list {
		if len(d.entries) == 0 && d.recorded == nil {
			checks = append(checks, nameCheck{dir: d})
		}
	}
	for _, check := range checks {
		if check.dir != nil {
			check.dir.unchecked.Add(1)
		}
	}
	return checks
}

// dirFallbacks counts the directories that could not be opened and the
// entries in them, which are checked by their full path.
type dirFallbacks struct {
	dirs    atomic.Int64
	entries atomic.Int64
}

// dirCheck updates the entries of the state from the disk, relative to
// their open directory where it can.
type dirCheck struct {
	dirs *checkedDirs
	// di is nil when fsm cannot check names relative to an open
	// directory. dirs is then empty.
	di dirInfoer
	// fsm checks a name by its full path.
	fsm FileInfoer
	// update updates the entry from what lstat returned for it.
	update    func(ctx context.Context, es *entryState, fi fs.FileInfo, err error) error
	fallbacks dirFallbacks
}

// run runs one check of dirs.nameChecks.
func (c *dirCheck) run(ctx context.Context, check nameCheck) error {
	if check.dir == nil {
		fi, err := c.fsm.FileInfo(ctx, check.es.ent)
		return c.update(ctx, check.es, fi, err)
	}
	d := check.dir
	d.open.Do(func() {
		d.dir, d.openErr = c.di.openDir(d.name)
		if d.openErr != nil {
			c.fallBack(ctx, d)
		}
	})
	defer c.finish(ctx, d)
	if check.es == nil {
		return nil
	}
	fi, err := c.lstat(ctx, check)
	if check.records != nil && err == nil {
		check.records.info = fi
	}
	return c.update(ctx, check.es, fi, err)
}

// lstat returns what os.Lstat returns for the entry of check.
func (c *dirCheck) lstat(ctx context.Context, check nameCheck) (fs.FileInfo, error) {
	d := check.dir
	switch {
	case d.dir != nil:
		return d.dir.lstat(filepath.Base(check.es.ent.Name))
	case errors.Is(d.openErr, syscall.ENOENT):
		// A directory that does not exist has no names in it.
		return nil, &fs.PathError{Op: "lstat", Path: check.es.ent.Name, Err: syscall.ENOENT}
	default:
		return c.fsm.FileInfo(ctx, check.es.ent)
	}
}

// fallBack counts d as a directory whose entries are checked by their
// full path, and logs why when the open failed for an unexpected reason.
// ENOENT is expected for a directory that does not exist, and ENOTDIR for
// a symlink to a directory and for a file.
func (c *dirCheck) fallBack(ctx context.Context, d *checkedDir) {
	if errors.Is(d.openErr, syscall.ENOENT) {
		return
	}
	c.fallbacks.dirs.Add(1)
	c.fallbacks.entries.Add(int64(len(d.entries)))
	if !errors.Is(d.openErr, syscall.ENOTDIR) {
		clog.Warningf(ctx, "check %d files in %s by full path: %v", len(d.entries), d.name, d.openErr)
	}
}

// finish ends one check in d. The last check gets the info of d when d
// has no recorded entry, because the update may remove stale files in d,
// and closes d.
func (c *dirCheck) finish(ctx context.Context, d *checkedDir) {
	if d.unchecked.Add(-1) > 0 || d.dir == nil {
		return
	}
	if d.recorded == nil {
		fi, err := d.dir.info()
		if err != nil {
			clog.Warningf(ctx, "failed to stat %q: %v", d.name, err)
		} else {
			d.info = fi
		}
	}
	if err := d.dir.Close(); err != nil {
		clog.Warningf(ctx, "Failed to close %s: %v", d.name, err)
	}
}

// dirLevels are directories to store, bucketed by the number of
// directories above them.
type dirLevels [][]storedDir

// storedDir is a directory to store, with the entry to store for it.
type storedDir struct {
	name string
	e    *entry
}

func (l *dirLevels) add(d storedDir) {
	depth := strings.Count(filepath.ToSlash(d.name), "/")
	for len(*l) <= depth {
		*l = append(*l, nil)
	}
	(*l)[depth] = append((*l)[depth], d)
}
