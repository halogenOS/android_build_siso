// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package osfs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// Replacement is a temporary file in the directory of the file it replaces
// once it is written in full, so readers of that file see the old content
// or the new one in full.
type Replacement struct {
	*os.File
	// target is the file that the replacement replaces.
	target  string
	renamed bool
}

// CreateReplacement creates the temporary file that replaces target. Call
// Discard with defer right after it.
func CreateReplacement(target string) (*Replacement, error) {
	f, err := os.CreateTemp(filepath.Dir(target), filepath.Base(target)+".*")
	if err != nil {
		return nil, fmt.Errorf("could not create a file to replace %s: %w", target, err)
	}
	return &Replacement{File: f, target: target}, nil
}

// Replace closes the temporary file and renames it to the file it
// replaces.
func (r *Replacement) Replace() error {
	if err := r.Close(); err != nil {
		return fmt.Errorf("could not write %s: %w", r.Name(), err)
	}
	if err := os.Rename(r.Name(), r.target); err != nil {
		return fmt.Errorf("could not replace %s: %w", r.target, err)
	}
	r.renamed = true
	return nil
}

// Discard closes and removes the temporary file, unless Replace renamed it.
func (r *Replacement) Discard() error {
	if r.renamed {
		return nil
	}
	if err := r.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
		return errors.Join(fmt.Errorf("could not close %s: %w", r.Name(), err), os.Remove(r.Name()))
	}
	return os.Remove(r.Name())
}
