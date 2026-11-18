// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

// Package stepcgroup runs local steps in separate cgroup v2 cgroups, so the
// memory that each step uses can be read while it runs and after it
// finished.
package stepcgroup

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"go.chromium.org/build/siso/machineresources"
)

// ErrStuckInScope reports that siso runs in a scope from systemd whose
// limits it could not confirm to be within those of the cgroups it left, as
// moving back into the cgroup it was in failed. A build that went on would
// run under weaker limits than the ones it was started under.
var ErrStuckInScope = errors.New("siso could not move back out of a scope with weaker limits")

// controller is the controller that the cgroups for steps account with.
const controller = "memory"

// poolDirPrefix and the pid of siso name the cgroup that contains the
// cgroups for steps.
const poolDirPrefix = "siso-"

// Pool is the set of cgroups that steps run in. A cgroup is used by one
// step at a time and used again by later steps.
type Pool struct {
	dir string // contains the cgroups of the pool

	mu   sync.Mutex
	all  []*Cgroup
	free []*Cgroup
}

// Root is a cgroup that systemd delegated to this process. It contains
// only the cgroups for steps and the cgroup siso runs in, with the memory
// controller enabled for them. A cgroup that has processes in it cannot
// account memory for cgroups below it.
type Root struct {
	// dirs are the cgroup v2 directory of the root and of each cgroup
	// above it, nearest first.
	dirs []string
}

// NewReader returns a Reader for the processes in the root: siso and its
// steps.
func (r *Root) NewReader() (*machineresources.Reader, error) {
	return machineresources.NewReaderIn(r.dirs)
}

// OpenPool creates a pool in the root.
func (r *Root) OpenPool() (*Pool, error) {
	dir := filepath.Join(r.dirs[0], poolDirPrefix+strconv.Itoa(os.Getpid()))
	if err := os.Mkdir(dir, 0o755); err != nil {
		return nil, fmt.Errorf("could not create the cgroup of the steps: %w", err)
	}
	if err := enableController(dir); err != nil {
		return nil, errors.Join(err, os.Remove(dir))
	}
	return &Pool{dir: dir}, nil
}

// enableController enables the controller for the cgroups below dir.
func enableController(dir string) error {
	path := filepath.Join(dir, "cgroup.subtree_control")
	if err := os.WriteFile(path, []byte("+"+controller), 0); err != nil {
		return fmt.Errorf("could not enable the %s controller in %s: %w", controller, path, err)
	}
	return nil
}

// Take returns a cgroup that no step uses, with its memory peak reset.
func (p *Pool) Take() (*Cgroup, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if n := len(p.free); n > 0 {
		c := p.free[n-1]
		p.free = p.free[:n-1]
		if err := c.resetPeak(); err != nil {
			p.free = append(p.free, c)
			return nil, err
		}
		return c, nil
	}
	c, err := newCgroup(filepath.Join(p.dir, strconv.Itoa(len(p.all))))
	if err != nil {
		return nil, err
	}
	p.all = append(p.all, c)
	return c, nil
}

// Put returns a cgroup that its step no longer uses.
func (p *Pool) Put(c *Cgroup) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.free = append(p.free, c)
}

// Close removes the cgroups of the pool. No step may run in them. A cgroup
// that a step left a process in is not removed.
func (p *Pool) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	var errs []error
	for _, c := range p.all {
		errs = append(errs, c.close())
	}
	errs = append(errs, os.Remove(p.dir))
	p.all, p.free = nil, nil
	return errors.Join(errs...)
}

// Cgroup is the cgroup of one step at a time.
type Cgroup struct {
	dir string
	// dirFile is open for starting processes in the cgroup.
	dirFile *os.File
	// peak is memory.peak, open for as long as the cgroup exists. A write
	// resets the peak that reads through the same open file report.
	peak *os.File
	// current is memory.current, open for as long as the cgroup exists.
	current *os.File
}

func newCgroup(dir string) (*Cgroup, error) {
	if err := os.Mkdir(dir, 0o755); err != nil {
		return nil, fmt.Errorf("could not create the cgroup of a step: %w", err)
	}
	dirFile, err := os.Open(dir)
	if err != nil {
		return nil, errors.Join(err, os.Remove(dir))
	}
	peak, err := os.OpenFile(filepath.Join(dir, "memory.peak"), os.O_RDWR, 0)
	if err != nil {
		return nil, errors.Join(err, dirFile.Close(), os.Remove(dir))
	}
	current, err := os.Open(filepath.Join(dir, "memory.current"))
	if err != nil {
		return nil, errors.Join(err, peak.Close(), dirFile.Close(), os.Remove(dir))
	}
	return &Cgroup{dir: dir, dirFile: dirFile, peak: peak, current: current}, nil
}

// Dir returns the open directory of the cgroup, for starting a process in
// it.
func (c *Cgroup) Dir() *os.File {
	return c.dirFile
}

// Peak returns the most memory that the cgroup used since it was taken from
// the pool.
func (c *Cgroup) Peak() (machineresources.Bytes, error) {
	return readBytes(c.peak)
}

// Current returns the memory used in the cgroup now, in the measure of
// Peak, so page cache included.
func (c *Cgroup) Current() (machineresources.Bytes, error) {
	return readBytes(c.current)
}

// readBytes reads the number of bytes in the open cgroup file f. The kernel
// writes the value anew for each read from offset 0.
func readBytes(f *os.File) (machineresources.Bytes, error) {
	buf := make([]byte, 32)
	n, err := f.ReadAt(buf, 0)
	if err != nil && n == 0 {
		return 0, fmt.Errorf("could not read %s: %w", f.Name(), err)
	}
	v, err := strconv.ParseUint(strings.TrimSpace(string(buf[:n])), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("could not parse %s: %w", f.Name(), err)
	}
	return machineresources.Bytes(v), nil
}

// resetPeak resets the peak that Peak reports to the memory used now.
func (c *Cgroup) resetPeak() error {
	if _, err := c.peak.WriteAt([]byte("reset\n"), 0); err != nil {
		return fmt.Errorf("could not reset %s: %w", c.peak.Name(), err)
	}
	return nil
}

func (c *Cgroup) close() error {
	return errors.Join(c.current.Close(), c.peak.Close(), c.dirFile.Close(), os.Remove(c.dir))
}
