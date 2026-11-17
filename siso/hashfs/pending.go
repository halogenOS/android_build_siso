// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package hashfs

import (
	"context"
	"errors"
	"io/fs"
	"iter"
	"slices"
	"sync"
	"sync/atomic"

	"golang.org/x/sync/errgroup"

	pb "go.chromium.org/build/siso/hashfs/proto"
	"go.chromium.org/build/siso/o11y/clog"
	"go.chromium.org/build/siso/runtimex"
	"go.chromium.org/build/siso/sync/throughput"
)

// checkStage is how the check on first use of an entry of the state
// ended. An entry without a stage is not checked yet.
type checkStage struct{ name string }

var (
	// stageChecked is an entry compared with the disk, and stored
	// unless the check dropped it.
	stageChecked = checkStage{"checked"}
	// stageDiscarded is an entry dropped without a check, as its name
	// was removed.
	stageDiscarded = checkStage{"discarded"}
)

// pendingEntries are the entries of the state that HashFS checks against
// the disk when the build first looks them up. Each entry is checked
// once, by the rules of updateFromDisk, and then stored.
type pendingEntries struct {
	initial *initialEntryStates
	// byName and dirs are read only after newPendingEntries.
	byName map[string]*entryState
	dirs   *checkedDirs
	// lookup looks the names in dirs up relative to their open
	// directory.
	lookup *dirLookup
	hfs    *HashFS
	// nremaining counts the entries that are neither checked nor
	// discarded.
	nremaining atomic.Int64
	// firstErr is the first error of a check, returned by Close.
	firstErr atomic.Pointer[error]
	// allChecked runs checkAll once.
	allChecked    sync.Once
	allCheckedErr error
}

func newPendingEntries(initial *initialEntryStates, hfs *HashFS) *pendingEntries {
	p := &pendingEntries{
		initial: initial,
		byName:  make(map[string]*entryState, len(initial.alloc)),
		dirs:    groupByDir(initial.alloc),
		lookup:  newDirLookup(initial.fsm),
		hfs:     hfs,
	}
	for es := range initial.entries() {
		p.byName[es.ent.Name] = es
	}
	p.nremaining.Store(int64(len(initial.alloc)))
	return p
}

// remaining returns the number of entries not checked yet.
func (p *pendingEntries) remaining() int64 {
	if p == nil {
		return 0
	}
	return p.nremaining.Load()
}

// err returns the first error of a check.
func (p *pendingEntries) err() error {
	if p == nil {
		return nil
	}
	if err := p.firstErr.Load(); err != nil {
		return *err
	}
	return nil
}

// ensure is the beforeAccess hook of the root directory. It checks the
// entries of the state on the parents of name, top down, and then the
// entry for name. A recorded directory is then stored before anything in
// it. For a directory missing on the disk, it also checks the entries
// below it, so storing them makes the directory in memory.
func (p *pendingEntries) ensure(ctx context.Context, name string) {
	if p.remaining() == 0 {
		return
	}
	p.checkWithParents(ctx, name)
	p.checkBelowIfMissing(ctx, name)
}

