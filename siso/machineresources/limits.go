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
	tasks, err := readLeastRoom(r.cgroupDirs, readTasksUsed, "pids.max")
	if err != nil {
		return ProcessLimits{}, err
	}
	if tasks != nil {
		limits.Tasks = min(limits.Tasks, *tasks)
	}
	return limits, nil
}

// readTasksUsed returns the number of tasks in the cgroup v2 cgroup in dir
// and in every cgroup below it. It fails where pids.current does not exist,
// which a cgroup that limits tasks has.
func readTasksUsed(dir string) (uint64, error) {
	path := filepath.Join(dir, "pids.current")
	current, ok, err := readCgroupValue(path)
	if err == nil && !ok {
		err = fmt.Errorf("%s does not exist under a pids limit", path)
	}
	return current, err
}
