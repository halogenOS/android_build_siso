// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package hashfs

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"iter"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/biogo/hts/bgzf"
	log "github.com/golang/glog"
	"github.com/klauspost/compress/zstd"
	"golang.org/x/sync/errgroup"
	"google.golang.org/protobuf/proto"

	"go.chromium.org/build/siso/hashfs/osfs"
	pb "go.chromium.org/build/siso/hashfs/proto"
	"go.chromium.org/build/siso/o11y/clog"
	"go.chromium.org/build/siso/reapi/digest"
	"go.chromium.org/build/siso/runtimex"
	"go.chromium.org/build/siso/sync/throughput"
	"go.chromium.org/build/siso/toolsupport/artfsutil"
	"go.chromium.org/build/siso/toolsupport/cogutil"
)

const defaultStateFile = ".siso_fs_state"

// defaultCompressThreads is the default number of threads to use for data
// compression. Using more than 8 threads is unlikely to provide any benefit
// due to coordination overhead and contention
var defaultCompressThreads = min(8, runtime.GOMAXPROCS(0))

// OutputLocalFunc returns true if given fname needs to be on local disk.
type OutputLocalFunc func(context.Context, string) bool

// IgnoreFunc returns true if given fname should be ignored in hashfs.
type IgnoreFunc func(context.Context, string) bool

// Option is an option for HashFS.
type Option struct {
	StateFile       string // filename that HashFS saves its state to
	GzipUsesBgzf    bool   // use bgzf for gzip compression
	CompressZstd    bool   // compress fs state using zstd instead of gzip
	CompressLevel   int    // compression level (0 = uncompressed, 1 = fastest, 10 = best)
	CompressThreads int    // number of threads to use for data compression

	KeepTainted bool // keep manually modified generated file

	// CheckOnFirstUse checks each entry of the state against the disk
	// when the build first looks it up, instead of all of them in New.
	// Entries never looked up are saved as they were loaded.
	CheckOnFirstUse bool

	DeferDigest bool // defer digest calculation to speed up nop build.

	// BaseStateFile is the state file of a base build that this build
	// continues from. HashFS reads it and never writes it. Its entries
	// replace the own entries of files outside OutputDir.
	BaseStateFile string
	// OutputDir is the absolute path of the only directory in which
	// HashFS changes files on the disk while it sets the state.
	// It is required with BaseStateFile.
	OutputDir string
	// Delta is the delta build that this build is, with BaseStateFile.
	// BaseState offers the run of the base build only when that run
	// prepared the same delta build.
	Delta DeltaBuild

	// PreparedDelta is the delta build that this build prepares
	// (-delta_targets), or nil. A completed run records it in the state,
	// with when the run started and finished.
	PreparedDelta *DeltaBuild

	MinFlushTimeout time.Duration // minimum timeout to flush operation (>= 10s)

	OSFSOption osfs.Option

	FSMonitor FSMonitor

	DataSource  DataSource
	OutputLocal OutputLocalFunc
	Ignore      IgnoreFunc
	CogFS       *cogutil.Client
	ArtFS       *artfsutil.Client

	SetStateLogger io.Writer // capture SetState log for test
}

// RegisterFlags registers flags for the option.
func (o *Option) RegisterFlags(flagSet *flag.FlagSet) {
	flagSet.StringVar(&o.StateFile, "fs_state", defaultStateFile, "fs state filename")
	flagSet.BoolVar(&o.GzipUsesBgzf, "fs_state_use_bgzf", true, "use bgzf for gzip compression")
	flagSet.BoolVar(&o.CompressZstd, "fs_state_use_zstd", false, "compress fs state using zstd instead of gzip")
	flagSet.IntVar(&o.CompressLevel, "fs_state_compression_level", 3, "fs state compression level (0 = uncompressed, 1 = fastest, 10 = best)")
	flagSet.IntVar(&o.CompressThreads, "fs_state_compression_threads", defaultCompressThreads, "number of threads to use for data compression")
	flagSet.BoolVar(&o.KeepTainted, "fs_keep_tainted", false, "keep manually modified generated file")
	flagSet.BoolVar(&o.DeferDigest, "fs_defer_digest", false, "defer digest calculation")
	flagSet.DurationVar(&o.MinFlushTimeout, "fs_min_flush_timeout", 10*time.Second, "minimum timeout for flush. ignored if it is shorter than 10s")
	o.OSFSOption.RegisterFlags(flagSet)
}

// DataSource is an interface to get digest source for digest and its name.
type DataSource interface {
	Source(context.Context, digest.Digest, string) digest.Source
}

func isGzip(b []byte) bool {
	// Files compressed with gzip always start with the magic bytes 0x1f 0x8b.
	return bytes.HasPrefix(b, []byte{0x1f, 0x8b})
}

func isZstd(b []byte) bool {
	// Files compressed with zstd always start with the magic bytes 0x28 0xb5 0x2f 0xfd.
	return bytes.HasPrefix(b, []byte{0x28, 0xb5, 0x2f, 0xfd})
}

func loadFile(ctx context.Context, opts Option) ([]byte, error) {
	f, err := os.Open(opts.StateFile)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err := f.Close(); err != nil {
			clog.Warningf(ctx, "Failed to close %s: %v", opts.StateFile, err)
		}
	}()

	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}

	// The first 4 bytes of the file are enough to determine the compression format.
	magicBytes := make([]byte, 4)
	if _, err := io.ReadFull(f, magicBytes); err != nil {
		return nil, err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}

	var r io.ReadCloser
	if isZstd(magicBytes) {
		clog.Infof(ctx, "fs_state is zstd compressed")
		var zd *zstd.Decoder
		zd, err = zstd.NewReader(f)
		if err != nil {
			return nil, err
		}
		r = zd.IOReadCloser()
	} else if isGzip(magicBytes) {
		clog.Infof(ctx, "fs_state is gzip compressed")
		if opts.GzipUsesBgzf {
			r, err = bgzf.NewReader(f, 0)
			if err == nil {
				clog.Infof(ctx, "using bgzf for faster gzip decompression")
			} else if errors.Is(err, bgzf.ErrNoBlockSize) {
				// bgzf refuses to decompress regular gzip files, so we need to
				// check for this case and retry with a regular gzip reader.
				clog.Infof(ctx, "not bgzf, retrying as regular gzip")
				if _, err := f.Seek(0, io.SeekStart); err != nil {
					return nil, err
				}
				r, err = gzip.NewReader(f)
			}
		} else {
			r, err = gzip.NewReader(f)
		}
		if err != nil {
			return nil, err
		}
	} else {
		return nil, errors.New("unknown compression format, neither gzip nor zstd?")
	}

	// Unfortunately, neither zstd nor gzip are able to provide the uncompressed size
	// of the data. However, it's a safe assumption that the uncompressed size is at
	// least as large as the compressed size (and even if not we're only wasting a
	// few bytes of memory).
	b := bytes.NewBuffer(make([]byte, 0, fi.Size()))

	if _, err = io.Copy(b, r); err != nil {
		_ = r.Close()
		return nil, err
	}

	if err = r.Close(); err != nil {
		return nil, err
	}

	return b.Bytes(), nil
}

