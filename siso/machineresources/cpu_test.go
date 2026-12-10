// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package machineresources

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/prometheus/procfs"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll(%q) failed: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile(%q) failed: %v", path, err)
	}
}

func writeTaskSchedstat(t *testing.T, procDir string, pid, tid int, ran, waited time.Duration) {
	t.Helper()
	path := filepath.Join(procDir, fmt.Sprintf("%d", pid), "task", fmt.Sprintf("%d", tid), "schedstat")
	writeFile(t, path, fmt.Sprintf("%d %d 1\n", ran.Nanoseconds(), waited.Nanoseconds()))
}

func TestReadCPU_CgroupSubtreeRunQueueWait(t *testing.T) {
	procDir := t.TempDir()
	cgRoot := t.TempDir()

	if err := os.Symlink("100", filepath.Join(procDir, "self")); err != nil {
		t.Fatalf("Symlink(self) failed: %v", err)
	}
	writeTaskSchedstat(t, procDir, 100, 100, 1*time.Second, 1*time.Second)
	writeTaskSchedstat(t, procDir, 100, 101, 500*time.Millisecond, 500*time.Millisecond)
	writeTaskSchedstat(t, procDir, 200, 200, 2*time.Second, 1*time.Second)
	writeTaskSchedstat(t, procDir, 200, 201, 2*time.Second, 2*time.Second)
	writeTaskSchedstat(t, procDir, 300, 300, 5*time.Second, 10*time.Second)

	writeFile(t, filepath.Join(cgRoot, "cpu.stat"), "usage_usec 10000000\n")
	writeFile(t, filepath.Join(cgRoot, "cgroup.procs"), "")
	writeFile(t, filepath.Join(cgRoot, "self", "cgroup.procs"), "100\n")
	writeFile(t, filepath.Join(cgRoot, "steps", "0", "cgroup.procs"), "200\n99999\n")
	writeFile(t, filepath.Join(cgRoot, "steps", "1", "cgroup.procs"), "300\n")

	fs, err := procfs.NewFS(procDir)
	if err != nil {
		t.Fatalf("procfs.NewFS(%q) failed: %v", procDir, err)
	}
	r := &Reader{
		proc:       fs,
		cgroupDirs: []string{cgRoot},
		cpus:       32,
	}

	s1, err := r.ReadCPU()
	if err != nil {
		t.Fatalf("first ReadCPU() failed: %v", err)
	}

	writeFile(t, filepath.Join(cgRoot, "cpu.stat"), "usage_usec 12500000\n")
	writeTaskSchedstat(t, procDir, 100, 100, 1500*time.Millisecond, 6*time.Second)
	writeTaskSchedstat(t, procDir, 200, 200, 3*time.Second, 2500*time.Millisecond)
	writeTaskSchedstat(t, procDir, 200, 201, 3*time.Second, 4500*time.Millisecond)
	writeTaskSchedstat(t, procDir, 200, 202, 500*time.Millisecond, 2*time.Second)
	if err := os.RemoveAll(filepath.Join(cgRoot, "steps", "1")); err != nil {
		t.Fatalf("RemoveAll(steps/1) failed: %v", err)
	}
	if err := os.RemoveAll(filepath.Join(procDir, "300")); err != nil {
		t.Fatalf("RemoveAll(proc/300) failed: %v", err)
	}

	s2, err := r.ReadCPU()
	if err != nil {
		t.Fatalf("second ReadCPU() failed: %v", err)
	}
	s2.at = s1.at.Add(time.Second)

	got := r.CPUUseBetween(s1, s2)
	if math.Abs(got.Used-2.0) > 1e-9 {
		t.Errorf("Used = %v, want 2.0", got.Used)
	}
	if math.Abs(got.WaitingTasks-6.0) > 1e-9 {
		t.Errorf("WaitingTasks = %v, want 6.0", got.WaitingTasks)
	}
}

