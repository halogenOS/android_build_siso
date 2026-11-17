// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package machineresources

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// ReadFreeMemory returns the memory that processes started by this process
// can still use: the least room left under the memory limit of any cgroup
// that contains this process, and at most the memory available on the
// machine. The memory of the machine above the limit of a cgroup is left to
// the processes outside it, so the room on the machine shrinks by that
// part. Page cache on the reclaim lists counts as free, and so does the
// memory taken by a memory balloon of a virtual machine, which the balloon
// gives back when the memory runs short.
func (r *Reader) ReadFreeMemory() (Bytes, error) {
	meminfo, err := readMemInfo()
	if err != nil {
		return 0, err
	}
	available, total := meminfo.available+meminfo.balloon, meminfo.total
	free := available
	for _, dir := range r.cgroupDirs {
		limit, err := readCgroupLimit(dir)
		if err != nil {
			return 0, err
		}
		if limit == nil {
			continue
		}
		used, err := readMemoryUsed(dir)
		if err != nil {
			return 0, err
		}
		outside := total - min(total, *limit)
		free = min(free, *limit-min(*limit, used), available-min(available, outside))
	}
	return free, nil
}

// memInfo contains the lines of /proc/meminfo that ReadFreeMemory uses.
type memInfo struct {
	available Bytes // MemAvailable
	total     Bytes // MemTotal
	// balloon is the memory taken by the memory balloon, which
	// /proc/meminfo reports as Balloon. It is 0 on a machine without one,
	// where /proc/meminfo has no Balloon line.
	balloon Bytes
}

// readMemInfo reads /proc/meminfo once. It fails when MemAvailable or
// MemTotal is missing.
func readMemInfo() (memInfo, error) {
	const path = "/proc/meminfo"
	buf, err := os.ReadFile(path)
	if err != nil {
		return memInfo{}, fmt.Errorf("could not read %s: %w", path, err)
	}
	var info memInfo
	fields := map[string]*Bytes{
		"MemAvailable": &info.available,
		"MemTotal":     &info.total,
		"Balloon":      &info.balloon,
	}
	found := make(map[string]bool)
	for line := range strings.Lines(string(buf)) {
		key, value, ok := strings.Cut(line, ":")
		field, wanted := fields[key]
		if !ok || !wanted {
			continue
		}
		kib, ok := strings.CutSuffix(strings.TrimSpace(value), " kB")
		if !ok {
			return memInfo{}, fmt.Errorf("could not parse %s in %s: %q", key, path, value)
		}
		n, err := strconv.ParseUint(kib, 10, 64)
		if err != nil {
			return memInfo{}, fmt.Errorf("could not parse %s in %s: %w", key, path, err)
		}
		*field = Bytes(n) * 1024
		found[key] = true
	}
	for _, key := range []string{"MemAvailable", "MemTotal"} {
		if !found[key] {
			return memInfo{}, fmt.Errorf("%s has no %s", path, key)
		}
	}
	return info, nil
}

// readCgroupUsed returns the memory used in the cgroup v2 cgroup in dir,
// page cache on the reclaim lists left out, and whether the cgroup accounts
// memory.
func readCgroupUsed(dir string) (Bytes, bool, error) {
	current, accounted, err := readCgroupValue(filepath.Join(dir, "memory.current"))
	if err != nil || !accounted {
		return 0, false, err
	}
	var stat memoryStat
	err = readFlatKeyed(filepath.Join(dir, "memory.stat"), map[string]*uint64{
		"active_file":   &stat.activeFile,
		"inactive_file": &stat.inactiveFile,
	})
	if err != nil {
		return 0, false, err
	}
	return Bytes(current) - min(Bytes(current), stat.reclaimable()), true, nil
}

// memoryStat contains the fields of memory.stat that the Reader uses.
type memoryStat struct {
	activeFile   uint64
	inactiveFile uint64
}

// reclaimable returns the page cache on the active and inactive file lists,
// which the kernel reclaims before it fails an allocation.
func (s memoryStat) reclaimable() Bytes {
	return Bytes(s.activeFile + s.inactiveFile)
}

// ReadMemoryFreedByKill returns the memory that killing every process in
// the cgroup v2 cgroup in dir frees: memory.current less what memory.stat
// counts as file, the page cache and the tmpfs and shared memory, which stay
// charged to the cgroup after its processes ended.
func ReadMemoryFreedByKill(dir string) (Bytes, error) {
	current, accounted, err := readCgroupValue(filepath.Join(dir, "memory.current"))
	if err != nil {
		return 0, err
	}
	if !accounted {
		return 0, fmt.Errorf("cgroup %s does not account memory", dir)
	}
	var file uint64
	if err := readFlatKeyed(filepath.Join(dir, "memory.stat"), map[string]*uint64{"file": &file}); err != nil {
		return 0, err
	}
	return Bytes(current) - min(Bytes(current), Bytes(file)), nil
}

// readMemoryUsed returns the memory used in the cgroup v2 cgroup in dir,
// page cache on the reclaim lists left out. It fails where the cgroup does
// not account memory, which a cgroup that limits memory does.
func readMemoryUsed(dir string) (Bytes, error) {
	used, accounted, err := readCgroupUsed(dir)
	if err == nil && !accounted {
		err = fmt.Errorf("cgroup %s limits memory without memory.current", dir)
	}
	return used, err
}

// readCgroupLimit returns the lower of memory.max and memory.high of the
// cgroup in dir, or nil if both leave it unset.
func readCgroupLimit(dir string) (*Bytes, error) {
	return readLeastRoom([]string{dir}, countNothingUsed[Bytes], "memory.max", "memory.high")
}

// ErrNoMemoryLimit reports that no cgroup containing this process limits
// its memory.
var ErrNoMemoryLimit = errors.New("no cgroup containing this process limits its memory")

// ErrInterrupted reports that MemoryEvents.Interrupt ended a Wait.
var ErrInterrupted = errors.New("interrupted")

// OpenMemoryEvents opens the memory.events files of the cgroups that
// contain this process and limit its memory, and the memory.events files at
// extra, of cgroups whose memory.high this process sets. The kernel changes
// such a file each time the memory used in the cgroup or in a cgroup below
// it exceeds memory.high or memory.max, so Wait returns when that happens.
// It returns ErrNoMemoryLimit when no cgroup limits the memory and extra is
// empty.
func (r *Reader) OpenMemoryEvents(extra ...string) (*MemoryEvents, error) {
	var paths []string
	for _, dir := range r.cgroupDirs {
		limit, err := readCgroupLimit(dir)
		if err != nil {
			return nil, err
		}
		if limit != nil {
			paths = append(paths, filepath.Join(dir, "memory.events"))
		}
	}
	paths = append(paths, extra...)
	if len(paths) == 0 {
		return nil, ErrNoMemoryLimit
	}
	return openMemoryEvents(paths)
}
