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
	"time"

	"go.chromium.org/build/siso/o11y/clog"
)

// copyFiles copies the files and directories in d.copies to their places
// in the delta dir and records what it wrote for afterSteps. It first
// creates the directories, one after the other and parents first, each
// empty and with the mode of its directory in the base dir, then copies
// the files, as many at a time as forEachStat allows. A copy has the mode
// and the modification time of its file, and the copy of a symlink is a
// symlink. A path with no file of the base build, such as a temporary
// file that a step writes next to its output, is not copied. Before it
// copies, it clears the place of each directory that it copies as a
// whole.
func (d *deltaRun) copyFiles(ctx context.Context) error {
	started := time.Now()
	for _, dir := range d.wholeDirsIn(d.copies) {
		err := d.clearDeltaPlace(dir)
		if err != nil {
			return err
		}
	}
	infos, err := d.statCopies()
	if err != nil {
		return err
	}
	dirs, err := d.copyDirs(infos)
	d.createdDirs = append(d.createdDirs, dirs...)
	if err != nil {
		return fmt.Errorf("could not create directories of the base build in the delta dir: %w", err)
	}
	written := make([][]fileStamp, len(d.copies))
	created := make([][]createdDir, len(d.copies))
	errs := make([]error, len(d.copies))
	forEachStat(len(d.copies), func(i int) {
		fi := infos[i]
		if fi == nil || fi.IsDir() {
			return
		}
		src := absFromExecRoot(d.path.ExecRoot, d.copies[i])
		dst := absFromExecRoot(d.path.ExecRoot, d.relocation.inDeltaDir(d.copies[i]))
		created[i], errs[i] = copyEntry(src, dst, fi)
		if errs[i] == nil {
			written[i] = []fileStamp{stampFile(dst)}
		}
	})
	d.copiedFiles = slices.Concat(written...)
	d.createdDirs = append(d.createdDirs, slices.Concat(created...)...)
	err = errors.Join(errs...)
	if err != nil {
		return fmt.Errorf("could not copy files of the base build to the delta dir: %w", err)
	}
	clog.Infof(ctx, "copied %d files of the base build in %s", len(d.copiedFiles), time.Since(started))
	return nil
}

// statCopies returns the infos of the files in d.copies, by the same
// indexes, as many at a time as forEachStat allows. The info of a path
// with no file of the base build is nil.
func (d *deltaRun) statCopies() ([]fs.FileInfo, error) {
	infos := make([]fs.FileInfo, len(d.copies))
	errs := make([]error, len(d.copies))
	forEachStat(len(d.copies), func(i int) {
		src := absFromExecRoot(d.path.ExecRoot, d.copies[i])
		fi, err := os.Lstat(src)
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			errs[i] = fmt.Errorf("could not stat %s: %w", src, err)
		default:
			infos[i] = fi
		}
	})
	return infos, errors.Join(errs...)
}

// copyDirs creates the directories among d.copies, described by infos, at
// their places in the delta dir, parents first, and returns the
// directories that it created, also the ones above them.
func (d *deltaRun) copyDirs(infos []fs.FileInfo) ([]createdDir, error) {
	type dirCopy struct {
		dst string
		fi  fs.FileInfo
	}
	var dirs []dirCopy
	for i, fi := range infos {
		if fi != nil && fi.IsDir() {
			dirs = append(dirs, dirCopy{dst: absFromExecRoot(d.path.ExecRoot, d.relocation.inDeltaDir(d.copies[i])), fi: fi})
		}
	}
	// A directory sorts before the paths below it, as its path is their
	// prefix.
	slices.SortFunc(dirs, func(a, b dirCopy) int { return strings.Compare(a.dst, b.dst) })
	var created []createdDir
	for _, dir := range dirs {
		dirCreated, err := copyDir(dir.dst, dir.fi)
		created = append(created, dirCreated...)
		if err != nil {
			return created, err
		}
	}
	return created, nil
}

