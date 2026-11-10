// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

//go:build linux

package stepcgroup

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	systemd "github.com/coreos/go-systemd/v22/dbus"
	"github.com/godbus/dbus/v5"
	"github.com/pkg/xattr"

	"go.chromium.org/build/siso/machineresources"
	"go.chromium.org/build/siso/o11y/clog"
)

// delegatedLevels is the number of cgroups, from the one this process is
// in upward, that systemd may have delegated to this process: the cgroup it
// is in, in a unit with Delegate=yes, and the cgroup above it, in a unit
// with DelegateSubgroup=. A delegated cgroup further up belongs to a
// manager below it, such as the user manager in user@.service.
const delegatedLevels = 2

// Delegate returns the cgroup that systemd delegated to this process, with
// this process moved into a cgroup below it, so that the delegated cgroup
// is empty. Where systemd delegated nothing, or the delegated cgroup this
// process is in has other processes in it, Delegate asks systemd for a
// scope with Delegate=yes around this process: the system manager when
// this process runs as root, the user manager otherwise.
func Delegate(ctx context.Context) (*Root, error) {
	dirs, err := machineresources.FindCgroupDirs()
	if err != nil {
		return nil, err
	}
	if len(dirs) == 0 {
		return nil, errors.New("this process is not in a cgroup v2 hierarchy")
	}
	rootDirs, err := findRoot(ctx, dirs)
	if err != nil {
		return nil, err
	}
	if err := checkController(rootDirs[0]); err != nil {
		return nil, err
	}
	if err := enableController(rootDirs[0]); err != nil {
		return nil, err
	}
	clog.Infof(ctx, "the cgroups for steps are created in %s", rootDirs[0])
	return &Root{dirs: rootDirs}, nil
}

// findRoot returns the delegated cgroup for the cgroups for steps and each
// cgroup above it, nearest first, after it moved this process out of it.
// dirs are the cgroups this process is in.
func findRoot(ctx context.Context, dirs []string) ([]string, error) {
	// The last of dirs is the root of the hierarchy, which belongs to the
	// system.
	level, found, err := findDelegated(dirs[:min(delegatedLevels, len(dirs)-1)])
	if err != nil {
		return nil, err
	}
	if found && level == 1 {
		procs, err := readProcesses(dirs[1])
		if err != nil {
			return nil, err
		}
		if len(procs) > 0 {
			return nil, fmt.Errorf("cgroup %s has processes in it beside the cgroup of siso; start every process of the unit in a cgroup below it, e.g. with DelegateSubgroup=", dirs[1])
		}
		return dirs[1:], nil
	}
	// The cgroup this process is in can contain the cgroups for steps
	// where systemd delegated it and no other process is in it.
	usable := found
	if found {
		procs, err := readProcesses(dirs[0])
		if err != nil {
			return nil, err
		}
		usable = slices.Equal(procs, []string{strconv.Itoa(os.Getpid())})
	}
	if !usable {
		if dirs, err = startScope(ctx, dirs); err != nil {
			return nil, err
		}
	}
	if err := moveIntoLeaf(dirs[0]); err != nil {
		return nil, err
	}
	return dirs, nil
}

// findDelegated returns the index of the first of dirs that systemd
// delegated.
func findDelegated(dirs []string) (int, bool, error) {
	for i, dir := range dirs {
		delegated, err := isDelegated(dir)
		if err != nil {
			return 0, false, err
		}
		if delegated {
			return i, true, nil
		}
	}
	return 0, false, nil
}

// isDelegated reports whether systemd delegated the cgroup in dir. systemd
// marks a delegated cgroup with trusted.delegate, which only processes with
// CAP_SYS_ADMIN can read, and with user.delegate.
// https://systemd.io/CGROUP_DELEGATION/, checked 2026-10-31.
func isDelegated(dir string) (bool, error) {
	for _, name := range []string{"trusted.delegate", "user.delegate"} {
		value, err := xattr.Get(dir, name)
		// A kernel without user.* attributes on cgroups reports
		// ENOTSUP, which leaves the cgroup unmarked.
		if errors.Is(err, xattr.ENOATTR) || errors.Is(err, syscall.ENOTSUP) {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("could not read %s of cgroup %s: %w", name, dir, err)
		}
		return string(value) == "1", nil
	}
	return false, nil
}

