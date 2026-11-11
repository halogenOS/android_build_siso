// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package hashfs

import (
	"context"
	"errors"
	"io/fs"
	"path/filepath"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"go.chromium.org/build/siso/runtimex"
)

var _ dirInfoer = osfsInfoer{}

// openDir opens the directory name with O_PATH, which looks up its path
// without opening the directory for reading. With O_NOFOLLOW, a symlink
// to a directory fails with ENOTDIR, so the store records it as a
// symlink.
func (osfsInfoer) openDir(ctx context.Context, name string) (dirInfo, error) {
	var fd int
	err := callOnBlockingThread(ctx, func() error {
		var err error
		fd, err = unix.Open(name, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		return err
	})
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: name, Err: err}
	}
	return &pathDir{name: name, fd: fd}, nil
}

// pathDir is a directory opened with O_PATH.
type pathDir struct {
	name string
	fd   int
}

func (d *pathDir) info(ctx context.Context) (fs.FileInfo, error) {
	st := &syscall.Stat_t{}
	err := callOnBlockingThread(ctx, func() error {
		return unix.Fstat(d.fd, asUnixStat(st))
	})
	if err != nil {
		return nil, &fs.PathError{Op: "lstat", Path: d.name, Err: err}
	}
	return newStatInfo(filepath.Base(d.name), st), nil
}

// lstat returns what os.Lstat returns for the name in d, with one lookup
// of name relative to d instead of a lookup of every part of the full
// path.
func (d *pathDir) lstat(ctx context.Context, name string) (fs.FileInfo, error) {
	st := &syscall.Stat_t{}
	err := callOnBlockingThread(ctx, func() error {
		return unix.Fstatat(d.fd, name, asUnixStat(st), unix.AT_SYMLINK_NOFOLLOW)
	})
	if err != nil {
		return nil, &fs.PathError{Op: "lstat", Path: filepath.Join(d.name, name), Err: err}
	}
	return newStatInfo(name, st), nil
}

func (d *pathDir) Close() error {
	return unix.Close(d.fd)
}

// The syscall package does not export fstatat on every architecture, so
// the calls go through unix, into the *syscall.Stat_t that os.Lstat
// returns from Sys. Both types are generated from struct stat of the
// kernel for the same architecture. These two declarations fail to
// compile when their sizes differ.
var (
	_ [unsafe.Sizeof(syscall.Stat_t{}) - unsafe.Sizeof(unix.Stat_t{})]struct{}
	_ [unsafe.Sizeof(unix.Stat_t{}) - unsafe.Sizeof(syscall.Stat_t{})]struct{}
)

// asUnixStat returns st as the unix.Stat_t at the same address.
func asUnixStat(st *syscall.Stat_t) *unix.Stat_t {
	return (*unix.Stat_t)(unsafe.Pointer(st))
}

// callOnBlockingThread calls do on a thread of the blocking thread share
// in runtimex, as osfs does for os.Lstat, and calls do again while it
// fails with EINTR, as os.Lstat does.
func callOnBlockingThread(ctx context.Context, do func() error) error {
	return runtimex.CallOnBlockingThread(ctx, func() error {
		for {
			err := do()
			if !errors.Is(err, unix.EINTR) {
				return err
			}
		}
	})
}

// statInfo is the fs.FileInfo that os.Lstat returns.
type statInfo struct {
	name string
	mode fs.FileMode
	st   *syscall.Stat_t
}

// newStatInfo converts st as fillFileStatFromSys in os/stat_linux.go of
// Go 1.26 does,
// https://go.googlesource.com/go/+/refs/tags/go1.26.7/src/os/stat_linux.go
// (checked 2026-11-01).
func newStatInfo(name string, st *syscall.Stat_t) statInfo {
	mode := fs.FileMode(st.Mode & 0777)
	switch st.Mode & syscall.S_IFMT {
	case syscall.S_IFBLK:
		mode |= fs.ModeDevice
	case syscall.S_IFCHR:
		mode |= fs.ModeDevice | fs.ModeCharDevice
	case syscall.S_IFDIR:
		mode |= fs.ModeDir
	case syscall.S_IFIFO:
		mode |= fs.ModeNamedPipe
	case syscall.S_IFLNK:
		mode |= fs.ModeSymlink
	case syscall.S_IFSOCK:
		mode |= fs.ModeSocket
	}
	if st.Mode&syscall.S_ISGID != 0 {
		mode |= fs.ModeSetgid
	}
	if st.Mode&syscall.S_ISUID != 0 {
		mode |= fs.ModeSetuid
	}
	if st.Mode&syscall.S_ISVTX != 0 {
		mode |= fs.ModeSticky
	}
	return statInfo{name: name, mode: mode, st: st}
}

func (fi statInfo) Name() string       { return fi.name }
func (fi statInfo) Size() int64        { return fi.st.Size }
func (fi statInfo) Mode() fs.FileMode  { return fi.mode }
func (fi statInfo) ModTime() time.Time { return time.Unix(fi.st.Mtim.Unix()) }
func (fi statInfo) IsDir() bool        { return fi.mode.IsDir() }
func (fi statInfo) Sys() any           { return fi.st }
