// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package machineresources

import (
	"fmt"
	"path/filepath"
)

// Unlimited is the value of a limit that nothing sets. It is the value that
// the kernel uses for RLIM_INFINITY.
const Unlimited = ^uint64(0)

// ProcessLimits are the limits on the files and tasks of this process and
// of the processes it starts.
type ProcessLimits struct {
	// OpenFiles is the soft limit of open files per process, which the
	// processes this process starts inherit.
	OpenFiles uint64
	// Tasks is the number of tasks, processes and threads alike, that
	// may still start: the least room left under pids.max of any cgroup
	// that contains this process, and at most the soft limit of tasks
	// of the user, whose other tasks it does not count.
	Tasks uint64
}

// ReadProcessLimits reads the limits on the files and tasks of this process
// and of the processes it starts.
func (r *Reader) ReadProcessLimits() (ProcessLimits, error) {
	limits, err := readRlimits()
	if err != nil {
		return ProcessLimits{}, err
	}
	for _, dir := range r.cgroupDirs {
		maxPids, limited, err := readCgroupValue(filepath.Join(dir, "pids.max"))
		if err != nil {
			return ProcessLimits{}, err
		}
		if !limited {
			continue
		}
		currentPath := filepath.Join(dir, "pids.current")
		current, ok, err := readCgroupValue(currentPath)
		if err != nil {
			return ProcessLimits{}, err
		}
		if !ok {
			return ProcessLimits{}, fmt.Errorf("%s does not exist under a pids limit", currentPath)
		}
		limits.Tasks = min(limits.Tasks, maxPids-min(maxPids, current))
	}
	return limits, nil
}