// Load loads a HashFS's state.
func Load(ctx context.Context, opts Option) (*pb.State, error) {
	start := time.Now()
	b, err := loadFile(ctx, opts)
	if err != nil {
		return nil, err
	}
	durUncompress := time.Since(start)

	start = time.Now()
	state := &pb.State{}
	err = proto.Unmarshal(b, state)
	if err != nil {
		return nil, err
	}
	durUnmarshal := time.Since(start)
	clog.Infof(ctx, "Load fs state from %s: read/uncompress %s + unmarshal %s = total %s", opts.StateFile, durUncompress, durUnmarshal, durUncompress+durUnmarshal)

	cleanStateNames(state)
	return state, nil
}

// cleanStateNames sets the names of the entries, the missing outputs and
// the missing digests of state to the names HashFS uses. A state saved by
// an older siso after a journal reconcile contains absolute paths as Ninja
// wrote them, with a double slash, next to their clean paths. When names
// change, the entries are sorted by name, and of the entries that end up
// with one name, the one updated last stays.
func cleanStateNames(state *pb.State) {
	renamed := false
	for _, ent := range state.Entries {
		name := entryName(ent)
		renamed = renamed || name != ent.Name
		ent.Name = name
	}
	for i, name := range state.MissingOutputs {
		state.MissingOutputs[i] = cleanName(name)
	}
	for i, name := range state.MissingDigests {
		state.MissingDigests[i] = cleanName(name)
	}
	if !renamed {
		// The names of a state saved by State are unique.
		return
	}
	slices.SortStableFunc(state.Entries, func(a, b *pb.Entry) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(b.UpdatedTime, a.UpdatedTime))
	})
	state.Entries = slices.CompactFunc(state.Entries, func(a, b *pb.Entry) bool {
		return a.Name == b.Name
	})
}

