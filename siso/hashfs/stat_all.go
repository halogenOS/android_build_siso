// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package hashfs

import (
	"context"
	"io/fs"

	"golang.org/x/sync/errgroup"

	"go.chromium.org/build/siso/o11y/clog"
	"go.chromium.org/build/siso/runtimex"
)

// StatResult is what StatMtime returns for one name.
type StatResult struct {
	FileInfo FileInfo
	Err      error
}

// StatMtimeAll returns what StatMtime returns for each of fnames, relative
// to root, in the order of fnames. It looks each name below root up
// relative to the directory it lies in, which opens relative to the open
// directory above it, so a network file system that looks up every part
// of a full path again gets one lookup per name and one per directory.
// The directories are walked depth first, as many at a time as the
// blocking thread share in runtimex allows, so the directories open in a
// worker are those on the path from root to the directory it walks.
func (hfs *HashFS) StatMtimeAll(ctx context.Context, root string, fnames []string) []StatResult {
	w := hfs.newNameWalk(root, fnames)
	w.workers.SetLimit(runtimex.BlockingThreadLimit())
	w.workers.Go(func() error {
		w.walkDir(ctx, w.top)
		return nil
	})
	for _, i := range w.outside {
		w.workers.Go(func() error {
			fi, err := hfs.StatMtime(ctx, root, fnames[i])
			w.results[i] = StatResult{FileInfo: fi, Err: err}
			return nil
		})
	}
	// The lookups write their errors to results, so the group has none.
	_ = w.workers.Wait()
	clog.Infof(ctx, "stat %d names, by full path after a failed open: dirs=%d names=%d", len(fnames), w.lookup.fallbacks.dirs.Load(), w.lookup.fallbacks.names.Load())
	return w.results
}

// nameWalk looks names up on the disk, one directory after another.
type nameWalk struct {
	hfs     *HashFS
	root    string
	fnames  []string
	results []StatResult
	lookup  *dirLookup
	// top is root, opened by full path. Every other directory opens
	// relative to the one above it.
	top *checkedDir
	// names are the indices in fnames of the names in each directory.
	names map[*checkedDir][]int
	// outside are the indices in fnames of the names that do not lie
	// below root, which are looked up by full path.
	outside []int
	workers errgroup.Group
}

func (hfs *HashFS) newNameWalk(root string, fnames []string) *nameWalk {
	w := &nameWalk{
		hfs:     hfs,
		root:    root,
		fnames:  fnames,
		results: make([]StatResult, len(fnames)),
		lookup:  newDirLookup(hfs.diskInfoer()),
		names:   make(map[*checkedDir][]int),
	}
	w.lookup.inParent = true
	w.lookup.opened = w.storeDir
	dirs := &checkedDirs{byName: make(map[string]*checkedDir)}
	w.top = dirs.addTop(cleanName(root))
	for i, fname := range fnames {
		dir := parentName(makeFullpath(root, fname))
		if !InDir(dir, w.top.name) {
			w.outside = append(w.outside, i)
			continue
		}
		d := dirs.add(dir)
		w.names[d] = append(w.names[d], i)
	}
	for _, d := range dirs.list {
		// The names in d count as one lookup, and each directory in d
		// as one more, so dirLookup.release closes d once the walk
		// below d ends.
		d.count(int64(1 + len(d.subdirs)))
	}
	return w
}

// walkDir looks up the names in d, and then walks each directory in d on
// a free worker, or on this one when no worker is free.
func (w *nameWalk) walkDir(ctx context.Context, d *checkedDir) {
	defer w.lookup.release(ctx, d, nil)
	for _, i := range w.names[d] {
		w.results[i] = w.stat(ctx, d, w.fnames[i])
	}
	for _, sub := range d.subdirs {
		walk := func() error {
			w.walkDir(ctx, sub)
			return nil
		}
		if !w.workers.TryGo(walk) {
			_ = walk()
		}
	}
}

// stat returns what StatMtime returns for fname, which lies in d. The
// check of the entry of the state for fname and the stat share one lookup
// of fname, so a name whose entry the check drops is not looked up again.
func (w *nameWalk) stat(ctx context.Context, d *checkedDir, fname string) StatResult {
	fullname := makeFullpath(w.root, fname)
	lstat := w.lstatOnce(d, fullname)
	w.hfs.pending.checkNameWithLstat(ctx, fullname, func(ctx context.Context, _ *entryState) (fs.FileInfo, error) {
		return lstat(ctx, fullname)
	})
	fi, err := w.hfs.stat(ctx, w.root, fname, false, lstat)
	return StatResult{FileInfo: fi, Err: err}
}

// lstatOnce returns the lstat that stat calls for fullname, which lies in
// d. It looks fullname up relative to d on the first call, and returns
// that result on later calls. A name that stat reaches through a symlink
// above fullname, it looks up by full path.
func (w *nameWalk) lstatOnce(d *checkedDir, fullname string) func(context.Context, string) (fs.FileInfo, error) {
	looked := false
	var fi fs.FileInfo
	var err error
	return func(ctx context.Context, name string) (fs.FileInfo, error) {
		if name != fullname {
			return w.hfs.OS.Lstat(ctx, name)
		}
		if !looked {
			fi, err = w.lookup.lstatIn(ctx, d, fullname, func(ctx context.Context) (fs.FileInfo, error) {
				return w.hfs.OS.Lstat(ctx, fullname)
			})
			looked = true
		}
		return fi, err
	}
}

// storeDir checks the entry of the state for d, which has just opened,
// against the info of the open directory, and then stores d as a plain
// directory. A name stored below d then finds every directory above it in
// memory, instead of looking each up by full path. The check comes first,
// so the entry of the state for d is stored before anything in d.
func (w *nameWalk) storeDir(ctx context.Context, d *checkedDir) {
	fi, err := d.dir.info(ctx)
	w.hfs.pending.checkNameWithLstat(ctx, d.name, func(context.Context, *entryState) (fs.FileInfo, error) {
		return fi, err
	})
	if err != nil {
		clog.Warningf(ctx, "failed to stat %s: %v", d.name, err)
		return
	}
	if err := w.hfs.directory.storePlainDir(ctx, d.name, fi); err != nil {
		clog.Warningf(ctx, "failed to store dir %s: %v", d.name, err)
	}
}