func TestReadCPU_CgroupInvalidPIDFails(t *testing.T) {
	procDir := t.TempDir()
	cgRoot := t.TempDir()

	if err := os.Symlink("100", filepath.Join(procDir, "self")); err != nil {
		t.Fatalf("Symlink(self) failed: %v", err)
	}
	writeTaskSchedstat(t, procDir, 100, 100, time.Second, time.Second)
	writeFile(t, filepath.Join(cgRoot, "cpu.stat"), "usage_usec 1000000\n")
	writeFile(t, filepath.Join(cgRoot, "cgroup.procs"), "not-a-pid\n")

	fs, err := procfs.NewFS(procDir)
	if err != nil {
		t.Fatalf("procfs.NewFS(%q) failed: %v", procDir, err)
	}
	r := &Reader{
		proc:       fs,
		cgroupDirs: []string{cgRoot},
		cpus:       4,
	}
	if _, err := r.ReadCPU(); err == nil {
		t.Fatalf("ReadCPU() with invalid PID in cgroup.procs = nil, want error")
	}
}

func TestReadCPU_OwnThreadMissingIgnoredWhenOthersRemain(t *testing.T) {
	procDir := t.TempDir()
	cgRoot := t.TempDir()

	if err := os.Symlink("100", filepath.Join(procDir, "self")); err != nil {
		t.Fatalf("Symlink(self) failed: %v", err)
	}
	writeTaskSchedstat(t, procDir, 100, 100, time.Second, time.Second)
	if err := os.MkdirAll(filepath.Join(procDir, "100", "task", "101"), 0o755); err != nil {
		t.Fatalf("MkdirAll(task/101) failed: %v", err)
	}
	writeFile(t, filepath.Join(cgRoot, "cpu.stat"), "usage_usec 2000000\n")
	writeFile(t, filepath.Join(cgRoot, "cgroup.procs"), "100\n")

	fs, err := procfs.NewFS(procDir)
	if err != nil {
		t.Fatalf("procfs.NewFS(%q) failed: %v", procDir, err)
	}
	r := &Reader{
		proc:       fs,
		cgroupDirs: []string{cgRoot},
		cpus:       4,
	}
	sample, err := r.ReadCPU()
	if err != nil {
		t.Fatalf("ReadCPU() failed when one own thread disappeared: %v", err)
	}
	if len(sample.own) != 1 || sample.own[100].ran != time.Second {
		t.Errorf("sample.own = %v, want single thread 100 with ran=1s", sample.own)
	}
}