// checkWithParents checks the entries on the parents of name, top down,
// and then the entry for name.
func (p *pendingEntries) checkWithParents(ctx context.Context, name string) {
	// The parents below the deepest directory known to dirs, bottom up.
	var unknown []string
	for dir := parentName(name); ; {
		if d, ok := p.dirs.byName[dir]; ok {
			p.checkAbove(ctx, d)
			break
		}
		unknown = append(unknown, dir)
		parent := parentName(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	for _, dir := range slices.Backward(unknown) {
		p.checkName(ctx, dir)
	}
	p.checkName(ctx, name)
}

// checkAbove checks the recorded entries of d and of the directories
// above it, top down.
func (p *pendingEntries) checkAbove(ctx context.Context, d *checkedDir) {
	if d == nil || d.aboveChecked.Load() {
		return
	}
	p.checkAbove(ctx, d.parent)
	if d.recorded != nil {
		p.check(ctx, d.recorded)
	}
	d.aboveChecked.Store(true)
}

// checkBelowIfMissing checks every entry below the directory name once,
// when the directory is missing on the disk.
func (p *pendingEntries) checkBelowIfMissing(ctx context.Context, name string) {
	d, ok := p.dirs.byName[name]
	if !ok {
		return
	}
	d.belowChecked.Do(func() {
		_, err := p.hfs.OS.Lstat(context.WithoutCancel(ctx), name)
		if !errors.Is(err, fs.ErrNotExist) {
			return
		}
		for _, dir := range d.subtree() {
			p.checkAbove(ctx, dir)
			p.checkInParallel(ctx, dir.entries)
		}
	})
}

// checkFolder checks the entries in the directory name.
func (p *pendingEntries) checkFolder(ctx context.Context, name string) {
	if p.remaining() == 0 {
		return
	}
	d, ok := p.dirs.byName[name]
	if !ok {
		return
	}
	p.checkAbove(ctx, d)
	p.checkInParallel(ctx, d.entries)
}

// checkInParallel checks entries, whose parents are checked already.
func (p *pendingEntries) checkInParallel(ctx context.Context, entries []*entryState) {
	var eg errgroup.Group
	eg.SetLimit(runtimex.NumCPU())
	for _, es := range entries {
		eg.Go(func() error {
			p.check(ctx, es)
			return nil
		})
	}
	// check stores its errors in the entries, so the group has none.
	_ = eg.Wait()
}

// checkAll checks every entry not checked yet, on the worker pool of
// updateFromDisk, and then sets the tainted files of hfs.
func (p *pendingEntries) checkAll(ctx context.Context) error {
	if p == nil {
		return nil
	}
	p.allChecked.Do(func() {
		unchecked := p.unchecked()
		workers, err := throughput.Run(ctx, "check on first use", len(unchecked), func(ctx context.Context, i int) error {
			p.checkWithParents(ctx, unchecked[i].ent.Name)
			return nil
		})
		clog.Infof(ctx, "check on first use, all of the remaining %d entries: workers=%d err=%v", len(unchecked), workers, err)
		p.allCheckedErr = err
		p.hfs.taintedFiles = namesWhere(p.initial.entries(), isTainted)
	})
	return p.allCheckedErr
}

// checkNamesOnWorkerPool checks the entries for fnames, relative to root,
// that are not checked yet, and the folders above them, on the worker
// pool used by updateFromDisk. As in updateFromDisk, a file is checked
// relative to the directory it lies in, which is opened once for all names
// in that directory. A name without an entry is left to the lookup that
// asks for it.
func (p *pendingEntries) checkNamesOnWorkerPool(ctx context.Context, root string, fnames iter.Seq[string]) error {
	unchecked := uncheckedOf(p.entriesFor(root, fnames))
	if len(unchecked) < 2 {
		// A lookup checks a single entry as fast as a worker does.
		return nil
	}
	return p.checkOnWorkerPool(ctx, unchecked)
}

// entriesFor returns the entries of the state for fnames, relative to
// root.
func (p *pendingEntries) entriesFor(root string, fnames iter.Seq[string]) iter.Seq[*entryState] {
	return func(yield func(*entryState) bool) {
		for fname := range fnames {
			if es, ok := p.byName[makeFullpath(root, fname)]; ok && !yield(es) {
				return
			}
		}
	}
}

// checkAtAndBelow checks the entries at and below the directory dir that
// are not checked yet, and the folders above them, on the worker pool
// used by updateFromDisk. It returns the entries there. Once it returns
// without an error, every entry it returns is checked or discarded.
func (p *pendingEntries) checkAtAndBelow(ctx context.Context, dir string) ([]*entryState, error) {
	entries := p.entriesAtAndBelow(dir)
	unchecked := uncheckedOf(slices.Values(entries))
	err := p.checkOnWorkerPool(ctx, unchecked)
	clog.Infof(ctx, "check on first use, %d of the %d entries in %s: err=%v", len(unchecked), len(entries), dir, err)
	return entries, err
}

// entriesAtAndBelow returns the entries of the state at and below the
// clean path of name.
func (p *pendingEntries) entriesAtAndBelow(name string) []*entryState {
	name = cleanName(name)
	var entries []*entryState
	if es, ok := p.byName[name]; ok {
		entries = append(entries, es)
	}
	if d, ok := p.dirs.byName[name]; ok {
		for _, dir := range d.subtree() {
			entries = append(entries, dir.entries...)
		}
	}
	return entries
}

// checkOnWorkerPool checks the unchecked entries and the folders above
// them on the worker pool used by updateFromDisk. As in updateFromDisk, a
// file is checked relative to the directory it lies in, which is opened
// once for all entries in that directory.
func (p *pendingEntries) checkOnWorkerPool(ctx context.Context, unchecked []*entryState) error {
	dirs := p.relativeDirs(unchecked)
	ran := make([]bool, len(unchecked))
	_, err := throughput.Run(ctx, "check stored names", len(unchecked), func(ctx context.Context, i int) error {
		ran[i] = true
		es, dir := unchecked[i], dirs[i]
		if dir == nil {
			p.ensure(ctx, es.ent.Name)
			return nil
		}
		defer p.lookup.release(ctx, dir, nil)
		p.checkAbove(ctx, dir)
		p.checkWithLstat(ctx, es, func(ctx context.Context, es *entryState) (fs.FileInfo, error) {
			return p.lookup.lstat(ctx, dir, es)
		})
		return nil
	})
	// Run stops early when ctx is done. A lookup it did not run still
	// counts in its directory, which stays open until released.
	for i, dir := range dirs {
		if dir != nil && !ran[i] {
			p.lookup.release(ctx, dir, nil)
		}
	}
	return err
}

// relativeDirs returns the directories for entries whose files a check
// can look up relative to the open directory: plain files in a directory
// of the state. The result is parallel to entries, nil for an entry that
// goes through ensure, as a recorded directory does, which ensure also
// handles when it is missing on the disk. Each directory returned counts
// one lookup per entry in it.
func (p *pendingEntries) relativeDirs(entries []*entryState) []*checkedDir {
	dirs := make([]*checkedDir, len(entries))
	if p.lookup.di == nil {
		return dirs
	}
	for i, es := range entries {
		if dir, ok := p.relativeDir(es); ok {
			dir.count(1)
			dirs[i] = dir
		}
	}
	return dirs
}

// relativeDir returns the directory of the state that es is checked
// relative to, unless es is a recorded directory.
func (p *pendingEntries) relativeDir(es *entryState) (*checkedDir, bool) {
	name := es.ent.Name
	if p.dirs.byName[name] != nil {
		return nil, false
	}
	dir, ok := p.dirs.byName[parentName(name)]
	return dir, ok
}

// checkName checks the entry for name, if the state has one, against the
// disk by full path and stores it, once.
func (p *pendingEntries) checkName(ctx context.Context, name string) {
	p.checkNameWithLstat(ctx, name, p.lstatByFullPath)
}

// checkNameWithLstat checks the entry for name, if the state has one,
// against what lstat returns for it and stores it, once.
func (p *pendingEntries) checkNameWithLstat(ctx context.Context, name string, lstat func(context.Context, *entryState) (fs.FileInfo, error)) {
	if p.remaining() == 0 {
		return
	}
	if es, ok := p.byName[name]; ok {
		p.checkWithLstat(ctx, es, lstat)
	}
}

// check checks es against the disk by full path and stores it, once.
func (p *pendingEntries) check(ctx context.Context, es *entryState) {
	p.checkWithLstat(ctx, es, p.lstatByFullPath)
}

// lstatByFullPath returns what lstat returns for the file of es, looked up
// by full path.
func (p *pendingEntries) lstatByFullPath(ctx context.Context, es *entryState) (fs.FileInfo, error) {
	return p.initial.fsm.FileInfo(ctx, es.ent)
}

// checkWithLstat checks es against what lstat returns for it and stores
// it, once. A second caller waits until the first is done. The check runs
// without the cancellation of ctx, so a cancelled caller does not set the
// result for every later one.
func (p *pendingEntries) checkWithLstat(ctx context.Context, es *entryState, lstat func(context.Context, *entryState) (fs.FileInfo, error)) {
	es.check.Do(func() {
		defer p.finish(es, &stageChecked)
		ctx := context.WithoutCancel(ctx)
		name := es.ent.Name
		fi, err := lstat(ctx, es)
		err = p.initial.updateEntry(ctx, es, fi, err)
		if err != nil {
			// Every lookup of name returns err, so the step that
			// uses name fails with it.
			p.recordErr(err)
			es.ftype = ""
			if _, serr := p.hfs.directory.storeChecked(ctx, name, newErrorEntry(err)); serr != nil {
				clog.Warningf(ctx, "failed to store the error of %q: %v", name, serr)
			}
			return
		}
		if !p.initial.clean() {
			p.hfs.clean.Store(false)
		}
		if es.ftype == "" {
			return
		}
		if _, err := p.hfs.directory.storeChecked(ctx, name, &es.e); err != nil {
			clog.Warningf(ctx, "failed to store %s %q: %v", es.ftype, name, err)
			es.ftype = ""
			p.recordErr(err)
		}
	})
}

// recordErr keeps err when it is the first error of a check.
func (p *pendingEntries) recordErr(err error) {
	p.hfs.clean.Store(false)
	p.firstErr.CompareAndSwap(nil, &err)
}

// discard drops the unchecked entries at and below name without
// checking them, once name is removed with everything in it.
func (p *pendingEntries) discard(name string) {
	if p.remaining() == 0 {
		return
	}
	for _, es := range p.entriesAtAndBelow(name) {
		p.drop(es)
	}
}

func (p *pendingEntries) drop(es *entryState) {
	es.check.Do(func() { p.finish(es, &stageDiscarded) })
}

func (p *pendingEntries) finish(es *entryState, stage *checkStage) {
	es.stage.Store(stage)
	p.nremaining.Add(-1)
}

// unchecked returns the entries not checked yet.
func (p *pendingEntries) unchecked() []*entryState {
	if p.remaining() == 0 {
		return nil
	}
	return uncheckedOf(p.initial.entries())
}

// uncheckedOf returns the entries of entries not checked yet.
func uncheckedOf(entries iter.Seq[*entryState]) []*entryState {
	var unchecked []*entryState
	for es := range entries {
		if es.stage.Load() == nil {
			unchecked = append(unchecked, es)
		}
	}
	return unchecked
}

// appendUnchecked appends to entries, the entries found in memory, the
// loaded entry of each of unchecked that was not discarded and is not in
// entries. unchecked is taken before the memory is read, so an entry
// checked in the meantime is found in memory, or saved as loaded.
func appendUnchecked(entries []*pb.Entry, unchecked []*entryState) []*pb.Entry {
	if len(unchecked) == 0 {
		return entries
	}
	inMemory := make(map[string]bool, len(entries))
	for _, ent := range entries {
		inMemory[ent.Name] = true
	}
	for _, es := range unchecked {
		if es.stage.Load() == &stageDiscarded || inMemory[es.ent.Name] {
			continue
		}
		// The next build checks the entry when it uses it.
		entries = append(entries, es.ent)
	}
	return entries
}
