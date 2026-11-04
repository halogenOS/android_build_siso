// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"

	"go.chromium.org/build/siso/machineresources"
	"go.chromium.org/build/siso/o11y/clog"
	"go.chromium.org/build/siso/runtimex"
	"go.chromium.org/build/siso/stepcgroup"
	"go.chromium.org/build/siso/ui"
)

const (
	// limit # of concurrent steps at most 512 times of num cpus
	// to protect from out of memory, or too many threads.
	stepLimitFactor = 512

	// limit # of concurrent scandeps steps at most 2 times of num cpus
	// to protect from out of memory, reduce contention
	scanDepsLimitFactor = 2

	// limit # of concurrent steps at most 80 times of num cpus
	// to protect from out of memory, or DDoS to RE API.
	remoteLimitFactor = 80

	// max limit # of concurrent steps for reproxy
	// to protect from thread exaustion b/333669451
	reproxyLimitCap = 5000
)

// Limits specifies the resource limits used in siso build process.
// zero limit means default.
type Limits struct {
	Step       int
	Preproc    int
	ScanDeps   int
	Local      int
	FastLocal  int
	StartLocal int
	Remote     int
	REWrap     int
	Cache      int
	Thread     int

	// LocalSizing makes Local the number of local slots at the start of
	// a build only. The builder then sizes them while it builds. It is
	// nil when Local is used for the whole build.
	LocalSizing *LocalSizing
	// localFixed is whether a number of local slots was given, which is
	// used for the whole build.
	localFixed bool
}

// LocalSizing is what the builder sizes the local slots from.
type LocalSizing struct {
	reader *machineresources.Reader
	// most is the most local slots a build may reach.
	most int
	// cgroupRoot contains the cgroups for steps. It is nil when steps
	// cannot run in separate cgroups.
	cgroupRoot *stepcgroup.Root
	// peaksFile keeps the most memory that each local step used when it
	// last ran in a cgroup of its own, from one build to the next.
	peaksFile string
}

// FilesPerLocalStep is the number of open files that a local step is
// expected to need.
const FilesPerLocalStep = 8

// tasksPerLocalStep is the number of tasks that a local step needs at
// least: the thread that waits for the step and the process it runs.
const tasksPerLocalStep = 2

var (
	limitOnce     sync.Once
	defaultLimits Limits
)

// DefaultLimits returns default semaphore limits.
// It checks SISO_LIMITS environment variable to override limits.
// SISO_LIMITS is comma-separated <key>=<value> pair.
// e.g.
//
//	SISO_LIMITS=step=1024,local=8,remote=80
func DefaultLimits(ctx context.Context) Limits {
	limitOnce.Do(func() {
		numCPU := runtimex.NumCPU()
		stepLimit := limitForStep(numCPU)
		defaultLimits = Limits{
			Step:      stepLimit,
			Preproc:   stepLimit,
			ScanDeps:  scanDepsLimitFactor * numCPU,
			Local:     numCPU,
			FastLocal: limitForFastLocal(numCPU),
			// TODO(crbug.com/429473708): set reasonable default for StartLocal
			Remote: limitForRemote(numCPU),
			REWrap: limitForREWrapper(ctx, numCPU),
			Cache:  stepLimitFactor * numCPU,
		}
		overrides := os.Getenv("SISO_LIMITS")
		if overrides == "" {
			return
		}
		for ov := range strings.SplitSeq(overrides, ",") {
			ov = strings.TrimSpace(ov)
			clog.Infof(ctx, "apply SISO_LIMITS=%s", ov)
			k, v, ok := strings.Cut(ov, "=")
			if !ok {
				clog.Warningf(ctx, "wrong SISO_LIMITS value %q", ov)
				continue
			}
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 || (n == 0 && k != "fastlocal") {
				clog.Warningf(ctx, "wrong limits value for %s: %v", k, v)
				continue
			}
			switch k {
			case "step":
				defaultLimits.Step = n
			case "preproc":
				defaultLimits.Preproc = n
			case "scandeps":
				defaultLimits.ScanDeps = n
			case "local":
				defaultLimits.FixLocal(n)
			case "fastlocal":
				defaultLimits.FastLocal = n
			case "startlocal":
				defaultLimits.StartLocal = n
			case "remote":
				defaultLimits.Remote = n
			case "rewrap":
				defaultLimits.REWrap = n
			case "cache":
				defaultLimits.Cache = n
			case "thread":
				defaultLimits.Thread = n
			default:
				clog.Warningf(ctx, "unknown limits name %q", k)
				continue
			}
			ui.Default.PrintLines(ui.SGR(ui.Yellow, fmt.Sprintf("use SISO_LIMITS=%s=%d\n", k, n)))
		}
	})
	return defaultLimits
}