// entryName returns the name HashFS uses for the file of ent, an entry of
// a loaded state. On Windows, a leading `\` of the name is dropped.
func entryName(ent *pb.Entry) string {
	name := ent.Name
	if runtime.GOOS == "windows" {
		name = strings.TrimPrefix(name, `\`)
	}
	return cleanName(name)
}

// BaseState describes the base build for HashFS to continue from: the
// files recorded in the state of the base build and whether its last run
// completed, and whether that run prepared the delta build.
type BaseState struct {
	// files are the sorted full paths of the files in the state.
	files     []string
	completed bool
	// preparedRun is the completed last run when it prepared the delta
	// build that continues from the base build, or nil.
	preparedRun *PreparedRun
}

// newBaseState returns the base build of delta, a delta build, from
// state, the state of the base build.
func newBaseState(state *pb.State, delta DeltaBuild) *BaseState {
	files := make([]string, len(state.Entries))
	for i, ent := range state.Entries {
		files[i] = ent.Name
	}
	slices.Sort(files)
	run := preparedRunFromProto(state.GetBuildTargets().GetRun())
	if run != nil && !run.Delta.equal(delta) {
		// The run did not check every step that delta needs.
		run = nil
	}
	return &BaseState{
		files:       files,
		completed:   state.BuildTargets != nil,
		preparedRun: run,
	}
}

// Records reports whether the state of the base build records the file
// at the full path name.
func (b *BaseState) Records(name string) bool {
	_, found := slices.BinarySearch(b.files, cleanName(name))
	return found
}

// FilesIn returns the full paths of the files in the state of the base
// build that lie below dir, a full path.
func (b *BaseState) FilesIn(dir string) []string {
	prefix := cleanName(dir) + "/"
	start, _ := slices.BinarySearch(b.files, prefix)
	end := start
	for end < len(b.files) && strings.HasPrefix(b.files[end], prefix) {
		end++
	}
	return b.files[start:end]
}

// RecordsFilesIn reports whether the state of the base build records a
// file below dir, a full path.
func (b *BaseState) RecordsFilesIn(dir string) bool {
	prefix := cleanName(dir) + "/"
	i, _ := slices.BinarySearch(b.files, prefix)
	return i < len(b.files) && strings.HasPrefix(b.files[i], prefix)
}

// Completed reports whether the last run of the base build finished a
// build without error. The state of a failed, dry or prepare run has no
// build targets.
func (b *BaseState) Completed() bool {
	return b.completed
}

// PreparedRun returns the completed last run of the base build, and
// false when that run prepared no delta build or another one than the
// delta build that continues from the base build.
func (b *BaseState) PreparedRun() (PreparedRun, bool) {
	if b.preparedRun == nil {
		return PreparedRun{}, false
	}
	return *b.preparedRun, true
}

// mergeBaseState returns the state of a build that continues from base,
// the state of another build. The own state describes the files in
// outputDir, and base describes the rest. The merged state has no
// fsmonitor token, as base was not checked against it.
func mergeBaseState(own, base *pb.State, outputDir string) *pb.State {
	fromOwn := func(name string) bool {
		return InDir(name, outputDir)
	}
	entryName := func(ent *pb.Entry) string { return ent.Name }
	fileName := func(name string) string { return name }

	entries := pickStateItems(base.Entries, own.Entries, entryName, fromOwn)
	slices.SortFunc(entries, func(a, b *pb.Entry) int {
		return strings.Compare(a.Name, b.Name)
	})
	return &pb.State{
		Entries:        entries,
		BuildTargets:   own.BuildTargets,
		MissingOutputs: pickStateItems(base.MissingOutputs, own.MissingOutputs, fileName, fromOwn),
		MissingDigests: pickStateItems(base.MissingDigests, own.MissingDigests, fileName, fromOwn),
	}
}

// pickStateItems returns the items of own whose file fromOwn assigns
// to the own state, and the other items of base.
func pickStateItems[T any](base, own []T, fileOf func(T) string, fromOwn func(string) bool) []T {
	var items []T
	for _, item := range base {
		if !fromOwn(fileOf(item)) {
			items = append(items, item)
		}
	}
	for _, item := range own {
		if fromOwn(fileOf(item)) {
			items = append(items, item)
		}
	}
	return items
}

// InDir reports whether name is dir or lies below dir.
func InDir(name, dir string) bool {
	rel, err := filepath.Rel(dir, name)
	return err == nil && filepath.IsLocal(rel)
}

type entryStateType int

const (
	entryNoLocal entryStateType = iota
	entryBeforeLocal
	entryEqLocal
	entryAfterLocal
)

func (et entryStateType) String() string {
	switch et {
	case entryNoLocal:
		return "no-local"
	case entryBeforeLocal:
		return "entry-before-local"
	case entryEqLocal:
		return "entry-eq-local"
	case entryAfterLocal:
		return "entry-after-local"
	default:
		return fmt.Sprintf("entryStateType=%d", int(et))
	}
}

func toDigest(d *pb.Digest) digest.Digest {
	if d == nil {
		return digest.Digest{}
	}
	return digest.Digest{
		Hash:      d.Hash,
		SizeBytes: d.SizeBytes,
	}
}

func fromDigest(d digest.Digest) *pb.Digest {
	if d.IsZero() {
		return nil
	}
	return &pb.Digest{
		Hash:      d.Hash,
		SizeBytes: d.SizeBytes,
	}
}

// entryState is used to convert *pb.Entry,local disk to *entry.
type entryState struct {
	ent *pb.Entry      // file entry state at the last build.
	et  entryStateType // indicate mtime difference from local disk

	ftype string    // valid if "dir","symlink" or "file"
	e     entry     // file entry data
	dir   directory // used if ftype="dir"

	prevGenerated bool // if file is generated output of build step.
	tainted       bool // if file is generated, but modified locally.

	// check runs the check on first use of pendingEntries, or drops
	// the entry unchecked. stage is set once either is done.
	check sync.Once
	stage atomic.Pointer[checkStage]
}

// isGenerated reports whether es is a checked entry generated by a step.
func isGenerated(es *entryState) bool { return es.prevGenerated }

// isTainted reports whether es is a checked entry generated by a step
// and modified locally.
func isTainted(es *entryState) bool { return es.tainted }

// namesWhere returns the names of the entries that keep accepts.
func namesWhere(entries iter.Seq[*entryState], keep func(*entryState) bool) []string {
	var names []string
	for es := range entries {
		if keep(es) {
			names = append(names, es.ent.Name)
		}
	}
	return names
}

// initialEntryStates initializes file entries from *pb.State and local disk.
type initialEntryStates struct {
	alloc []entryState
	// dirs are the directories of the entries, set by updateFromDisk.
	// It is empty when every entry was checked by its full path.
	dirs *checkedDirs

	missingDigests []string // missing digests in *pb.State
	missingOutputs []string // missing outputs in *pb.State

	// interfaces to be used during initialization
	fsm         FileInfoer
	ignore      IgnoreFunc
	outputLocal OutputLocalFunc
	dataSource  DataSource
	osfs        *osfs.OSFS

	keepTainted bool

	// outputDir is the only directory to change files in, if set.
	outputDir string

	// checkOnFirstUse is set when each entry is checked when the build
	// first looks it up.
	checkOnFirstUse bool

	// counters
	neq         atomic.Int64
	nnew        atomic.Int64
	nnotexist   atomic.Int64
	nfail       atomic.Int64
	ninvalidate atomic.Int64

	dirty atomic.Bool
}

// prepare prepares alloc/missingDigests/missingOutputs from state.
func (ies *initialEntryStates) prepare(ctx context.Context, state *pb.State) {
	started := time.Now()
	ies.missingDigests = state.MissingDigests
	ies.missingOutputs = state.MissingOutputs
	ndirs := 0
	ies.alloc = make([]entryState, len(state.Entries))

	for i, ent := range state.Entries {
		s := &ies.alloc[i]
		ent.Name = entryName(ent)
		s.ent = ent
		if ies.ignore(ctx, ent.Name) {
			clog.Infof(ctx, "ignore %q", ent.Name)
			continue
		}

		if ent.Digest == nil && ent.Target == "" {
			// directory
			ndirs++
		}
	}
	clog.Infof(ctx, "initial entryState init %d (dirs=%d) %s", len(state.Entries), ndirs, time.Since(started))
}

// updateFromDisk updates file entries from *pb.State and local disk
// and returns previouslyGeneratedFiles and taintedFiles.
func (ies *initialEntryStates) updateFromDisk(ctx context.Context) ([]string, []string, error) {
	started := time.Now()
	check := ies.newDirCheck()
	ies.dirs = check.dirs
	checks := check.dirs.nameChecks(ies.alloc)
	workers, err := throughput.Run(ctx, "update from disk", len(checks), func(ctx context.Context, i int) error {
		return check.run(ctx, checks[i])
	})
	if err != nil {
		return nil, nil, err
	}
	clog.Infof(ctx, "update from disk %s: checks=%d dirs=%d, checked by full path after a failed open: dirs=%d entries=%d", time.Since(started), len(checks), len(check.dirs.list), check.lookup.fallbacks.dirs.Load(), check.lookup.fallbacks.names.Load())
	clog.Infof(ctx, "update from disk workers=%d", workers)
	return namesWhere(ies.entries(), isGenerated), namesWhere(ies.entries(), isTainted), nil

}

// entries returns the entries of the state.
func (ies *initialEntryStates) entries() iter.Seq[*entryState] {
	return func(yield func(*entryState) bool) {
		for i := range ies.alloc {
			if !yield(&ies.alloc[i]) {
				return
			}
		}
	}
}

// newDirCheck returns the check of the entries of the state, grouped
// by directory when fsm can check names relative to an open directory.
func (ies *initialEntryStates) newDirCheck() *dirCheck {
	c := &dirCheck{dirs: &checkedDirs{}, lookup: newDirLookup(ies.fsm), update: ies.updateEntry}
	if c.lookup.di != nil {
		c.dirs = groupByDir(ies.alloc)
	}
	return c
}

// updateEntry updates entry in es from *pb.Entry and fi and err, the
// result of lstat of the file on local disk.
func (ies *initialEntryStates) updateEntry(ctx context.Context, es *entryState, fi fs.FileInfo, err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		ies.initNotExist(ctx, es)
		return nil
	}
	if err != nil {
		ies.initErr(ctx, es, err)
		return nil
	}
	err = waitUntilModTime(ctx, es.ent.Name, fi.ModTime())
	if err != nil {
		return err
	}
	ies.initStateEntry(ctx, es, fi.ModTime())

	switch es.ftype {
	case "dir":
		if !ies.initDir(ctx, es, fi) {
			return nil
		}
	case "symlink":
		if !ies.initSymlink(ctx, es) {
			return nil
		}
	case "file":
		ies.initFile(ctx, es, fi)
	}
	return ies.handleModTime(ctx, es, fi)
}

// initNotExist initializes an entry for file that doesn't exist on local disk.
func (ies *initialEntryStates) initNotExist(ctx context.Context, es *entryState) {
	if log.V(1) {
		clog.Infof(ctx, "not exist %q", es.ent.Name)
	}
	if len(es.ent.CmdHash) == 0 {
		es.e.err = fs.ErrNotExist
		ies.nnotexist.Add(1)
		ies.dirty.Store(true)
		clog.Infof(ctx, "not exist with no cmd hash: %q", es.ent.Name)
		return
	}
	// recorded as output file, but missing on disk.
	if es.ent.Local || ies.outputLocal(ctx, es.ent.Name) {
		// command output file that is needed on the disk doesn't exist on the disk.
		// need to forget to trigger steps for the output. b/298523549
		es.e.err = fs.ErrNotExist
		ies.nnotexist.Add(1)
		ies.dirty.Store(true)
		clog.Warningf(ctx, "not exist output-needed file: %q", es.ent.Name)
		return
	}
	// remote generated file, build without bytes.
	ies.initStateEntry(ctx, es, time.Time{})
}

// initErr initializes an entry for file with err.
func (ies *initialEntryStates) initErr(ctx context.Context, es *entryState, err error) {
	es.e.err = err
	clog.Warningf(ctx, "failed to stat %q: %v", es.ent.Name, err)
	ies.nfail.Add(1)
	ies.dirty.Store(true)
}

// initStateEntry initializes es.{et,ftype,e} with ftime.
// if ftime is zero, it doesn't exist on local disk.
func (ies *initialEntryStates) initStateEntry(ctx context.Context, es *entryState, ftime time.Time) {
	lready := make(chan bool, 1)
	entTime := time.Unix(0, es.ent.Id.ModTime)
	switch {
	case ftime.IsZero():
		// local doesn't exist
		es.et = entryNoLocal
		lready <- true
	case entTime.Before(ftime):
		es.et = entryBeforeLocal
		close(lready)
	case entTime.Equal(ftime):
		es.et = entryEqLocal
		close(lready)
	case entTime.After(ftime):
		es.et = entryAfterLocal
		lready <- true
	}
	mode := fs.FileMode(0644)
	if es.ent.IsExecutable {
		mode |= 0111
	}
	var dir *directory
	var src digest.Source
	entDigest := toDigest(es.ent.Digest)
	if !entDigest.IsZero() {
		es.ftype = "file"
		// regular file
		if es.et == entryEqLocal {
			src = ies.osfs.FileSource(es.ent.Name, entDigest.SizeBytes)
		} else {
			// not the same as local, but digest is in state.
			// probably, eixsts in RBE side, or local cache.
			src = ies.dataSource.Source(ctx, entDigest, es.ent.Name)
		}
	} else if es.ent.Target != "" {
		es.ftype = "symlink"
		// symlink
		mode |= fs.ModeSymlink
	} else {
		es.ftype = "dir"
		// directory
		dir = &es.dir
		mode |= fs.ModeDir
	}
	updatedTime := time.Unix(0, es.ent.UpdatedTime)
	if updatedTime.Before(entTime) {
		updatedTime = entTime
	}
	es.e.lready = lready
	es.e.size = entDigest.SizeBytes
	es.e.mtime = entTime
	es.e.mode = mode
	es.e.updatedTime = updatedTime
	es.e.target = es.ent.Target
	es.e.src = src
	es.e.d = entDigest
	es.e.directory = dir

	es.e.cmdhash = es.ent.CmdHash
	es.e.edgehash = es.ent.EdgeHash
	es.e.action = toDigest(es.ent.Action)
	es.e.local = es.ent.Local

	es.prevGenerated = len(es.e.cmdhash) > 0
}

// initDir initializes es as dir.
func (ies *initialEntryStates) initDir(ctx context.Context, es *entryState, fi fs.FileInfo) bool {
	if !fi.IsDir() {
		es.ftype = ""
		clog.Warningf(ctx, "entry is dir, but local is not dir %q: mode=%s", es.ent.Name, fi.Mode())
		ies.nfail.Add(1)
		ies.dirty.Store(true)
		return false
	}
	if !es.prevGenerated { // len(es.e.cmdhash) == 0
		es.ftype = ""
		clog.Infof(ctx, "ignore dir %q: no cmd hash", es.ent.Name)
		return false
	}
	return true
}

// initSymlink initializes es as symlink.
func (ies *initialEntryStates) initSymlink(ctx context.Context, es *entryState) bool {
	t, err := ies.osfs.Readlink(ctx, es.ent.Name)
	if err != nil {
		es.ftype = ""
		clog.Warningf(ctx, "failed to readlink %q: %v", es.ent.Name, err)
		ies.nfail.Add(1)
		ies.dirty.Store(true)
		return false
	}
	if t != es.e.target {
		es.ftype = ""
		clog.Warningf(ctx, "invalidate symlink %q: target:%q->%q", es.ent.Name, es.e.target, t)
		ies.ninvalidate.Add(1)
		ies.dirty.Store(true)
		return false
	}
	// symlink matches, make entry equals local
	if es.et != entryEqLocal {
		if log.V(1) {
			clog.Warningf(ctx, "symlnk target match %q: state=%v->%v", es.ent.Name, es.et, entryEqLocal)
		}
		es.et = entryEqLocal
	}
	return true
}

// initFile initializes as a file.
func (ies *initialEntryStates) initFile(ctx context.Context, es *entryState, fi fs.FileInfo) {
	if es.prevGenerated && es.et != entryEqLocal && ies.reconcilesMtime() {
		// mtime differ for generated file?
		// check digest is the same and fix mtime if it matches.
		// don't reconcile for source (non-generated file),
		// as user may want to trigger build by touch.
		src := ies.osfs.FileSource(es.ent.Name, fi.Size())
		// localDigest reads the file, and each read blocks a thread.
		var data digest.Data
		err := runtimex.CallOnBlockingThread(ctx, func() error {
			var err error
			data, err = localDigest(ctx, src, es.ent.Name)
			return err
		})
		if err == nil && data.Digest() == es.e.d {
			es.et = entryEqLocal
			if !ies.mayChangeOnDisk(es.ent.Name) {
				clog.Infof(ctx, "use state mtime %q %v, mtime on disk %v", es.ent.Name, es.e.mtime, fi.ModTime())
				return
			}
			err = ies.osfs.Chtimes(ctx, es.ent.Name, time.Now(), es.e.mtime)
			clog.Infof(ctx, "reconcile mtime %q %v -> %v: %v", es.ent.Name, fi.ModTime(), es.e.mtime, err)
		} else {
			clog.Warningf(ctx, "failed to reconcile mtime %q digest %s(stat) != %s(local) err: %v", es.ent.Name, es.e.d, data.Digest(), err)
		}
	}
}

// reconcilesMtime reports whether the check compares the digest of a
// generated file whose mtime differs from the state. The full check
// stops once any entry is dirty. A check on first use decides each entry
// alone, so the result does not depend on which entries were checked
// before.
func (ies *initialEntryStates) reconcilesMtime() bool {
	return ies.checkOnFirstUse || !ies.dirty.Load()
}

// handleModTime handles modtime difference between *pb.Entry and fi (local disk).
func (ies *initialEntryStates) handleModTime(ctx context.Context, es *entryState, fi fs.FileInfo) error {
	switch es.et {
	case entryNoLocal:
		// it should not happen since we already checked it.
		return ies.handleNoLocal(ctx, es)

	case entryBeforeLocal:
		return ies.handleBeforeLocal(ctx, es, fi)
	case entryEqLocal:
		return ies.handleEqLocal(ctx, es)
	case entryAfterLocal:
		return ies.handleAfterLocal(ctx, es, fi)
	}
	return fmt.Errorf("invalid entryStateType: %s", es.et)
}

// handleNoLocal handles for entryNoLocal.
func (ies *initialEntryStates) handleNoLocal(ctx context.Context, es *entryState) error {
	ies.initNotExist(ctx, es)
	return nil
}

// handleBeforeLocal handles for entryBeforeLocal.
// i.e. *pb.Entry is older than local disk. local disk may be modified since last build.
func (ies *initialEntryStates) handleBeforeLocal(ctx context.Context, es *entryState, fi fs.FileInfo) error {
	ies.ninvalidate.Add(1)
	ies.dirty.Store(true)
	if !es.prevGenerated || !ies.keepTainted {
		es.ftype = ""
		clog.Warningf(ctx, "invalidate %s %q: state:%s disk:%s", es.ftype, es.ent.Name, es.e.mtime, fi.ModTime())
		return nil
	}
	es.tainted = true
	clog.Warningf(ctx, "keep tainted %s %q: state:%s disk:%s", es.ftype, es.ent.Name, es.e.mtime, fi.ModTime())
	// keep this entry to preserve cmdhash
	// but use mtime of actual file.
	es.e.mtime = fi.ModTime()
	return nil
}

// handleEqLocal handles for entryEqLocal.
// i.e. *pb.Entry matches with local disk. no modification since last build.
func (ies *initialEntryStates) handleEqLocal(ctx context.Context, es *entryState) error {
	ies.neq.Add(1)
	if log.V(1) {
		clog.Infof(ctx, "equal local %s %q: %s", es.ftype, es.ent.Name, es.e.mtime)
	}
	return nil
}

// handleAfterLocal handles for entryAfterLocal.
// i.e. *pb.Entry is newer than local disk.
func (ies *initialEntryStates) handleAfterLocal(ctx context.Context, es *entryState, fi fs.FileInfo) error {
	ies.nnew.Add(1)
	ies.dirty.Store(true)
	if !es.prevGenerated {
		es.ftype = ""
		clog.Warningf(ctx, "old local source %s %q: state:%s disk:%s", es.ftype, es.ent.Name, es.e.mtime, fi.ModTime())
		return nil
	}
	isOutputLocal := ies.outputLocal(ctx, es.ent.Name)
	clog.Infof(ctx, "old local %s %q: state:%s disk:%s cmdhash:%s outputLocal:%t", es.ftype, es.ent.Name, es.e.mtime, fi.ModTime(), base64.StdEncoding.EncodeToString(es.e.cmdhash), isOutputLocal)
	if isOutputLocal {
		// output file that is needed on the disk is stale.
		// need to forget to trigger steps for the output. b/418221857
		es.ftype = ""
		ies.ninvalidate.Add(1)
		return nil
	}
	if ies.checkOnFirstUse || !ies.mayChangeOnDisk(es.ent.Name) {
		// A stale local file is still on disk, so the entry is dropped.
		// A check on first use runs during the build, so it does not
		// delete a file that a running step may read.
		es.ftype = ""
		ies.ninvalidate.Add(1)
		return nil
	}
	// local file would be stale.
	// TODO: flush instead of removing local?
	err := ies.osfs.Remove(ctx, es.ent.Name)
	if err != nil {
		clog.Warningf(ctx, "failed to remove stale old local file %q: %v", es.ent.Name, err)
		es.ftype = ""
		ies.ninvalidate.Add(1)
		return nil
	}
	// keep remote entry
	return nil
}

// mayChangeOnDisk reports whether setting the state may change the file
// name on the disk.
func (ies *initialEntryStates) mayChangeOnDisk(name string) bool {
	return ies.outputDir == "" || InDir(name, ies.outputDir)
}

// clean reports whether state is clean or not.
func (ies *initialEntryStates) clean() bool {
	// missing outputs just makes dirty, but no need to set it in hfs.missingOutputs b/374179435
	return ies.nnew.Load() == 0 && ies.nnotexist.Load() == 0 && ies.nfail.Load() == 0 && ies.ninvalidate.Load() == 0 && len(ies.missingOutputs) == 0 && len(ies.missingDigests) == 0
}

// storeDirs stores dir entries and the plain directories found by the
// check in hfs, one level of the tree at a time. A directory is then in
// hfs before anything in it is stored, so storing finds the directory
// in memory instead of looking it up on the disk.
func (ies *initialEntryStates) storeDirs(ctx context.Context, hfs *HashFS) error {
	var levels dirLevels
	for i := range ies.alloc {
		es := &ies.alloc[i]
		if es.ftype == "dir" {
			levels.add(storedDir{name: es.ent.Name, store: func(ctx context.Context) error {
				_, err := hfs.directory.store(ctx, es.ent.Name, &es.e)
				return err
			}})
		}
	}
	for _, d := range ies.dirs.plainDirs(ies.alloc) {
		levels.add(storedDir{name: d.name, store: func(ctx context.Context) error {
			return hfs.directory.storePlainDir(ctx, d.name, d.info)
		}})
	}
	for _, level := range levels {
		eg, gctx := errgroup.WithContext(ctx)
		eg.SetLimit(runtimex.NumCPU())
		for _, d := range level {
			eg.Go(func() error {
				err := d.store(gctx)
				if err != nil {
					return fmt.Errorf("failed to store dir %q: %w", d.name, err)
				}
				return nil
			})
		}
		if err := eg.Wait(); err != nil {
			return err
		}
	}
	return nil
}

// storeNonDirs stores non-dir entries (files, symlinks) in hfs.
func (ies *initialEntryStates) storeNonDirs(ctx context.Context, hfs *HashFS) error {
	eg, ctx := errgroup.WithContext(ctx)
	eg.SetLimit(runtimex.NumCPU())
	for i := range ies.alloc {
		es := &ies.alloc[i]
		switch es.ftype {
		case "symlink", "file":
			eg.Go(func() error {
				_, err := hfs.directory.store(ctx, es.ent.Name, &es.e)
				if err != nil {
					return fmt.Errorf("failed to store %s %q: %w", es.ftype, es.ent.Name, err)
				}
				return nil
			})
		}
	}
	return eg.Wait()
}

// triggerDigestCalculation triggers digest calculation for missing digest files.
func (ies *initialEntryStates) triggerDigestCalculation(ctx context.Context, hfs *HashFS) {
	start := time.Now()
	for _, fname := range ies.missingDigests {
		hfs.Stat(ctx, "", fname) // access and trigger lazy digest calculation
	}
	clog.Infof(ctx, "set missing_digests=%d: %s", len(ies.missingDigests), time.Since(start))
}

// info returns info of the entryStates initialization.
func (ies *initialEntryStates) info() string {
	return fmt.Sprintf("eq:%d new:%d not-exist:%d fail:%d invalidate:%d missingOutputs:%d missingDigests:%d",
		ies.neq.Load(),
		ies.nnew.Load(),
		ies.nnotexist.Load(),
		ies.nfail.Load(),
		ies.ninvalidate.Load(),
		len(ies.missingOutputs),
		len(ies.missingDigests))
}

// withoutTargets returns state without its build targets.
func withoutTargets(state *pb.State) *pb.State {
	return &pb.State{
		Entries:        state.Entries,
		LastChecked:    state.LastChecked,
		MissingOutputs: state.MissingOutputs,
		MissingDigests: state.MissingDigests,
	}
}

// keptState returns loaded with only the entries that the check kept.
// When the check dropped entries, it has no build targets, so a run
// that stops after the check is not taken for a finished build.
func (ies *initialEntryStates) keptState(loaded *pb.State) *pb.State {
	kept := withoutTargets(loaded)
	kept.Entries = make([]*pb.Entry, 0, len(loaded.Entries))
	for i := range ies.alloc {
		if es := &ies.alloc[i]; es.ftype != "" {
			kept.Entries = append(kept.Entries, es.ent)
		}
	}
	if len(kept.Entries) == len(loaded.Entries) {
		kept.BuildTargets = loaded.BuildTargets
	}
	return kept
}

// SetState sets states to the HashFS.
func (hfs *HashFS) SetState(ctx context.Context, state *pb.State) error {
	return hfs.setState(ctx, state, nil)
}

// setState sets states to the HashFS. Once the entries are set, afterSet
// gets the state that matches them: the state of the kept entries after
// the check of the disk, or every loaded entry without build targets
// when entries are checked on first use. After the check, it runs in the
// background at the same time as store, and both end before WaitReady
// returns.
func (hfs *HashFS) setState(ctx context.Context, state *pb.State, afterSet func(context.Context, *pb.State)) error {
	start := time.Now()

	octx := ctx // preserve original ctx
	logw := hfs.opt.SetStateLogger
	if logw != nil {
		// not show this for `siso fs state`, but for e2etest
		if logw != os.Stdout {
			fmt.Fprintf(logw, "hashfs.SetState\n")
			defer fmt.Fprintf(logw, "hashfs.SetState done\n")
		}
		ctx = clog.NewContext(ctx, clog.FromContext(ctx).WithWriter(logw))
	}

	if state.BuildTargets != nil {
		hfs.buildTargets = make([]string, len(state.BuildTargets.Targets))
		copy(hfs.buildTargets, state.BuildTargets.Targets)
		clog.Infof(ctx, "build targets=%q", hfs.buildTargets)
	} else {
		hfs.buildTargets = nil
		clog.Infof(ctx, "no build targets")
	}
	hfs.preparedRun = preparedRunFromProto(state.GetBuildTargets().GetRun())
	var fsm FileInfoer = hfs.diskInfoer()
	if hfs.opt.FSMonitor != nil && state.LastChecked != "" {
		f, err := hfs.opt.FSMonitor.Scan(ctx, state.LastChecked)
		if err != nil {
			clog.Warningf(ctx, "failed to fsmonitor scan %q: %v", state.LastChecked, err)
		} else {
			clog.Infof(ctx, "use fsmonitor scan %q", state.LastChecked)
			if logw != nil {
				fmt.Fprintf(logw, "use fsmonitor scan %q\n", state.LastChecked)
			}
			fsm = f
		}
	}
	initial := new(initialEntryStates)
	initial.fsm = fsm
	initial.ignore = hfs.opt.Ignore
	initial.outputLocal = hfs.opt.OutputLocal
	initial.dataSource = hfs.opt.DataSource
	initial.osfs = hfs.OS
	initial.keepTainted = hfs.opt.KeepTainted
	initial.outputDir = hfs.opt.OutputDir
	initial.checkOnFirstUse = hfs.checksOnFirstUse()

	initial.prepare(ctx, state)
	if initial.checkOnFirstUse {
		hfs.indexState(octx, initial, state, afterSet)
		clog.Infof(ctx, "load state done, check on first use: entries:%d %s", len(initial.alloc), time.Since(start))
		return nil
	}

	var err error
	hfs.previouslyGeneratedFiles, hfs.taintedFiles, err = initial.updateFromDisk(ctx)
	if err != nil {
		clog.Warningf(ctx, "failed in SetState updateFromDisk: %v", err)
		return err
	}

	hfs.setStateCh = make(chan error, 1)

	clean := initial.clean()
	hfs.clean.Store(clean)
	// store in background.
	go func() {
		ctx := octx // use ctx without logw.
		defer close(hfs.setStateCh)
		var checked sync.WaitGroup
		if afterSet != nil {
			checked.Go(func() { afterSet(ctx, initial.keptState(state)) })
		}
		err := hfs.store(ctx, initial, state, start)
		checked.Wait()
		hfs.setStateCh <- err
	}()
	clog.Infof(ctx, "load state done: %s tainted:%d prevGenerated:%d %s", initial.info(), len(hfs.taintedFiles), len(hfs.previouslyGeneratedFiles), time.Since(start))
	return nil
}

// checksOnFirstUse reports whether setState leaves the check of each
// entry to the first lookup. -fs_keep_tainted needs the tainted files
// before the first step. The scan of the file monitor and its clock
// token belong to the check of every entry.
func (hfs *HashFS) checksOnFirstUse() bool {
	return hfs.opt.CheckOnFirstUse && !hfs.opt.KeepTainted && hfs.opt.FSMonitor == nil
}

// indexState makes the root directory check each entry of initial when
// the build first looks it up.
func (hfs *HashFS) indexState(ctx context.Context, initial *initialEntryStates, state *pb.State, afterSet func(context.Context, *pb.State)) {
	hfs.previouslyGeneratedFiles = nil
	hfs.taintedFiles = nil
	hfs.pending = newPendingEntries(initial, hfs)
	hfs.directory.beforeAccess = hfs.pending.ensure
	// Only the missing outputs and digests count until the first check.
	hfs.clean.Store(initial.clean())
	hfs.loaded.Store(true)
	if !hfs.opt.DeferDigest {
		go initial.triggerDigestCalculation(ctx, hfs)
	}
	if afterSet != nil {
		// Without build targets, a run that stops before Close is not
		// taken for a finished build.
		go afterSet(ctx, withoutTargets(state))
	}
}

// store stores the entries that the check kept in hfs.
func (hfs *HashFS) store(ctx context.Context, initial *initialEntryStates, state *pb.State, start time.Time) error {
	// name is sorted in state.Entries.

	// store dir early.
	// otherwise, flaky confirm no-op failure
	// for step that outputs dir and dir/file.
	// i.e. if dir/file is stored before dir,
	// dir/file's cmdhash etc will be lost.
	err := initial.storeDirs(ctx, hfs)
	if err != nil {
		hfs.clean.Store(false)
		return err
	}
	err = initial.storeNonDirs(ctx, hfs)
	if err != nil {
		hfs.clean.Store(false)
		return err
	}
	hfs.loaded.Store(true)
	clog.Infof(ctx, "set state done: clean:%t loaded:true: %s", hfs.clean.Load(), time.Since(start))
	if hfs.opt.DeferDigest {
		clog.Infof(ctx, "deferred stat missing_digests=%d", len(state.MissingDigests))
	} else {
		initial.triggerDigestCalculation(ctx, hfs)
	}
	return nil
}

func saveFile(ctx context.Context, data []byte, opts Option) (retErr error) {
	compressThreads := opts.CompressThreads
	if compressThreads == 0 {
		compressThreads = defaultCompressThreads
	}

	f, err := osfs.CreateReplacement(opts.StateFile)
	if err != nil {
		return err
	}
	defer func() {
		retErr = errors.Join(retErr, f.Discard())
	}()
	clog.Infof(ctx, "save fs_state in temp %s", f.Name())
	var w io.WriteCloser
	if opts.CompressZstd {
		clog.Infof(ctx, "using zstd compression (level %d)", opts.CompressLevel)
		opts := []zstd.EOption{
			zstd.WithEncoderCRC(true),
			zstd.WithEncoderConcurrency(compressThreads),
			zstd.WithEncoderLevel(zstd.EncoderLevelFromZstd(opts.CompressLevel)),
			zstd.WithZeroFrames(true),
		}
		w, err = zstd.NewWriter(f, opts...)
	} else {
		clog.Infof(ctx, "using gzip compression (level %d)", opts.CompressLevel)
		if opts.GzipUsesBgzf {
			clog.Infof(ctx, "using bgzf for faster gzip compression (threads=%d)", compressThreads)
			w, err = bgzf.NewWriterLevel(f, opts.CompressLevel, compressThreads)
		} else {
			w, err = gzip.NewWriterLevel(f, opts.CompressLevel)
		}
	}
	if err != nil {
		return err
	}
	if _, err := w.Write(data); err != nil {
		return err
	}
	err = w.Close()
	if err != nil {
		return err
	}
	// save old state in *.0
	ofname := opts.StateFile + ".0"
	if err := os.Remove(ofname); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := os.Rename(opts.StateFile, ofname); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	err = f.Replace()
	clog.Infof(ctx, "replace %s: %v", opts.StateFile, err)
	return err
}

// Save persists state in fname.
func Save(ctx context.Context, state *pb.State, opts Option) error {
	defer func() {
		r := recover()
		if r == nil {
			return
		}
		// state is broken?? panic in proto.Marshal b/323265794
		// use glog, not cloud logging
		// because siso terminates before cloud logging entries
		// are uploaded.
		log.Errorf("state: %d entries", len(state.Entries))
		for i, ent := range state.Entries {
			err := func(ent *pb.Entry) (err error) {
				defer func() {
					r := recover()
					if r != nil {
						err = fmt.Errorf("panic in marshal: %v", r)
					}
				}()
				_, err = proto.Marshal(ent)
				return err
			}(ent)
			log.Errorf("entries[%d] = %v: %v", i, ent, err)
		}
		log.Flush()
		panic(r)
	}()
	start := time.Now()
	b, err := proto.Marshal(state)
	if err != nil {
		return err
	}
	durMarshal := time.Since(start)

	start = time.Now()
	err = saveFile(ctx, b, opts)
	if err != nil {
		return err
	}
	durSave := time.Since(start)

	clog.Infof(ctx, "Save fs state to %s: marshal %s + compress/save %s = total %s", opts.StateFile, durMarshal, durSave, durMarshal+durSave)

	// Journal data are already included in state.
	// Remove journal file as it is not needed to reconcile in next build.
	err = os.Remove(opts.StateFile + ".journal")
	if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// State returns a State of the HashFS.
func (hfs *HashFS) State(ctx context.Context) *pb.State {
	started := time.Now()
	state := &pb.State{}
	// Taken before the walk, so an entry checked during the walk is
	// found by the walk or saved as loaded.
	unchecked := hfs.pending.unchecked()
	type d struct {
		name string
		dir  *directory
	}
	var dirs []d
	dirs = append(dirs, d{name: "/", dir: hfs.directory})
	for len(dirs) > 0 {
		dir := dirs[0]
		dirs = dirs[1:]
		var names []string
		if log.V(1) {
			clog.Infof(ctx, "state dir=%s dirs=%d", dir.name, len(dirs))
		}
		// TODO(b/254182269): need mutex here?
		dir.dir.m.Range(func(k, _ any) bool {
			name := makeFullpath(dir.name, k.(string))
			names = append(names, name)
			return true
		})
		sort.Strings(names)
		if log.V(1) {
			clog.Infof(ctx, "state dir=%s -> %q", dir.name, names)
		}
		for _, name := range names {
			v, ok := dir.dir.m.Load(filepath.Base(name))
			if !ok {
				if dir.name == "/" && name == "/" {
					continue
				}
				clog.Errorf(ctx, "dir:%s name:%s entries:%v", dir.name, name, dir.dir)
				continue
			}
			e := v.(*entry)
			if e.err != nil {
				if bool(log.V(1)) || !errors.Is(e.err, fs.ErrNotExist) {
					clog.Infof(ctx, "ignore %s: err:%v", name, e.err)
				}
				continue
			}
			if runtime.GOOS == "windows" {
				name = strings.TrimPrefix(name, "/")
				if len(name) == 2 && name[1] == ':' {
					name += `/`
				}
			}
			if e.directory != nil {
				// TODO(b/253541407): record mtime for other directory?
				dirs = append(dirs, d{name: name, dir: e.directory})
			}
			if e.mtime.IsZero() {
				if len(e.cmdhash) > 0 {
					clog.Warningf(ctx, "wrong entry for %s: mtime is zero, but cmdhash set %s", name, e.cmdhash)
				} else if log.V(1) {
					clog.Infof(ctx, "ignore %s: no mtime", name)
				}
				continue
			}
			// need to record the entry for incremental build
			ed := e.digest()
			if e.directory == nil && !e.isSymlink() && ed.IsZero() {
				// digest is not calculated yet?
				if e.src == nil {
					clog.Warningf(ctx, "wrong entry for %s?", name)
					state.MissingDigests = append(state.MissingDigests, name)
				} else if len(e.cmdhash) > 0 {
					clog.Warningf(ctx, "need to calculate digest for %s: cmdhash=%v", name, e.cmdhash)
					err := e.compute(ctx, name)
					if err != nil {
						clog.Warningf(ctx, "failed to calculate digest for %s: %v", name, err)
						state.MissingDigests = append(state.MissingDigests, name)
					} else {
						ed = e.digest()
						if ed.IsZero() {
							// e.compute failed to calculate digest?
							clog.Warningf(ctx, "compute returned nil-error, but failed to calculate digest for %s?", name)
							state.MissingDigests = append(state.MissingDigests, name)
						}
					}
				} else {
					if log.V(1) {
						clog.Warningf(ctx, "digest is unknown %s", name)
					}
					state.MissingDigests = append(state.MissingDigests, name)
				}
			}
			if !ed.IsZero() || e.isSymlink() || (e.directory == nil && len(e.cmdhash) > 0) {
				e.mu.RLock()
				state.Entries = append(state.Entries, &pb.Entry{
					Id: &pb.FileID{
						ModTime: e.mtime.UnixNano(),
					},
					Name:         name,
					Digest:       fromDigest(e.d),
					IsExecutable: isExecutableMode(e.mode),
					Target:       e.target,
					CmdHash:      e.cmdhash,
					EdgeHash:     e.edgehash,
					Action:       fromDigest(e.action),
					Local:        e.local,
					UpdatedTime:  e.updatedTime.UnixNano(),
				})
				e.mu.RUnlock()
			} else if e.directory != nil && len(e.cmdhash) > 0 {
				// preserve dir for cmdhash
				e.mu.RLock()
				state.Entries = append(state.Entries, &pb.Entry{
					Id: &pb.FileID{
						ModTime: e.mtime.UnixNano(),
					},
					Name:        name,
					CmdHash:     e.cmdhash,
					EdgeHash:    e.edgehash,
					Action:      fromDigest(e.action),
					Local:       e.local,
					UpdatedTime: e.updatedTime.UnixNano(),
				})
				e.mu.RUnlock()
			} else if len(e.cmdhash) > 0 {
				clog.Warningf(ctx, "wrong entry for %s: cmdhash is set, but no digest?", name)
			}
		}
	}
	state.Entries = appendUnchecked(state.Entries, unchecked)
	if hfs.opt.FSMonitor != nil {
		token, err := hfs.opt.FSMonitor.ClockToken(ctx)
		if err != nil {
			clog.Warningf(ctx, "failed to get fsmonitor token: %v", err)
		} else {
			clog.Infof(ctx, "fsmonitor last checked = %q", token)
			state.LastChecked = token
		}
	}
	if hfs.buildTargets != nil {
		state.BuildTargets = &pb.BuildTargets{
			Targets: hfs.buildTargets,
			Run:     hfs.preparedRun.proto(),
		}
	}
	hfs.missingOutputs.Range(func(key, value any) bool {
		if fname, ok := key.(string); ok {
			state.MissingOutputs = append(state.MissingOutputs, fname)
		}
		return true
	})
	clog.Infof(ctx, "state %d entries token:%q buildTargets:%v: missingOutputs:%d missingDigests:%d %s", len(state.Entries), state.LastChecked, state.BuildTargets, len(state.MissingOutputs), len(state.MissingDigests), time.Since(started))
	return state
}

func StateMap(s *pb.State) map[string]*pb.Entry {
	m := make(map[string]*pb.Entry)
	for _, e := range s.Entries {
		m[e.Name] = e
	}
	return m
}

func loadJournal(ctx context.Context, fname string, state *pb.State) bool {
	started := time.Now()
	b, err := os.ReadFile(fname)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			clog.Infof(ctx, "no fs state journal: %v", err)
		} else {
			clog.Warningf(ctx, "Failed to load journal: %v", err)
		}
		return false
	}
	var cnt int
	var broken bool
	m := StateMap(state)
	dec := json.NewDecoder(bytes.NewReader(b))
	for dec.More() {
		ent := &pb.Entry{}
		err := dec.Decode(&ent)
		if err != nil {
			clog.Warningf(ctx, "Failed to decode journal: %v", err)
			broken = true
			break
		}
		// A journal written by an older siso contains absolute paths as
		// Ninja wrote them, with a double slash.
		ent.Name = cleanName(ent.Name)
		m[ent.Name] = ent
		if log.V(1) {
			clog.Infof(ctx, "from journal %s", ent.Name)
		}
		cnt++
	}
	if cnt == 0 {
		return false
	}
	var keys []string
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	state.Entries = make([]*pb.Entry, 0, len(keys))
	for _, k := range keys {
		state.Entries = append(state.Entries, m[k])
	}
	clog.Infof(ctx, "reconcile from journal %d entries (broken=%t) in %s", cnt, broken, time.Since(started))
	return true
}

func (hfs *HashFS) journalEntry(ctx context.Context, fname string, e *entry) {
	// If there are any tainted files, don't journal the entry.
	// This is because trainted files may have been modified by the user,
	// i.e. not by generated by the build from the source,
	// and we don't want to overwrite their changes with the state from
	// the journal.
	if len(hfs.taintedFiles) > 0 {
		return
	}
	if e.digest().IsZero() {
		hfs.digester.compute(ctx, fname, e)
	}
	e.mu.Lock()
	ent := &pb.Entry{
		Id: &pb.FileID{
			ModTime: e.mtime.UnixNano(),
		},
		Name:         fname,
		Digest:       fromDigest(e.d),
		IsExecutable: isExecutableMode(e.mode),
		Target:       e.target,
		CmdHash:      e.cmdhash,
		EdgeHash:     e.edgehash,
		Action:       fromDigest(e.action),
		Local:        e.local,
		UpdatedTime:  e.updatedTime.UnixNano(),
	}
	e.mu.Unlock()
	err := JournalEntry(&hfs.journal, ent)
	if err != nil {
		clog.Warningf(ctx, "Failed to write journal entry %s: %v", fname, err)
	}
}

type journalWriter struct {
	// opened is closed by open. Write waits for it, so no entry is lost
	// before the journal is open. It is nil without a journal.
	opened chan struct{}

	mu sync.Mutex
	w  io.WriteCloser
	n  int
}

// open starts a new journal in fname, in place of the journal of an
// earlier run.
func (w *journalWriter) open(ctx context.Context, fname string) {
	defer close(w.opened)
	err := os.Remove(fname)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		clog.Warningf(ctx, "Failed to remove journal: %v", err)
	}
	f, err := os.Create(fname)
	if err != nil {
		clog.Warningf(ctx, "Failed to create fs state journal: %v", err)
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.w = f
}

func (w *journalWriter) Write(buf []byte) (int, error) {
	if w.opened != nil {
		<-w.opened
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.w == nil {
		return len(buf), nil
	}
	w.n++
	return w.w.Write(buf)
}

func (w *journalWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.w == nil {
		return nil
	}
	err := w.w.Close()
	w.w = nil
	return err
}

// JournalEntry writes ent in to journal writer w.
func JournalEntry(w io.Writer, ent *pb.Entry) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	err := enc.Encode(ent)
	if err != nil {
		return err
	}
	_, err = w.Write(buf.Bytes())
	return err
}
