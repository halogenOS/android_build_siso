// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

//go:build unix

package build

import (
	"errors"
	"io/fs"
	"syscall"
)

// ioBlockSize returns the block size for I/O that the file system of the
// file with info fi reports.
func ioBlockSize(fi fs.FileInfo) (int, error) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st.Blksize <= 0 {
		return 0, errors.New("the file system reports no block size for I/O")
	}
	return int(st.Blksize), nil
}