// clearDeltaPlace deletes everything at the place of dir in the delta
// dir that no step in the delta writes, where dir is a directory that the
// delta build copies as a whole. So a copy left by an earlier delta build
// that stopped before it deleted its copies does not add a file that the
// directory in the base dir no longer has.
func (d *deltaRun) clearDeltaPlace(dir string) error {
	place := absFromExecRoot(d.path.ExecRoot, d.relocation.inDeltaDir(dir))
	err := filepath.WalkDir(place, func(name string, entry fs.DirEntry, err error) error {
		switch {
		case name == place && errors.Is(err, fs.ErrNotExist):
			return fs.SkipAll
		case err != nil:
			return err
		}
		fname := dir + filepath.ToSlash(strings.TrimPrefix(name, place))
		switch {
		case d.writtenByDelta(fname):
			return skipDirEntry(entry)
		case d.relocation.dirs[fname]:
			return nil
		}
		err = os.RemoveAll(name)
		if err != nil {
			return err
		}
		return skipDirEntry(entry)
	})
	if err != nil {
		return fmt.Errorf("could not clear the place of %s in the delta dir before copying the directory as a whole: %w", dir, err)
	}
	return nil
}

// skipDirEntry returns fs.SkipDir for a directory in a walk, so the walk
// leaves out what is below it, and nil for every other entry.
func skipDirEntry(entry fs.DirEntry) error {
	if entry.IsDir() {
		return fs.SkipDir
	}
	return nil
}

// copyEntry makes dst a copy of src, a file or a symlink described by fi,
// and returns the directories that it created above dst.
func copyEntry(src, dst string, fi fs.FileInfo) ([]createdDir, error) {
	created, err := prepareDestination(dst)
	if err != nil {
		return created, err
	}
	switch {
	case fi.Mode()&fs.ModeSymlink != 0:
		return created, copySymlink(src, dst)
	case fi.Mode().IsRegular():
		return created, copyFile(src, dst)
	}
	return created, fmt.Errorf("could not copy %s of type %s", src, fi.Mode().Type())
}

// copyDir creates dst as an empty directory with the mode in fi, such as a
// mount point created empty by a step, in place of a file or a symlink at
// dst, and returns the directories that it created. A directory at dst is
// left as it is, as each file below dst is copied on its own.
func copyDir(dst string, fi fs.FileInfo) ([]createdDir, error) {
	existing, err := os.Lstat(dst)
	switch {
	case err == nil && existing.IsDir():
		return nil, nil
	case err == nil:
		err = os.Remove(dst)
		if err != nil {
			return nil, fmt.Errorf("could not delete %s to create a directory there: %w", dst, err)
		}
	case !errors.Is(err, fs.ErrNotExist):
		return nil, fmt.Errorf("could not stat %s: %w", dst, err)
	}
	created, err := createDirs(dst)
	if err != nil {
		return created, err
	}
	// os.Mkdir applies the umask and leaves out the setgid and sticky
	// bits.
	err = os.Chmod(dst, fi.Mode()&(fs.ModePerm|fs.ModeSetgid|fs.ModeSticky))
	if err != nil {
		return created, fmt.Errorf("could not set the mode of %s: %w", dst, err)
	}
	return created, nil
}

// prepareDestination deletes what is at dst and creates the directories
// above it, and returns the directories that it created.
func prepareDestination(dst string) ([]createdDir, error) {
	err := os.RemoveAll(dst)
	if err != nil {
		return nil, fmt.Errorf("could not delete %s: %w", dst, err)
	}
	return createDirs(filepath.Dir(dst))
}

// createdDir is a directory created in the delta dir, with its info right
// after it was created.
type createdDir struct {
	name string
	info fs.FileInfo
}

// createDirs creates dir and the missing directories above it with mode
// 0755 before the umask, as os.MkdirAll does, and returns the directories
// that it created, parents first, also when it fails. Of copies that
// create the same directory at the same time, one returns it.
func createDirs(dir string) ([]createdDir, error) {
	var missing []string
	for name := dir; ; name = filepath.Dir(name) {
		fi, err := os.Stat(name)
		if err == nil {
			if !fi.IsDir() {
				return nil, fmt.Errorf("could not create the directory %s, as %s is a file", dir, name)
			}
			break
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("could not stat %s: %w", name, err)
		}
		missing = append(missing, name)
	}
	var created []createdDir
	for _, name := range slices.Backward(missing) {
		err := os.Mkdir(name, 0755)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return created, fmt.Errorf("could not create the directory %s: %w", name, err)
		}
		info, err := os.Lstat(name)
		if err != nil {
			return created, fmt.Errorf("could not stat %s: %w", name, err)
		}
		created = append(created, createdDir{name: name, info: info})
	}
	return created, nil
}

// copySymlink makes dst a symlink with the target of src.
func copySymlink(src, dst string) error {
	target, err := os.Readlink(src)
	if err != nil {
		return fmt.Errorf("could not read the symlink %s: %w", src, err)
	}
	err = os.Symlink(target, dst)
	if err != nil {
		return fmt.Errorf("could not create the symlink %s: %w", dst, err)
	}
	return nil
}