func TestReadCPU_AllOwnThreadsMissingFails(t *testing.T) {
	procDir := t.TempDir()
	cgRoot := t.TempDir()

	if err := os.Symlink("100", filepath.Join(procDir, "self")); err != nil {
		t.Fatalf("Symlink(self) failed: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(procDir, "100", "task", "100"), 0o755); err != nil {
		t.Fatalf("MkdirAll(task/100) failed: %v", err)
	}
	writeFile(t, filepath.Join(cgRoot, "cpu.stat"), "usage_usec 2000000\n")
	writeFile(t, filepath.Join(cgRoot, "cgroup.procs"), "100\n")

	fs, err := procfs.NewFS(procDir)
	if err != nil {
		t.Fatalf("procfs.NewFS(%q) failed: %v", procDir, err)
	}
	r := &Reader{
		proc:       fs,
		cgroupDirs: []string{cgRoot},
		cpus:       4,
	}
	if _, err := r.ReadCPU(); err == nil {
		t.Fatalf("ReadCPU() without schedstat files = nil, want error")
	}
}

func TestTaskWaitsBetween_ReusedTID(t *testing.T) {
	earlier := map[int]time.Duration{
		10: 5 * time.Second,
		20: 10 * time.Second,
	}
	later := map[int]time.Duration{
		10: 400 * time.Millisecond,
		30: 600 * time.Millisecond,
	}
	if got, want := taskWaitsBetween(earlier, later), time.Second; got != want {
		t.Errorf("taskWaitsBetween() = %v, want %v", got, want)
	}
}

func TestReadCPU_NoCgroupExcludesSteal(t *testing.T) {
	procDir := t.TempDir()
	if err := os.Symlink("100", filepath.Join(procDir, "self")); err != nil {
		t.Fatalf("Symlink(self) failed: %v", err)
	}
	writeTaskSchedstat(t, procDir, 100, 100, 1*time.Second, 1*time.Second)

	writeFile(t, filepath.Join(procDir, "stat"), ""+
		"cpu  1000 0 500 5000 0 0 0 2000 0 0\n"+
		"cpu0 500 0 250 2500 0 0 0 1000 0 0\n"+
		"cpu1 500 0 250 2500 0 0 0 1000 0 0\n"+
		"cpu2 500 0 250 2500 0 0 0 1000 0 0\n")
	writeFile(t, filepath.Join(procDir, "schedstat"), ""+
		"version 15\n"+
		"timestamp 0\n"+
		"cpu0 0 0 0 0 0 0 0 1000000000 0\n"+
		"cpu1 0 0 0 0 0 0 0 2000000000 0\n"+
		"cpu2 0 0 0 0 0 0 0 9000000000 0\n")

	fs, err := procfs.NewFS(procDir)
	if err != nil {
		t.Fatalf("procfs.NewFS(%q) failed: %v", procDir, err)
	}
	r := &Reader{
		proc:   fs,
		cpuIDs: map[int64]bool{0: true, 1: true},
		cpus:   2,
	}

	s1, err := r.ReadCPU()
	if err != nil {
		t.Fatalf("first ReadCPU() failed: %v", err)
	}

	writeTaskSchedstat(t, procDir, 100, 100, 1250*time.Millisecond, 1500*time.Millisecond)
	writeFile(t, filepath.Join(procDir, "stat"), ""+
		"cpu  1100 0 550 5000 0 0 0 3000 0 0\n"+
		"cpu0 600 0 250 2500 0 0 0 1500 0 0\n"+
		"cpu1 500 0 300 2500 0 0 0 1500 0 0\n"+
		"cpu2 900 0 900 2500 0 0 0 5000 0 0\n")
	writeFile(t, filepath.Join(procDir, "schedstat"), ""+
		"version 15\n"+
		"timestamp 0\n"+
		"cpu0 0 0 0 0 0 0 0 2000000000 0\n"+
		"cpu1 0 0 0 0 0 0 0 3500000000 0\n"+
		"cpu2 0 0 0 0 0 0 0 99000000000 0\n")

	s2, err := r.ReadCPU()
	if err != nil {
		t.Fatalf("second ReadCPU() failed: %v", err)
	}
	s2.at = s1.at.Add(time.Second)

	got := r.CPUUseBetween(s1, s2)
	if math.Abs(got.Used-1.25) > 1e-9 {
		t.Errorf("Used = %v, want 1.25", got.Used)
	}
	if math.Abs(got.WaitingTasks-2.0) > 1e-9 {
		t.Errorf("WaitingTasks = %v, want 2.0", got.WaitingTasks)
	}
}

func TestCPUResolution(t *testing.T) {
	cgroupReader := &Reader{
		cgroupDirs: []string{"/sys/fs/cgroup/build"},
		cpuIDs:     map[int64]bool{0: true, 1: true, 2: true, 3: true},
		cpus:       4,
	}
	if got, want := cgroupReader.CPUResolution(), 40*time.Millisecond; got != want {
		t.Errorf("cgroup CPUResolution() = %v, want %v", got, want)
	}

	fractionalCgroupReader := &Reader{
		cgroupDirs: []string{"/sys/fs/cgroup/build"},
		cpuIDs:     map[int64]bool{0: true},
		cpus:       0.5,
	}
	if got, want := fractionalCgroupReader.CPUResolution(), 10*time.Millisecond; got != want {
		t.Errorf("fractional cgroup CPUResolution() = %v, want %v", got, want)
	}

	hostReader := &Reader{
		cpuIDs: map[int64]bool{0: true, 1: true, 2: true, 3: true},
		cpus:   4,
	}
	if got, want := hostReader.CPUResolution(), 200*time.Millisecond; got != want {
		t.Errorf("non-cgroup CPUResolution() = %v, want %v", got, want)
	}
}

func TestIsProcessGone_ErrNotExist(t *testing.T) {
	if !isProcessGone(fmt.Errorf("wrapped: %w", os.ErrNotExist)) {
		t.Errorf("isProcessGone(os.ErrNotExist) = false, want true")
	}
	if isProcessGone(os.ErrPermission) {
		t.Errorf("isProcessGone(os.ErrPermission) = true, want false")
	}
}
