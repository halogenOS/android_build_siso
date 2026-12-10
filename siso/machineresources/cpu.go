// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package machineresources

import (
	"errors"
	"fmt"
	"io/fs"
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
	// used is the CPU time used in the nearest of the cgroups the
	// Reader reads, or without cgroup v2, the busy time of the CPUs this
	// process may run on (excluding hypervisor steal time).
	used time.Duration
	// waited is the total time runnable tasks spent queued for one of the
	// CPUs available to this process when not in cgroup v2.
	waited time.Duration
	// cgroupWaited is the time each thread in the cgroup subtree (other
	// than this process's own threads) spent queued for a CPU, by thread
	// ID, when in cgroup v2.
	cgroupWaited map[int]time.Duration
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
	var sample CPUSample
	selfPID, own, err := r.readOwnTaskTimes()
	if err != nil {
		return CPUSample{}, err
	}
	sample.own = own
	if len(r.cgroupDirs) > 0 {
		sample.used, err = readCgroupCPUUsage(r.cgroupDirs[0])
		if err != nil {
			return CPUSample{}, err
		}
		sample.cgroupWaited, err = r.readCgroupTaskWaits(selfPID)
		if err != nil {
			return CPUSample{}, err
		}
		sample.at = time.Now()
		return sample, nil
	}
	sample.used, err = r.readCPUBusyTime()
	if err != nil {
		return CPUSample{}, err
	}
	sample.waited, err = r.readRunQueueWait()
	if err != nil {
		return CPUSample{}, err
	}
	sample.at = time.Now()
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

// readCgroupTaskWaits walks the cgroup subtree rooted at r.cgroupDirs[0]
// and reads each non-self thread's accumulated runqueue wait time from
// /proc/<pid>/task/<tid>/schedstat. Processes, threads and sub-cgroups
// that exit mid-walk are ignored.
func (r *Reader) readCgroupTaskWaits(selfPID int) (map[int]time.Duration, error) {
	root := r.cgroupDirs[0]
	waited := make(map[int]time.Duration)
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if path != root && errors.Is(walkErr, os.ErrNotExist) {
				return nil
			}
			return walkErr
		}
		if !d.IsDir() {
			return nil
		}
		procsPath := filepath.Join(path, "cgroup.procs")
		buf, err := os.ReadFile(procsPath)
		if err != nil {
			if path != root && errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return fmt.Errorf("could not read %s: %w", procsPath, err)
		}
		for line := range strings.Lines(string(buf)) {
			text := strings.TrimSpace(line)
			if text == "" {
				continue
			}
			pid, err := strconv.Atoi(text)
			if err != nil {
				return fmt.Errorf("could not parse PID %q in %s: %w", text, procsPath, err)
			}
			if pid == selfPID {
				continue
			}
			threads, err := r.proc.AllThreads(pid)
			if err != nil {
				if isProcessGone(err) {
					continue
				}
				return fmt.Errorf("could not list the threads of process %d: %w", pid, err)
			}
			for _, thread := range threads {
				stat, err := thread.Schedstat()
				if err != nil {
					if isProcessGone(err) {
						continue
					}
					return fmt.Errorf("could not read the scheduler times of thread %d: %w", thread.PID, err)
				}
				waited[thread.PID] = time.Duration(stat.WaitingNanoseconds)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return waited, nil
}

// statTick is the unit in which /proc/stat reports times. procfs reads it
// as USER_HZ ticks, each 1/100 s (userHZ in procfs proc_stat.go, v0.17.0).
// See https://man7.org/linux/man-pages/man5/proc_stat.5.html, checked on
// 2026-11-11.
const statTick = time.Second / 100

// busyCounters are the counters of one CPU in /proc/stat summed into busy
// time. Guest time is already part of User; Steal is excluded so hypervisor
// steal from sibling VMs is not counted as local CPU use.
type busyCounters [5]float64

func busyTicks(t procfs.CPUStat) busyCounters {
	return busyCounters{t.User, t.Nice, t.System, t.IRQ, t.SoftIRQ}
}

// readCPUBusyTime reads the busy time summed over the CPUs available to
// this process.
func (r *Reader) readCPUBusyTime() (time.Duration, error) {
	stat, err := r.proc.Stat()
	if err != nil {
		return 0, fmt.Errorf("could not read /proc/stat: %w", err)
	}
	var busy float64
	for id, t := range stat.CPU {
		if r.cpuIDs[id] {
			for _, ticks := range busyTicks(t) {
				busy += ticks
			}
		}
	}
	return time.Duration(busy * float64(time.Second)), nil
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

// readOwnTaskTimes reads this process's PID and the times of each of its
// threads. The schedstat file of a process contains the times of its main
// thread only, so each thread is read from its own file. Threads that exit
// mid-read are ignored; if none can be read, an error is returned.
func (r *Reader) readOwnTaskTimes() (int, map[int]taskTimes, error) {
	self, err := r.proc.Self()
	if err != nil {
		return 0, nil, fmt.Errorf("could not find this process in /proc: %w", err)
	}
	threads, err := r.proc.AllThreads(self.PID)
	if err != nil {
		return 0, nil, fmt.Errorf("could not list the threads of this process: %w", err)
	}
	times := make(map[int]taskTimes, len(threads))
	var missingErr error
	for _, thread := range threads {
		stat, err := thread.Schedstat()
		if err != nil {
			if isProcessGone(err) {
				missingErr = err
				continue
			}
			return 0, nil, fmt.Errorf("could not read the scheduler times of thread %d: %w", thread.PID, err)
		}
		times[thread.PID] = taskTimes{ran: time.Duration(stat.RunningNanoseconds), waited: time.Duration(stat.WaitingNanoseconds)}
	}
	if len(times) == 0 && missingErr != nil {
		return 0, nil, fmt.Errorf("could not read the scheduler times of process %d: %w", self.PID, missingErr)
	}
	return self.PID, times, nil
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

// taskWaitsBetween returns the time the threads in later spent queued for
// a CPU between earlier and later. A thread started in between, or a
// reused thread ID whose counter restarted, counts from its start. A
// thread that ended before later is omitted so it does not cancel wait
// time of surviving threads.
func taskWaitsBetween(earlier, later map[int]time.Duration) time.Duration {
	var waited time.Duration
	for id, now := range later {
		before := earlier[id]
		if now >= before {
			waited += now - before
		} else {
			waited += now
		}
	}
	return waited
}

// CPUResolution returns the counter quantization window used to scale the
// CPU sampling interval. Without cgroup v2, /proc/stat rounds each of the
// busy counters of each available CPU down to statTick. With cgroup v2,
// cpu.stat (microseconds) and task schedstat (nanoseconds) are read
// directly, so one statTick per available CPU scales sampling with machine
// size.
func (r *Reader) CPUResolution() time.Duration {
	if len(r.cgroupDirs) == 0 {
		return time.Duration(len(busyCounters{})*max(1, len(r.cpuIDs))) * statTick
	}
	return time.Duration(max(1, r.cpus) * float64(statTick))
}

// CPUUse is the CPU load between two samples, each field an average over
// the time between them.
type CPUUse struct {
	// Used is the CPUs used by the processes started by this process, or
	// without cgroup v2, by every process on the CPUs available to this
	// process other than this process (excluding hypervisor steal time).
	Used float64
	// WaitingTasks is the runnable tasks waiting for a CPU: with cgroup
	// v2, the threads of processes in the cgroup subtree other than this
	// process (threads that exit between samples are not included);
	// without cgroup v2, all runnable tasks waiting for the CPUs available
	// to this process other than this process.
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
	own := ownTimesBetween(earlier.own, later.own)
	var waiting float64
	if len(r.cgroupDirs) > 0 {
		waiting = max(0, perSecond(taskWaitsBetween(earlier.cgroupWaited, later.cgroupWaited)))
	} else {
		waiting = max(0, perSecond(later.waited-earlier.waited-own.waited))
	}
	return CPUUse{
		Used:         max(0, used-perSecond(own.ran)),
		WaitingTasks: waiting,
	}
}
