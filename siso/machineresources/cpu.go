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

	"github.com/prometheus/procfs"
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
	// idle is the time the CPUs available to this process were idle,
	// waits for I/O included.
	idle time.Duration
	// used is the CPU time used in the nearest of the cgroups the
	// Reader reads, or without cgroup v2, the busy time of the CPUs this
	// process may run on.
	used time.Duration
	// waited is the total time runnable tasks spent queued for one of the
	// CPUs available to this process.
	waited time.Duration
	// own are the times of each thread of this process, by thread id.
	own map[int]taskTimes
}

// taskTimes are the times one task ran on a CPU and spent queued for one.
type taskTimes struct {
	ran    time.Duration
	waited time.Duration
}

// ReadCPU reads the CPU time accounted up to now. It fails where the
// schedstat files do not report the time runnable tasks wait for a CPU.
func (r *Reader) ReadCPU() (CPUSample, error) {
	sample := CPUSample{at: time.Now()}
	times, err := r.readCPUTimes()
	if err != nil {
		return CPUSample{}, err
	}
	sample.idle, sample.used = times.idle, times.busy
	if len(r.cgroupDirs) > 0 {
		sample.used, err = readCgroupCPUUsage(r.cgroupDirs[0])
		if err != nil {
			return CPUSample{}, err
		}
	}
	sample.waited, err = r.readRunQueueWait()
	if err != nil {
		return CPUSample{}, err
	}
	sample.own, err = r.readOwnTaskTimes()
	if err != nil {
		return CPUSample{}, err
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

// cpuTimes are the busy and idle times, summed over the CPUs available to
// this process.
type cpuTimes struct {
	busy time.Duration
	idle time.Duration
}

// statTick is the unit in which /proc/stat reports times. procfs reads it
// as USER_HZ ticks, each 1/100 s (userHZ in procfs proc_stat.go, v0.17.0).
// See https://man7.org/linux/man-pages/man5/proc_stat.5.html, checked on
// 2026-11-11.
const statTick = time.Second / 100

// idleCounters are the counters of one CPU in /proc/stat that are summed
// into idle time.
type idleCounters [2]float64

// idleTicks returns the idle counters of t.
func idleTicks(t procfs.CPUStat) idleCounters {
	return idleCounters{t.Idle, t.Iowait}
}

// readCPUTimes reads the busy and idle times, summed over the CPUs
// available to this process.
func (r *Reader) readCPUTimes() (cpuTimes, error) {
	stat, err := r.proc.Stat()
	if err != nil {
		return cpuTimes{}, fmt.Errorf("could not read /proc/stat: %w", err)
	}
	var busy, idle float64
	for id, t := range stat.CPU {
		if r.cpuIDs[id] {
			// Guest time is part of user time already.
			busy += t.User + t.Nice + t.System + t.IRQ + t.SoftIRQ + t.Steal
			for _, ticks := range idleTicks(t) {
				idle += ticks
			}
		}
	}
	return cpuTimes{
		busy: time.Duration(busy * float64(time.Second)),
		idle: time.Duration(idle * float64(time.Second)),
	}, nil
}

// readRunQueueWait reads the total time runnable tasks spent queued for
// one of the CPUs available to this process.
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

// readOwnTaskTimes reads the times of each thread of this process. The
// schedstat file of a process contains the times of its main thread only, so
// each thread is read from its own file.
func (r *Reader) readOwnTaskTimes() (map[int]taskTimes, error) {
	self, err := r.proc.Self()
	if err != nil {
		return nil, fmt.Errorf("could not find this process in /proc: %w", err)
	}
	threads, err := r.proc.AllThreads(self.PID)
	if err != nil {
		return nil, fmt.Errorf("could not list the threads of this process: %w", err)
	}
	times := make(map[int]taskTimes, len(threads))
	for _, thread := range threads {
		stat, err := thread.Schedstat()
		if err != nil {
			return nil, fmt.Errorf("could not read the scheduler times of thread %d: %w", thread.PID, err)
		}
		times[thread.PID] = taskTimes{ran: time.Duration(stat.RunningNanoseconds), waited: time.Duration(stat.WaitingNanoseconds)}
	}
	return times, nil
}

// ownTimesBetween returns the time the threads of this process ran and
// spent queued between earlier and later. A thread started in between
// counts from its start. The kernel no longer reports a thread that ended,
// so its times since earlier are missing.
func ownTimesBetween(earlier, later map[int]taskTimes) taskTimes {
	var between taskTimes
	for id, now := range later {
		before := earlier[id]
		between.ran += now.ran - before.ran
		between.waited += now.waited - before.waited
	}
	return between
}

// IdleResolution returns the CPU time by which the idle time between two
// samples can be off: /proc/stat rounds each idle counter of each CPU down
// to a tick.
func (r *Reader) IdleResolution() time.Duration {
	return time.Duration(len(idleCounters{})*len(r.cpuIDs)) * statTick
}

// CPUUse is the CPU load between two samples, each field an average over
// the time between them.
type CPUUse struct {
	// Elapsed is the time between the two samples.
	Elapsed time.Duration
	// Used is the CPUs used by the processes started by this process, or
	// without cgroup v2, by every process but this one.
	Used float64
	// Spare is the CPUs still usable by the processes started by this
	// process: the idle CPUs available to them, at most the room left
	// under a cpu.max quota.
	Spare float64
	// WaitingTasks is the runnable tasks waiting for one of the CPUs
	// available to this process, including those of other processes and
	// without the threads of this process.
	WaitingTasks float64
}

// CPUUseBetween returns the CPU load between earlier and later, which must
// be read after earlier.
func (r *Reader) CPUUseBetween(earlier, later CPUSample) CPUUse {
	elapsed := later.at.Sub(earlier.at)
	perSecond := func(d time.Duration) float64 {
		return d.Seconds() / elapsed.Seconds()
	}
	used := perSecond(later.used - earlier.used)
	idle := perSecond(later.idle - earlier.idle)
	own := ownTimesBetween(earlier.own, later.own)
	return CPUUse{
		Elapsed:      elapsed,
		Used:         max(0, used-perSecond(own.ran)),
		Spare:        max(0, min(idle, r.cpus-used)),
		WaitingTasks: max(0, perSecond(later.waited-earlier.waited-own.waited)),
	}
}