// readProcesses returns the ids of the processes in the cgroup in dir,
// without those in cgroups below it.
func readProcesses(dir string) ([]string, error) {
	procs, err := os.ReadFile(filepath.Join(dir, "cgroup.procs"))
	if err != nil {
		return nil, fmt.Errorf("could not read the processes of cgroup %s: %w", dir, err)
	}
	return strings.Fields(string(procs)), nil
}

// checkController fails where the controller is not available in the
// cgroup in dir.
func checkController(dir string) error {
	path := filepath.Join(dir, "cgroup.controllers")
	available, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("could not read %s: %w", path, err)
	}
	if !slices.Contains(strings.Fields(string(available)), controller) {
		return fmt.Errorf("the %s controller is not available in cgroup %s, as systemd did not delegate it", controller, dir)
	}
	return nil
}

// startScope asks systemd for a transient scope with Delegate=yes around
// this process and returns the cgroup of the scope and each cgroup above
// it, nearest first. dirs are the cgroups this process is in now. The scope
// goes into the slice of the unit this process is in, stops with that unit
// and gets the room left under the limits of the cgroups this process
// leaves. startScope fails where one of those cgroups limits CPU time,
// where the scope limits less than that room, with this process moved
// back, and where this process runs in a step of a build.
func startScope(ctx context.Context, dirs []string) ([]string, error) {
	if i := slices.IndexFunc(dirs, isPoolDir); i >= 0 {
		return nil, fmt.Errorf("this process runs in a step of another siso build, in cgroup %s", dirs[i])
	}
	conn, err := connectToManager(ctx, os.Getuid())
	if err != nil {
		return nil, fmt.Errorf("could not connect to systemd: %w", err)
	}
	defer conn.Close()
	placement, err := findPlacement(ctx, conn, dirs)
	if err != nil {
		return nil, err
	}
	leftDirs, err := findLeftDirs(dirs, placement.keptDir)
	if err != nil {
		return nil, err
	}
	room, err := readScopeRoom(leftDirs)
	if err != nil {
		return nil, err
	}
	name := newScopeName()
	result := make(chan string, 1)
	if _, err := conn.StartTransientUnitContext(ctx, name, jobModeFail.name, scopeProperties(placement, room), result); err != nil {
		return nil, fmt.Errorf("could not ask systemd for scope %s: %w", name, err)
	}
	select {
	case text := <-result:
		done, err := parseJobResult(text)
		if err != nil {
			return nil, err
		}
		if done != jobDone {
			return nil, fmt.Errorf("systemd could not start scope %s: the job ended as %s", name, done)
		}
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
	scopeDirs, err := machineresources.FindCgroupDirs()
	if err != nil {
		return nil, err
	}
	if len(scopeDirs) == 0 || filepath.Base(scopeDirs[0]) != name {
		return nil, fmt.Errorf("systemd started scope %s, but this process is not in it: it is in cgroups %s", name, scopeDirs)
	}
	if err := leaveScopeIfLooser(room, scopeDirs[0], dirs[0]); err != nil {
		return nil, err
	}
	clog.Infof(ctx, "systemd started scope %s around this process", name)
	return scopeDirs, nil
}

// newScopeName returns the name of a new scope around this process. The
// name is random, as the pid of siso is the same in each nsjail sandbox and
// two builds at once need two scopes.
func newScopeName() string {
	return fmt.Sprintf("siso-%08x.scope", rand.Uint32())
}

// findLeftDirs returns the cgroups in dirs that a scope in keptDir leaves.
// dirs are the cgroups this process is in, nearest first.
func findLeftDirs(dirs []string, keptDir string) ([]string, error) {
	kept := slices.IndexFunc(dirs, func(dir string) bool {
		return dir == keptDir || strings.HasPrefix(keptDir, dir+string(filepath.Separator))
	})
	if kept < 0 {
		return nil, fmt.Errorf("cgroup %s from systemd is outside the cgroups %s this process is in", keptDir, dirs)
	}
	return dirs[:kept], nil
}

// readScopeRoom reads the limits for a scope that leaves the cgroups in
// leftDirs: the room left under their limits, so that the scope together
// with the processes left in those cgroups fits within the limits. It fails
// where one of the cgroups limits CPU time, as the CPU time used by the
// processes left behind changes from one moment to the next.
func readScopeRoom(leftDirs []string) (machineresources.CgroupLimits, error) {
	cpus, cpuLimited, err := machineresources.ReadCPUQuota(leftDirs)
	if err != nil {
		return machineresources.CgroupLimits{}, err
	}
	if cpuLimited {
		return machineresources.CgroupLimits{}, fmt.Errorf("the cgroups %s limit CPU time to %g CPUs, which a limit on a scope cannot divide with the processes left in them; set the limit on a systemd unit with Delegate=yes that runs the build", leftDirs, cpus)
	}
	return machineresources.ReadCgroupRoom(leftDirs)
}

// scopeProperties returns the properties of a scope around this process,
// placed by placement and limited to room.
func scopeProperties(placement scopePlacement, room machineresources.CgroupLimits) []systemd.Property {
	properties := []systemd.Property{
		// PID 0 is the process that sends the request. The pid of this
		// process in its pid namespace may name another process for
		// systemd.
		systemd.PropPids(0),
		{Name: "Delegate", Value: dbus.MakeVariant(true)},
		// A step that the kernel kills for memory does not stop the
		// build.
		{Name: "OOMPolicy", Value: dbus.MakeVariant("continue")},
	}
	properties = append(properties, limitProperties(room)...)
	if placement.unit != "" {
		properties = append(properties,
			systemd.PropSlice(placement.slice),
			systemd.PropBindsTo(placement.unit),
			systemd.PropAfter(placement.unit))
	}
	return properties
}

// limitProperties returns the properties of a systemd unit that set
// limits.
// https://www.freedesktop.org/software/systemd/man/latest/org.freedesktop.systemd1.html,
// checked 2026-11-10.
func limitProperties(limits machineresources.CgroupLimits) []systemd.Property {
	var properties []systemd.Property
	properties = appendLimitProperty(properties, "MemoryMax", limits.MemoryMax)
	properties = appendLimitProperty(properties, "MemoryHigh", limits.MemoryHigh)
	return appendLimitProperty(properties, "TasksMax", limits.Tasks)
}

// appendLimitProperty appends the property name that sets limit to
// properties, where limit is set.
func appendLimitProperty[T ~uint64](properties []systemd.Property, name string, limit *T) []systemd.Property {
	if limit == nil {
		return properties
	}
	return append(properties, systemd.Property{Name: name, Value: dbus.MakeVariant(uint64(*limit))})
}

// leaveScopeIfLooser moves this process from the scope in scopeDir back
// into the cgroup in oldDir and fails, where the scope limits the memory
// or the tasks of the processes in it less than room does, or where its
// limits cannot be read. It fails with ErrStuckInScope where this process
// cannot move back.
func leaveScopeIfLooser(room machineresources.CgroupLimits, scopeDir, oldDir string) error {
	limits, err := machineresources.ReadCgroupLimits([]string{scopeDir})
	if err == nil && limits.Within(room) {
		return nil
	}
	if err == nil {
		err = fmt.Errorf("scope %s limits %s, less than %s, the room left in the cgroups siso left; set the limits on a systemd unit with Delegate=yes that runs the build", scopeDir, limits, room)
	}
	if moveErr := moveProcess(oldDir); moveErr != nil {
		return fmt.Errorf("%w: %w: %w", ErrStuckInScope, err, moveErr)
	}
	return err
}

// isPoolDir reports whether the cgroup in dir contains the cgroups for
// steps of a siso build.
func isPoolDir(dir string) bool {
	pid, found := strings.CutPrefix(filepath.Base(dir), poolDirPrefix)
	_, err := strconv.Atoi(pid)
	return found && err == nil
}

// scopePlacement is where a scope around this process goes.
type scopePlacement struct {
	// unit is the unit this process is in, and slice is the slice of
	// that unit. Both are empty where the unit belongs to another
	// manager, such as a login session for the user manager.
	unit  string
	slice string
	// keptDir is the cgroup that contains this process and the scope.
	keptDir string
}

// findPlacement finds where a scope around this process goes, in the cgroups
// in dirs.
func findPlacement(ctx context.Context, conn *systemd.Conn, dirs []string) (scopePlacement, error) {
	hierarchy := dirs[len(dirs)-1]
	unit, err := conn.GetUnitNameByPID(ctx, 0)
	if dbusErr, ok := errors.AsType[dbus.Error](err); ok && dbusErr.Name == noUnitForPID {
		managerDir, err := readStringProperty(ctx, conn, rootSlice, "Slice", "ControlGroup")
		if err != nil {
			return scopePlacement{}, err
		}
		return scopePlacement{keptDir: filepath.Join(hierarchy, managerDir)}, nil
	}
	if err != nil {
		return scopePlacement{}, fmt.Errorf("could not find the unit of this process: %w", err)
	}
	unitType, err := findUnitTypeInterface(unit)
	if err != nil {
		return scopePlacement{}, err
	}
	slice, err := readStringProperty(ctx, conn, unit, unitType, "Slice")
	if err != nil {
		return scopePlacement{}, err
	}
	sliceDir, err := readStringProperty(ctx, conn, slice, "Slice", "ControlGroup")
	if err != nil {
		return scopePlacement{}, err
	}
	return scopePlacement{unit: unit, slice: slice, keptDir: filepath.Join(hierarchy, sliceDir)}, nil
}

// rootSlice is the slice of systemd that contains all units of a manager.
const rootSlice = "-.slice"

// noUnitForPID is the D-Bus error that systemd returns for a process that
// is in none of the units of the manager.
// https://www.freedesktop.org/software/systemd/man/latest/org.freedesktop.systemd1.html,
// checked 2026-10-31.
const noUnitForPID = "org.freedesktop.systemd1.NoUnitForPID"

// unitTypeInterfaces are the D-Bus interfaces of the unit types whose units
// have processes and a slice, by the suffix of the unit name.
// https://www.freedesktop.org/software/systemd/man/latest/org.freedesktop.systemd1.html,
// checked 2026-10-31.
var unitTypeInterfaces = map[string]string{
	"service": "Service",
	"scope":   "Scope",
	"socket":  "Socket",
	"mount":   "Mount",
	"swap":    "Swap",
}

// findUnitTypeInterface returns the D-Bus interface of the type of unit.
func findUnitTypeInterface(unit string) (string, error) {
	unitType, found := unitTypeInterfaces[unit[strings.LastIndexByte(unit, '.')+1:]]
	if !found {
		return "", fmt.Errorf("unit %s of this process has no slice", unit)
	}
	return unitType, nil
}

// readStringProperty reads the string property name of unit through the
// D-Bus interface of its type.
func readStringProperty(ctx context.Context, conn *systemd.Conn, unit, unitType, name string) (string, error) {
	property, err := conn.GetUnitTypePropertyContext(ctx, unit, unitType, name)
	if err != nil {
		return "", fmt.Errorf("could not read %s of unit %s: %w", name, unit, err)
	}
	value, ok := property.Value.Value().(string)
	if !ok {
		return "", fmt.Errorf("%s of unit %s is not a string: %s", name, unit, property.Value)
	}
	return value, nil
}

// jobMode is how systemd queues a job.
// https://www.freedesktop.org/software/systemd/man/latest/org.freedesktop.systemd1.html,
// checked 2026-10-31.
type jobMode struct{ name string }

// jobModeFail fails the job where it conflicts with a queued job.
var jobModeFail = jobMode{"fail"}

// jobResult is how a job of systemd ended.
// https://www.freedesktop.org/software/systemd/man/latest/org.freedesktop.systemd1.html,
// checked 2026-10-31.
type jobResult struct{ name string }

var (
	jobDone       = jobResult{"done"}
	jobCanceled   = jobResult{"canceled"}
	jobTimeout    = jobResult{"timeout"}
	jobFailed     = jobResult{"failed"}
	jobDependency = jobResult{"dependency"}
	jobSkipped    = jobResult{"skipped"}
)

// parseJobResult returns the job result that text names.
func parseJobResult(text string) (jobResult, error) {
	for _, result := range []jobResult{jobDone, jobCanceled, jobTimeout, jobFailed, jobDependency, jobSkipped} {
		if result.name == text {
			return result, nil
		}
	}
	return jobResult{}, fmt.Errorf("systemd ended a job as %q, which is not a known job result", text)
}

func (r jobResult) String() string {
	return r.name
}

// connectToManager connects to the system manager of systemd when uid is
// root, and otherwise to the user manager of the user uid, through the
// session bus. It never starts a session bus. uid is the user that this
// process runs as.
func connectToManager(ctx context.Context, uid int) (*systemd.Conn, error) {
	if uid == 0 {
		return systemd.NewSystemConnectionContext(ctx)
	}
	address, err := findSessionBus()
	if err != nil {
		return nil, err
	}
	return systemd.NewConnection(func() (*dbus.Conn, error) {
		conn, err := dbus.Dial(address, dbus.WithContext(ctx))
		if err != nil {
			return nil, err
		}
		err = conn.Auth([]dbus.Auth{dbus.AuthExternal(strconv.Itoa(uid))})
		if err == nil {
			err = conn.Hello()
		}
		if err != nil {
			return nil, errors.Join(err, conn.Close())
		}
		return conn, nil
	})
}

// findSessionBus returns the address of the session bus the way systemd
// finds it for systemctl --user: DBUS_SESSION_BUS_ADDRESS, or else the bus
// socket in XDG_RUNTIME_DIR.
func findSessionBus() (string, error) {
	if address := os.Getenv("DBUS_SESSION_BUS_ADDRESS"); address != "" {
		return address, nil
	}
	runtimeDir := os.Getenv("XDG_RUNTIME_DIR")
	if runtimeDir == "" {
		return "", errors.New("neither DBUS_SESSION_BUS_ADDRESS nor XDG_RUNTIME_DIR is set; run the build in a login session")
	}
	return "unix:path=" + dbus.EscapeBusAddressValue(filepath.Join(runtimeDir, "bus")), nil
}

// moveIntoLeaf moves this process into a new cgroup below dir, so that dir
// can enable controllers for the cgroups for steps.
func moveIntoLeaf(dir string) error {
	leaf := filepath.Join(dir, "siso-"+ownPID()+"-main")
	err := os.Mkdir(leaf, 0o755)
	if errors.Is(err, os.ErrExist) {
		// An earlier siso with the same pid left it.
		if err = os.Remove(leaf); err == nil {
			err = os.Mkdir(leaf, 0o755)
		}
	}
	if err != nil {
		return fmt.Errorf("could not create the cgroup of siso: %w", err)
	}
	if err := moveProcess(leaf); err != nil {
		return errors.Join(err, os.Remove(leaf))
	}
	return nil
}

// moveProcess moves this process into the cgroup in dir.
func moveProcess(dir string) error {
	if err := os.WriteFile(filepath.Join(dir, "cgroup.procs"), []byte(ownPID()), 0); err != nil {
		return fmt.Errorf("could not move siso into cgroup %s: %w", dir, err)
	}
	return nil
}

// ownPID returns the pid of this process in the text form that cgroup files
// use.
func ownPID() string {
	return strconv.Itoa(os.Getpid())
}
