// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package machineresources

import (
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

// IsCgroupLimited reports whether the cgroup v2 cgroup in dir limits the
// memory, the CPU time or the tasks of the processes in it.
func IsCgroupLimited(dir string) (bool, error) {
	_, memoryLimited, err := readCgroupLimit(dir)
	if err != nil || memoryLimited {
		return memoryLimited, err
	}
	_, cpuLimited, err := readCPUQuota([]string{dir})
	if err != nil || cpuLimited {
		return cpuLimited, err
	}
	_, tasksLimited, err := readCgroupValue(filepath.Join(dir, "pids.max"))
	return tasksLimited, err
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