// FixLocal sets the number of local slots to n for the whole build.
func (l *Limits) FixLocal(n int) {
	l.Local = n
	l.LocalSizing = nil
	l.localFixed = true
}

// SizesLocal reports whether SizeLocal makes the builder size the local
// slots, as no number of local slots was given.
func (l Limits) SizesLocal() bool {
	return !l.localFixed
}

// SizeLocal makes the builder size the local slots while it builds, unless
// a number of local slots was given. remoteFiles is the number of files
// that remote execution needs open. cgroupRoot contains the cgroups for
// steps. Where it is nil, cgroupErr is why steps cannot run in separate
// cgroups, or nil where none were asked for. peaksFile keeps the memory
// peaks of the steps that ran in cgroups from one build to the next. Where
// the kernel does not report what the sizing reads, Local is used for the
// whole build.
func (l *Limits) SizeLocal(ctx context.Context, remoteFiles uint64, cgroupRoot *stepcgroup.Root, cgroupErr error, peaksFile string) {
	if l.localFixed {
		return
	}
	var reader *machineresources.Reader
	var err error
	if cgroupRoot != nil {
		reader, err = cgroupRoot.NewReader()
	} else {
		reader, err = machineresources.NewReader()
	}
	if errors.Is(err, errors.ErrUnsupported) {
		clog.Infof(ctx, "local slots are fixed at %d: %v", l.Local, err)
		return
	}
	if err == nil {
		var most int
		most, err = l.findMostLocalSlots(reader, remoteFiles)
		if err == nil {
			l.Local = min(int(math.Ceil(reader.CPUs())), most)
			l.LocalSizing = &LocalSizing{reader: reader, most: most, cgroupRoot: cgroupRoot, peaksFile: peaksFile}
			clog.Infof(ctx, "local slots start at %d and are sized up to %d", l.Local, most)
			if cgroupErr != nil {
				warnLocal(ctx, fmt.Sprintf("local jobs are at most %d, as steps cannot run in separate cgroups: %v", l.Local, cgroupErr))
			}
			return
		}
	}
	warnLocal(ctx, fmt.Sprintf("local jobs are fixed at %d: %v", l.Local, err))
}

// warnLocal writes message about the local jobs to the log and the
// terminal.
func warnLocal(ctx context.Context, message string) {
	clog.Warningf(ctx, "%s", message)
	ui.Default.Warningf("%s", ui.SGR(ui.Yellow, "WARNING: "+message+"\n"))
}

// findMostLocalSlots returns the most local slots a build may reach under
// the limits of the machine: the step limit, the share of the thread limit
// for threads that block, and the limits on open files and tasks.
func (l Limits) findMostLocalSlots(reader *machineresources.Reader, remoteFiles uint64) (int, error) {
	limits, err := reader.ReadProcessLimits()
	if err != nil {
		return 0, err
	}
	most := min(
		uint64(l.Step),
		uint64(runtimex.BlockingThreadShare(l.threadLimit())),
		(limits.OpenFiles-min(limits.OpenFiles, remoteFiles))/FilesPerLocalStep,
		limits.Tasks/tasksPerLocalStep,
	)
	// A build needs one slot to run its local steps at all.
	return int(max(1, most)), nil
}

// MaxLocal returns the most local slots a build may reach.
func (l Limits) MaxLocal() int {
	if l.LocalSizing != nil {
		return l.LocalSizing.most
	}
	return l.Local
}

// threadLimit returns the number of OS threads a build needs the Go runtime
// to allow.
func (l Limits) threadLimit() int {
	if l.Thread > 0 {
		return l.Thread
	}
	// On many cores machine, it would hit default max thread limit = 10000.
	// Usually, it would require 1/3 of stepLimit threads (cache miss case?).
	// For safe, sets 1/2 of stepLimit for max threads. b/325565625
	return max(runtimex.ThreadLimit(), l.Step/2)
}

