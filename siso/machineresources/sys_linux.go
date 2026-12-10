// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

//go:build linux

package machineresources

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/prometheus/procfs"
	"golang.org/x/sys/unix"
)

// FindCgroupDirs returns the cgroup v2 directories of this process and of
// each cgroup above it, nearest first. It returns none when this process is
// not in a cgroup v2 hierarchy.
func FindCgroupDirs() ([]string, error) {
	self, err := procfs.Self()
	if err != nil {
		return nil, fmt.Errorf("could not open /proc/self: %w", err)
	}
	return findCgroupDirs(self)
}

// usableCPUIDs returns the CPUs that the affinity mask of this process
// allows. The kernel limits that mask to the cpuset of the cgroup this
// process runs in.
func usableCPUIDs() (map[int64]bool, error) {
	var set unix.CPUSet
	if err := unix.SchedGetaffinity(0, &set); err != nil {
		return nil, fmt.Errorf("could not read the CPU affinity: %w", err)
	}
	ids := make(map[int64]bool)
	for id := 0; len(ids) < set.Count(); id++ {
		if set.IsSet(id) {
			ids[int64(id)] = true
		}
	}
	return ids, nil
}

// readRlimits reads the soft limits of open files and of tasks.
func readRlimits() (ProcessLimits, error) {
	var files, tasks unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_NOFILE, &files); err != nil {
		return ProcessLimits{}, fmt.Errorf("could not read the limit of open files: %w", err)
	}
	if err := unix.Getrlimit(unix.RLIMIT_NPROC, &tasks); err != nil {
		return ProcessLimits{}, fmt.Errorf("could not read the limit of tasks: %w", err)
	}
	return ProcessLimits{OpenFiles: files.Cur, Tasks: tasks.Cur}, nil
}

// MemoryEvents waits for changes of memory.events files.
type MemoryEvents struct {
	files []*os.File
	// wake is an eventfd that ends a Wait.
	wake int
}

func openMemoryEvents(paths []string) (*MemoryEvents, error) {
	wake, err := unix.Eventfd(0, unix.EFD_CLOEXEC)
	if err != nil {
		return nil, fmt.Errorf("could not create an eventfd: %w", err)
	}
	e := &MemoryEvents{wake: wake}
	for _, path := range paths {
		f, err := os.Open(path)
		if err != nil {
			e.Close()
			return nil, fmt.Errorf("could not open %s: %w", path, err)
		}
		e.files = append(e.files, f)
	}
	return e, nil
}

// Wait waits until the kernel changes one of the files, and returns
// ErrInterrupted when Interrupt is called first.
func (e *MemoryEvents) Wait() error {
	fds := []unix.PollFd{{Fd: int32(e.wake), Events: unix.POLLIN}}
	for _, f := range e.files {
		// The kernel reports a change of a cgroup file as POLLPRI.
		fds = append(fds, unix.PollFd{Fd: int32(f.Fd()), Events: unix.POLLPRI})
	}
	for {
		_, err := unix.Poll(fds, -1)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return fmt.Errorf("could not wait for memory events: %w", err)
		}
		if fds[0].Revents != 0 {
			return ErrInterrupted
		}
		for i, f := range e.files {
			if fds[i+1].Revents == 0 {
				continue
			}
			// Poll reports a file again only after it was read.
			var buf [4096]byte
			if _, err := f.ReadAt(buf[:], 0); err != nil && !errors.Is(err, io.EOF) {
				return fmt.Errorf("could not read %s: %w", f.Name(), err)
			}
		}
		return nil
	}
}

// Interrupt ends the current or the next Wait.
func (e *MemoryEvents) Interrupt() error {
	var one [8]byte
	binary.NativeEndian.PutUint64(one[:], 1)
	if _, err := unix.Write(e.wake, one[:]); err != nil {
		return fmt.Errorf("could not interrupt the wait for memory events: %w", err)
	}
	return nil
}

// Close closes the files. No Wait may run.
func (e *MemoryEvents) Close() error {
	errs := []error{unix.Close(e.wake)}
	for _, f := range e.files {
		errs = append(errs, f.Close())
	}
	return errors.Join(errs...)
}

// isProcessGone reports whether err means a process or thread exited while
// its /proc files were read.
func isProcessGone(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ESRCH)
}
