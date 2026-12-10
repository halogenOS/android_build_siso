// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

//go:build !linux

package machineresources

import (
	"errors"
	"os"
)

// FindCgroupDirs fails, as cgroups exist on Linux only.
func FindCgroupDirs() ([]string, error) {
	return nil, errors.ErrUnsupported
}

func usableCPUIDs() (map[int64]bool, error) {
	return nil, errors.ErrUnsupported
}

func readRlimits() (ProcessLimits, error) {
	return ProcessLimits{}, errors.ErrUnsupported
}

// MemoryEvents waits for changes of memory.events files, which exist on
// Linux only.
type MemoryEvents struct{}

func openMemoryEvents([]string) (*MemoryEvents, error) {
	return nil, errors.ErrUnsupported
}

// Wait fails, as no MemoryEvents opens outside Linux.
func (*MemoryEvents) Wait() error {
	return errors.ErrUnsupported
}

// Interrupt fails, as no MemoryEvents opens outside Linux.
func (*MemoryEvents) Interrupt() error {
	return errors.ErrUnsupported
}

// Close fails, as no MemoryEvents opens outside Linux.
func (*MemoryEvents) Close() error {
	return errors.ErrUnsupported
}

func isProcessGone(err error) bool {
	return errors.Is(err, os.ErrNotExist)
}