// UnitTestLimits returns limits used in unit tests.
// It sets 2 for all limits.
// Otherwise, builder will start many steps, so hard to
// test !hasReady before b.failuresAllowed in Build func in builder.go
func UnitTestLimits(ctx context.Context) Limits {
	clog.Infof(ctx, "UnitTest mode. limit to 2")
	return Limits{
		Step:     2,
		Preproc:  2,
		ScanDeps: 2,
		Local:    2,
		Remote:   2,
		REWrap:   2,
		Cache:    2,
	}
}

// SetDefaultForTest updates default limits for test.
// Test should restore the original value after the test.
func SetDefaultForTest(limits Limits) {
	defaultLimits = limits
}

func limitForStep(numCPU int) int {
	limit := stepLimitFactor * numCPU
	// limit step for reproxy to protect from thread exceeeds.
	// reclient_helper.py sets the RBE_server_address
	// https://chromium.googlesource.com/chromium/tools/depot_tools.git/+/e13840bd9a04f464e3bef22afac1976fc15a96a0/reclient_helper.py#138
	if v := os.Getenv("RBE_server_address"); v != "" {
		return min(reproxyLimitCap*2, limit)
	}
	return limit
}

func limitForRemote(numCPU int) int {
	limit := remoteLimitFactor * numCPU
	// Intel Mac has bad performance with a large number of remote actions.
	if runtime.GOOS == "darwin" && runtime.GOARCH == "amd64" {
		return min(1000, limit)
	}
	// reclient_helper.py sets the RBE_server_address
	// https://chromium.googlesource.com/chromium/tools/depot_tools.git/+/e13840bd9a04f464e3bef22afac1976fc15a96a0/reclient_helper.py#138
	if v := os.Getenv("RBE_server_address"); v != "" {
		return min(reproxyLimitCap, limit)
	}
	return limit
}

func limitForFastLocal(numCPU int) int {
	// We want to use local resources on powerful machine (but not so
	// many, as it needs to run local only steps too),
	// but not want to use on cheap machine (*-standard-8 etc) on builder.
	// we'll set 0 in non fast_local mode in ninja.go
	// <32 cpus -> 1
	// 64 cpus -> 2
	// 128 cpus -> 6
	n := max(0, numCPU-32) / 16
	if n == 0 {
		n = 1
	}
	return n
}

func limitForREWrapper(ctx context.Context, numCPU int) int {
	// same logic in depot_tools/autoninja.py
	// https://chromium.googlesource.com/chromium/tools/depot_tools.git/+/54762c22175e17dce4f4eab18c5942c06e82478f/autoninja.py#166
	const defaultCoreMultiplier = remoteLimitFactor
	coreMultiplier := defaultCoreMultiplier
	if v := os.Getenv("NINJA_CORE_MULTIPLIER"); v != "" {
		p, err := strconv.Atoi(v)
		if err != nil {
			clog.Warningf(ctx, "wrong $NINJA_CORE_MULTIPLIER=%q; %v", v, err)
		} else {
			coreMultiplier = p
		}
	}
	if runtime.GOARCH == "amd64" {
		// autoninja half num_cores for platform.machine is 'x86_64' or 'AMD64'.
		numCPU /= 2
		if numCPU == 0 {
			numCPU = 1
		}
	}
	limit := numCPU * coreMultiplier
	if v := os.Getenv("NINJA_CORE_LIMIT"); v != "" {
		p, err := strconv.Atoi(v)
		if err != nil {
			clog.Warningf(ctx, "wrong $NINJA_CORE_LIMIT=%q; %v", v, err)
		} else if limit > p {
			limit = p
		}
	}
	switch runtime.GOOS {
	case "windows":
		// on Windows, higher than 1000 does not improve build
		// performance, but may cause namedpipe timeout
		// b/70640154 b/223211029
		if limit > 1000 {
			limit = 1000
		}
	case "darwin":
		// on macOS, higher than 800 causes 'Too many open files' error
		// (crbug.com/936864).
		if limit > 800 {
			limit = 800
		}
	}
	return limit
}
