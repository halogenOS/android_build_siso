// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

// Package machineresources reads what the Linux kernel reports in /proc and
// in cgroup v2 files about the CPUs, the memory and the limits on processes
// that apply to this process and to the processes it starts.
package machineresources

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/prometheus/procfs"
)

// Bytes is an amount of memory.
type Bytes uint64

// KiB is the unit of the memory sizes that getrusage reports on Linux.
const KiB Bytes = 1024

// MiB returns b in whole MiB, for messages.
func (b Bytes) MiB() uint64 {
	return uint64(b >> 20)
}

// Reader reads the CPU time, the free memory and the process limits that
// apply to this process.
type Reader struct {
	proc procfs.FS
	// cgroupDirs are the cgroup v2 directory that contains this process
	// and the processes it starts, and each cgroup above it, nearest
	// first. They are empty when this process is not in a cgroup v2
	// hierarchy.
	cgroupDirs []string
	// cpuIDs are the CPUs this process may run on.
	cpuIDs map[int64]bool
	// cpus is the CPU time per second this process and the processes
	// it starts may use: the number of cpuIDs, or less under a cpu.max
	// quota.
	cpus float64
	// readsSchedstat is whether /proc/schedstat reports run queue
	// waits.
	readsSchedstat bool
}

// NewReader returns a Reader for this process, which reads the cgroups
// that contain it. It fails where the kernel does not report the files the
// Reader needs, and where the memory limits are in cgroup v1 or the cgroup
// v2 directory of this process cannot be found.
func NewReader() (*Reader, error) {
	dirs, err := FindCgroupDirs()
	if err != nil {
		return nil, err
	}
	return NewReaderIn(dirs)
}

// NewReaderIn returns a Reader for this process and the processes it
// starts, which all run in the cgroup v2 cgroup in cgroupDirs[0] or in
// cgroups below it. cgroupDirs are that cgroup and each cgroup above it,
// nearest first.
func NewReaderIn(cgroupDirs []string) (*Reader, error) {
	cpuIDs, err := usableCPUIDs()
	if err != nil {
		return nil, fmt.Errorf("could not read the CPUs this process may use: %w", err)
	}
	proc, err := procfs.NewDefaultFS()
	if err != nil {
		return nil, fmt.Errorf("could not open /proc: %w", err)
	}
	cpus := float64(len(cpuIDs))
	quota, limited, err := ReadCPUQuota(cgroupDirs)
	if err != nil {
		return nil, err
	}
	if limited {
		cpus = min(cpus, quota)
	}
	_, schedstatErr := proc.Schedstat()
	r := &Reader{
		proc:           proc,
		cgroupDirs:     slices.Clone(cgroupDirs),
		cpuIDs:         cpuIDs,
		cpus:           cpus,
		readsSchedstat: schedstatErr == nil,
	}
	if _, err := r.ReadCPU(); err != nil {
		return nil, err
	}
	if _, err := r.ReadFreeMemory(); err != nil {
		return nil, err
	}
	if _, err := r.ReadProcessLimits(); err != nil {
		return nil, err
	}
	return r, nil
}

// findCgroupDirs returns the cgroup v2 directory of self and of each cgroup
// above it, up to the root of the cgroup2 mount, nearest first. It returns
// none when self is in no cgroup v2 hierarchy.
func findCgroupDirs(self procfs.Proc) ([]string, error) {
	cgroups, err := self.Cgroups()
	if err != nil {
		return nil, fmt.Errorf("could not read the cgroups of this process: %w", err)
	}
	var path string
	inV2 := false
	for _, cg := range cgroups {
		// cgroup v2 has the one hierarchy with id 0.
		if cg.HierarchyID != 0 {
			if slices.Contains(cg.Controllers, "memory") {
				return nil, fmt.Errorf("the memory of this process is limited in cgroup v1 hierarchy %d, which is not read", cg.HierarchyID)
			}
			continue
		}
		path, inV2 = cg.Path, true
	}
	if !inV2 {
		return nil, nil
	}
	if isOutsideNamespace(path) {
		return nil, fmt.Errorf("cgroup %s of this process is outside the cgroup namespace this process runs in", path)
	}
	mounts, err := self.MountInfo()
	if err != nil {
		return nil, fmt.Errorf("could not read the mounts of this process: %w", err)
	}
	// Every cgroup2 mount in the cgroup namespace of this process shows
	// the same hierarchy, so the first one in mount order that contains
	// the path is used.
	for _, m := range mounts {
		if m.FSType != "cgroup2" || isOutsideNamespace(m.Root) {
			continue
		}
		rel, err := filepath.Rel(m.Root, path)
		if err != nil || isOutsideNamespace("/"+rel) {
			continue
		}
		nearest := filepath.Join(m.MountPoint, rel)
		if _, err := os.Stat(filepath.Join(nearest, "cgroup.controllers")); err != nil {
			return nil, fmt.Errorf("cgroup %s is not at %s: %w", path, nearest, err)
		}
		var dirs []string
		for dir := nearest; ; dir = filepath.Dir(dir) {
			dirs = append(dirs, dir)
			if dir == m.MountPoint {
				return dirs, nil
			}
		}
	}
	return nil, fmt.Errorf("no cgroup2 mount contains cgroup %s", path)
}

// isOutsideNamespace reports whether a cgroup path lies above the root of
// the cgroup namespace of this process. A cgroup2 mount with such a root,
// such as the cgroup2 file system of a host mounted into a container,
// shows other cgroups under the paths that this process sees.
func isOutsideNamespace(path string) bool {
	return path == "/.." || strings.HasPrefix(path, "/../")
}
