// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

//go:build linux

package osfs

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
)

// Clonefile copies src to dst inside the kernel: it shares the blocks of
// src where the file system can (FICLONE), and otherwise copies them with
// copy_file_range, which a network file system can run on the server. dst
// appears only once its contents are complete.
func (fs *OSFS) Clonefile(ctx context.Context, src, dst string) error {
	started := time.Now()
	err := cloneFile(src, dst)
	fs.OpsDone(err)
	if dur := time.Since(started); dur > 1*time.Minute {
		logSlow(ctx, dst, dur, err)
	}
	return err
}

func cloneFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("could not open the copy source: %w", err)
	}
	defer in.Close()
	out, err := os.CreateTemp(filepath.Dir(dst), "."+filepath.Base(dst)+".clone*")
	if err != nil {
		return fmt.Errorf("could not create the copy of %s: %w", src, err)
	}
	tmp := out.Name()
	err = copyInKernel(in, out)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, dst)
	}
	if err != nil {
		return errors.Join(fmt.Errorf("could not copy %s to %s: %w", src, dst, err), removeTemp(tmp))
	}
	return nil
}

// copyInKernel copies the contents of in to the empty file out without
// reading them into this process.
func copyInKernel(in, out *os.File) error {
	// A file system that cannot share blocks fails FICLONE, and the copy
	// below then runs instead.
	if err := unix.IoctlFileClone(int(out.Fd()), int(in.Fd())); err == nil {
		return nil
	}
	info, err := in.Stat()
	if err != nil {
		return fmt.Errorf("could not read the size of the copy source: %w", err)
	}
	for copied := int64(0); copied < info.Size(); {
		n, err := unix.CopyFileRange(int(in.Fd()), nil, int(out.Fd()), nil, int(info.Size()-copied), 0)
		if err != nil {
			return fmt.Errorf("copy_file_range: %w", err)
		}
		if n == 0 {
			return fmt.Errorf("the copy source ended after %d of %d bytes", copied, info.Size())
		}
		copied += int64(n)
	}
	return nil
}

func removeTemp(name string) error {
	if err := os.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("could not remove the unfinished copy: %w", err)
	}
	return nil
}