// copyFile makes dst a copy of src with the same mode and modification
// time.
func copyFile(src, dst string) error {
	r, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("could not open %s: %w", src, err)
	}
	defer r.Close()
	info, err := r.Stat()
	if err != nil {
		return fmt.Errorf("could not stat %s: %w", src, err)
	}
	return writeFile(dst, r, info)
}

// writeFile creates dst, which must not exist, with the content read from
// r and the mode and modification time of info.
func writeFile(dst string, r io.Reader, info fs.FileInfo) (err error) {
	w, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, info.Mode().Perm())
	if err != nil {
		return fmt.Errorf("could not create %s: %w", dst, err)
	}
	defer func() {
		cerr := w.Close()
		if err == nil && cerr != nil {
			err = fmt.Errorf("could not close %s: %w", dst, cerr)
		}
	}()
	err = w.Chmod(info.Mode().Perm())
	if err != nil {
		return fmt.Errorf("could not set the mode of %s: %w", dst, err)
	}
	_, err = io.Copy(w, r)
	if err != nil {
		return fmt.Errorf("could not write %s: %w", dst, err)
	}
	err = os.Chtimes(dst, info.ModTime(), info.ModTime())
	if err != nil {
		return fmt.Errorf("could not set the times of %s: %w", dst, err)
	}
	return nil
}

// fileStamp is the state of a file on the disk.
type fileStamp struct {
	name   string
	exists bool
	size   int64
	mtime  time.Time
}

// sameAs reports whether s and o describe the same state of a file.
func (s fileStamp) sameAs(o fileStamp) bool {
	return s.exists == o.exists && s.size == o.size && s.mtime.Equal(o.mtime)
}

// stampFile returns the state of the file name on the disk.
func stampFile(name string) fileStamp {
	fi, err := os.Lstat(name)
	if err != nil {
		return fileStamp{name: name}
	}
	return fileStamp{
		name:   name,
		exists: true,
		size:   fi.Size(),
		mtime:  fi.ModTime(),
	}
}

// stampFiles returns the states of files on the disk, as many at a time
// as forEachStat allows.
func stampFiles(files []string) []fileStamp {
	stamps := make([]fileStamp, len(files))
	forEachStat(len(files), func(i int) {
		stamps[i] = stampFile(files[i])
	})
	return stamps
}

// deleteCopies deletes the copies written by copyFiles unless a step has
// changed them since, then the directories created in the delta dir that
// are empty again, the deepest first. It runs after deletePathFiles, so
// directories created for path files are empty again too. A directory that
// a step deleted or replaced is left as it is. What a step wrote is still
// in the delta dir.
func (d *deltaRun) deleteCopies() error {
	var errs []error
	for i, changed := range checkChanged(d.copiedFiles) {
		if changed {
			continue
		}
		err := os.Remove(d.copiedFiles[i].name)
		if err != nil {
			errs = append(errs, fmt.Errorf("could not delete the copy %s: %w", d.copiedFiles[i].name, err))
		}
	}
	dirs := slices.Clone(d.createdDirs)
	slices.SortFunc(dirs, func(a, b createdDir) int { return strings.Compare(b.name, a.name) })
	for _, dir := range dirs {
		fi, err := os.Lstat(dir.name)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			continue
		case err != nil:
			errs = append(errs, fmt.Errorf("could not stat the directory %s: %w", dir.name, err))
			continue
		case !os.SameFile(fi, dir.info):
			continue
		}
		// Removing a directory that is not empty fails with an error that
		// matches fs.ErrExist.
		err = os.Remove(dir.name)
		if err != nil && !errors.Is(err, fs.ErrExist) && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, fmt.Errorf("could not delete the directory %s: %w", dir.name, err))
		}
	}
	return errors.Join(errs...)
}

// checkChanged reports for each of stamps whether the state of its file
// on the disk differs from it, as many at a time as forEachStat allows.
func checkChanged(stamps []fileStamp) []bool {
	changed := make([]bool, len(stamps))
	forEachStat(len(stamps), func(i int) {
		changed[i] = !stampFile(stamps[i].name).sameAs(stamps[i])
	})
	return changed
}

// changedFiles returns the files whose state on the disk differs from
// stamps, in the order of stamps.
func changedFiles(stamps []fileStamp) []string {
	var files []string
	for i, changed := range checkChanged(stamps) {
		if changed {
			files = append(files, stamps[i].name)
		}
	}
	return files
}
