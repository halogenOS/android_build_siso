// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package machineresources

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// readCgroupValue reads a cgroup file that contains one number or "max". It
// reports false for "max", and for a file that does not exist, which is the
// case for the files of a controller that is not enabled for the cgroup.
func readCgroupValue(path string) (uint64, bool, error) {
	buf, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("could not read %s: %w", path, err)
	}
	value := strings.TrimSpace(string(buf))
	if value == "max" {
		return 0, false, nil
	}
	n, err := strconv.ParseUint(value, 10, 64)
	if err != nil {
		return 0, false, fmt.Errorf("could not parse %s: %w", path, err)
	}
	return n, true, nil
}

// CgroupLimits are limits that cgroup v2 cgroups put on the memory and the
// tasks of the processes in them. A nil field does not limit the processes.
type CgroupLimits struct {
	MemoryMax  *Bytes
	MemoryHigh *Bytes
	Tasks      *uint64
}

// ReadCgroupLimits reads the least limits that the cgroups in dirs set.
func ReadCgroupLimits(dirs []string) (CgroupLimits, error) {
	return readCgroupLimits(dirs, countNothingUsed[Bytes], countNothingUsed[uint64])
}

// ReadCgroupRoom reads limits for a new cgroup: the least room left under
// the limits of the cgroups in dirs, each limit less the memory or the
// tasks that the processes in its cgroup use now.
func ReadCgroupRoom(dirs []string) (CgroupLimits, error) {
	return readCgroupLimits(dirs, readMemoryUsed, readTasksUsed)
}

// readCgroupLimits reads the least room under the limits of the cgroups in
// dirs, with the use in each cgroup read by readMemoryUsed and
// readTasksUsed.
func readCgroupLimits(dirs []string, readMemoryUsed func(dir string) (Bytes, error), readTasksUsed func(dir string) (uint64, error)) (CgroupLimits, error) {
	memoryMax, err := readLeastRoom(dirs, readMemoryUsed, "memory.max")
	if err != nil {
		return CgroupLimits{}, err
	}
	memoryHigh, err := readLeastRoom(dirs, readMemoryUsed, "memory.high")
	if err != nil {
		return CgroupLimits{}, err
	}
	tasks, err := readLeastRoom(dirs, readTasksUsed, "pids.max")
	if err != nil {
		return CgroupLimits{}, err
	}
	return CgroupLimits{MemoryMax: memoryMax, MemoryHigh: memoryHigh, Tasks: tasks}, nil
}

// readLeastRoom returns the least room that the files called names in dirs
// leave, each limit less what readUsed reads for its cgroup, or nil if all
// of them leave the limit unset.
func readLeastRoom[T ~uint64](dirs []string, readUsed func(dir string) (T, error), names ...string) (*T, error) {
	var least *T
	for _, dir := range dirs {
		for _, name := range names {
			n, set, err := readCgroupValue(filepath.Join(dir, name))
			if err != nil {
				return nil, err
			}
			if !set {
				continue
			}
			used, err := readUsed(dir)
			if err != nil {
				return nil, err
			}
			if room := T(n) - min(T(n), used); least == nil || room < *least {
				least = &room
			}
		}
	}
	return least, nil
}

// countNothingUsed returns 0 as the use in every cgroup, so readLeastRoom
// returns the limits themselves.
func countNothingUsed[T ~uint64](string) (T, error) {
	return 0, nil
}

// Within reports whether l sets each limit that outer sets, at the same or
// a lower value.
func (l CgroupLimits) Within(outer CgroupLimits) bool {
	return isLimitWithin(l.MemoryMax, outer.MemoryMax) &&
		isLimitWithin(l.MemoryHigh, outer.MemoryHigh) &&
		isLimitWithin(l.Tasks, outer.Tasks)
}

// isLimitWithin reports whether limit is at most outer. A nil outer does
// not restrict it.
func isLimitWithin[T cmp.Ordered](limit, outer *T) bool {
	return outer == nil || limit != nil && *limit <= *outer
}

func (l CgroupLimits) String() string {
	var set []string
	if l.MemoryMax != nil {
		set = append(set, fmt.Sprintf("memory.max=%d", *l.MemoryMax))
	}
	if l.MemoryHigh != nil {
		set = append(set, fmt.Sprintf("memory.high=%d", *l.MemoryHigh))
	}
	if l.Tasks != nil {
		set = append(set, fmt.Sprintf("pids.max=%d", *l.Tasks))
	}
	if len(set) == 0 {
		return "nothing"
	}
	return strings.Join(set, " ")
}

// readFlatKeyed reads a flat-keyed cgroup file such as memory.stat, where
// each line contains a key and a number, into the numbers that fields points
// to by key. It fails when one of the keys is missing.
func readFlatKeyed(path string, fields map[string]*uint64) error {
	buf, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("could not read %s: %w", path, err)
	}
	found := make(map[string]bool)
	for line := range strings.Lines(string(buf)) {
		key, value, ok := strings.Cut(strings.TrimSpace(line), " ")
		field, wanted := fields[key]
		if !ok || !wanted {
			continue
		}
		*field, err = strconv.ParseUint(value, 10, 64)
		if err != nil {
			return fmt.Errorf("could not parse %s in %s: %w", key, path, err)
		}
		found[key] = true
	}
	for _, key := range slices.Sorted(maps.Keys(fields)) {
		if !found[key] {
			return fmt.Errorf("%s has no %s", path, key)
		}
	}
	return nil
}
