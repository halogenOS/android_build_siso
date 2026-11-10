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
	"time"
)

// CPUs returns the CPU time per second that this process and the processes
// it starts may use: the number of CPUs they may run on, or less under a
// cpu.max quota of a cgroup that contains this process.
func (r *Reader) CPUs() float64 {
	return r.cpus
}

// ReadCPUQuota returns the least cpu.max quota of the cgroups in dirs, in
// CPU time per second, and whether any of them sets one.
func ReadCPUQuota(dirs []string) (float64, bool, error) {
	var quota float64
	limited := false
	for _, dir := range dirs {
		path := filepath.Join(dir, "cpu.max")
		buf, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return 0, false, fmt.Errorf("could not read %s: %w", path, err)
		}
		maxValue, periodValue, ok := strings.Cut(strings.TrimSpace(string(buf)), " ")
		if !ok {
			return 0, false, fmt.Errorf("%s contains no period", path)
		}
		if maxValue == "max" {
			continue
		}
		maxTime, err := strconv.ParseUint(maxValue, 10, 64)
		if err != nil {
			return 0, false, fmt.Errorf("could not parse the quota in %s: %w", path, err)
		}
		period, err := strconv.ParseUint(periodValue, 10, 64)
		if err != nil || period == 0 {
			return 0, false, fmt.Errorf("could not parse the period in %s: %q", path, periodValue)
		}
		dirQuota := float64(maxTime) / float64(period)
		if !limited || dirQuota < quota {
			quota, limited = dirQuota, true
		}
	}
	return quota, limited, nil
}

// CPUSample is the CPU time accounted up to one moment.
type CPUSample struct {
	at time.Time
	// used is the CPU time used in the nearest of the cgroups the
	// Reader reads, or without cgroup v2, the busy time of the CPUs this
	// process may run on.
	used time.Duration
	// waited is the time runnable tasks waited for one of the CPUs this
	// process may run on. It is zero where /proc/schedstat does not
	// report it.
	waited time.Duration
}

// ReadCPU reads the CPU time accounted up to now.
func (r *Reader) ReadCPU() (CPUSample, error) {
	sample := CPUSample{at: time.Now()}
	var err error
	if len(r.cgroupDirs) > 0 {
		sample.used, err = readCgroupCPUUsage(r.cgroupDirs[0])
	} else {
		sample.used, err = r.readBusyTime()
	}
	if err != nil {
		return CPUSample{}, err
	}
	if r.readsSchedstat {
		sample.waited, err = r.readRunQueueWait()
		if err != nil {
			return CPUSample{}, err
		}
	}
	return sample, nil
}

// readCgroupCPUUsage reads the CPU time used by the cgroup in dir and by
// every cgroup below it. cgroup v2 reports it whether or not the cpu
// controller is enabled.
func readCgroupCPUUsage(dir string) (time.Duration, error) {
	var usage uint64
	err := readFlatKeyed(filepath.Join(dir, "cpu.stat"), map[string]*uint64{"usage_usec": &usage})
	return time.Duration(usage) * time.Microsecond, err
}

// readBusyTime reads the time the CPUs this process may run on were busy.
func (r *Reader) readBusyTime() (time.Duration, error) {
	stat, err := r.proc.Stat()
	if err != nil {
		return 0, fmt.Errorf("could not read /proc/stat: %w", err)
	}
	var busy float64
	for id, t := range stat.CPU {
		if r.cpuIDs[id] {
			// Guest time is part of user time already.
			busy += t.User + t.Nice + t.System + t.IRQ + t.SoftIRQ + t.Steal
		}
	}
	return time.Duration(busy * float64(time.Second)), nil
}

// readRunQueueWait reads the time runnable tasks waited for one of the
// CPUs this process may run on.
func (r *Reader) readRunQueueWait() (time.Duration, error) {
	sched, err := r.proc.Schedstat()
	if err != nil {
		return 0, fmt.Errorf("could not read /proc/schedstat: %w", err)
	}
	var waited time.Duration
	for _, cpu := range sched.CPUs {
		id, err := strconv.ParseInt(cpu.CPUNum, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("could not parse CPU %q in /proc/schedstat: %w", cpu.CPUNum, err)
		}
		if r.cpuIDs[id] {
			waited += time.Duration(cpu.WaitingNanoseconds)
		}
	}
	return waited, nil
}

// CPUDemand returns the CPU time used and waited for between earlier and
// later, as a share of the CPU time this process and the processes it
// starts may use. Below 1, CPUs were idle. Above 1, tasks waited for a CPU.
// It reports false when no time passed between the two.
func (r *Reader) CPUDemand(earlier, later CPUSample) (float64, bool) {
	elapsed := later.at.Sub(earlier.at)
	if elapsed <= 0 {
		return 0, false
	}
	demand := later.used - earlier.used + later.waited - earlier.waited
	return demand.Seconds() / (elapsed.Seconds() * r.cpus), true
}
