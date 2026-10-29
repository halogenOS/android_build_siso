// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

//go:build windows

package build

import (
	"errors"
	"fmt"
	"io/fs"
)

// ioBlockSize fails, as Windows reports no block size for I/O in the info
// of a file.
func ioBlockSize(fs.FileInfo) (int, error) {
	return 0, fmt.Errorf("%w: Windows reports no block size for I/O", errors.ErrUnsupported)
}
