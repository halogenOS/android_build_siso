// Copyright 2023 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build

import (
	"cmp"
	"container/heap"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	log "github.com/golang/glog"

	"go.chromium.org/build/siso/hashfs"
	"go.chromium.org/build/siso/hashfs/osfs"
	"go.chromium.org/build/siso/o11y/clog"
	"go.chromium.org/build/siso/runtimex"
	"go.chromium.org/build/siso/sync/throughput"
	"go.chromium.org/build/siso/ui"
)

var (
	// ErrNoTarget is an error when target is not found in the Graph.
	ErrNoTarget = errors.New("target not found")

	// ErrTargetIsSource is an error when target is the source in the Graph.
	ErrTargetIsSource = errors.New("target is source")

	// ErrDuplicateStep is an error when step for the target is already created.
	ErrDuplicateStep = errors.New("duplicate step")

	// ErrMissingDeps is an error when step failed to get deps.
	ErrMissingDeps = errors.New("missing deps in depfile/depslog")

	// ErrStaleDeps is an error when deps log is stale.
	ErrStaleDeps = errors.New("stale deps in depslog")
)

// Target is a build target used in Graph.
// 0 means no target.
// valid range is [0, NumTargets).
type Target int

// Graph provides a build graph, i.e. step definitions.
type Graph interface {
	// NumTargets returns the number of valid target IDs.
	NumTargets() int

	// Targets returns target paths for given args.
	// Targets may return known targets even if err != nil.
	Targets(context.Context, ...string) ([]Target, error)

	// LookupTarget returns the target ID for a build-dir-relative target path.
	LookupTarget(string) (Target, bool)

	// SpellcheckTarget returns the most similar target from given target.
	SpellcheckTarget(string) (string, error)

	// TargetPath returns exec-root relative path of target.
	TargetPath(context.Context, Target) (string, error)

	// StepCommandDigest returns the digest of the command of the step in
	// the graph that writes output, as StepDef.CommandDigest returns it,
	// and false when no step in the graph writes it.
	StepCommandDigest(output StepOutput) (CommandDigest, bool)

	// Edge creates new Edge for the target.
	// if err is ErrTargetIsSource, target is source and no step to
	// generate the target.
	// if err is ErrDuplicateStep, a step that generates the target
	// is already processed.
	Edge(context.Context, Target, StepDef) (*Edge, error)

	// InputDeps returns input dependencies.
	// input dependencies is a map from input path or label to
	// other files or labels needed for the key.
	// path is exec root relative and label contains ':'.
	// it's "input_deps" in Starlark config.
	InputDeps(context.Context) map[string][]string

	// InputsRequiringClangScandeps returns inputs that requires
	// clang scandeps.
	InputsRequiringClangScandeps(context.Context) []string

	// ClangScandeps returns clang scandeps mode.
	ClangScandeps(context.Context) string

	// StepLimits returns a map of maximum number of concurrent
	// steps by pool name.
	StepLimits(context.Context) map[string]int

	// Binding returns top-level binding
	Binding(name string) string

	// ReplaceBinding sets every top-level definition of the binding
	// name to value, which steps use as a literal string. It fails when
	// the top level does not define name.
	ReplaceBinding(name, value string) error

	// Filenames returns filenames of build manifest (all files loaded by build.ninja).
	Filenames() []string

	// KeepOnly drops what steps, the steps that the build runs, do not
	// need, and returns the new target of each target that it keeps.
	// It keeps the whole graph and returns false when one of steps reads
	// the graph upstream of it.
	KeepOnly(ctx context.Context, steps []StepDef) (map[Target]Target, bool)
}

// TargetError is an error of unknown target for build.
type TargetError struct {
	err      error
	Suggests []string
}

func (e TargetError) Unwrap() error {
	return e.err
}

func (e TargetError) Error() string {
	return e.err.Error()
}

// MissingSourceError is an error of missing source needed for build.
type MissingSourceError struct {
	Target   string
	NeededBy string
	Err      error
	Deps     []string
}

func (e MissingSourceError) Error() string {
	deps := slices.Clone(e.Deps)
	slices.Reverse(deps)
	errmsg := "missing and no known rule to make it"
	if !errors.Is(e.Err, fs.ErrNotExist) {
		errmsg = fmt.Sprintf("no known rule to make it: %v", e.Err)
	}
	if e.NeededBy != "" {
		return fmt.Sprintf("deps chain:\n  %s\n %q, needed by %q, %s", strings.Join(deps, " ->\n  "), e.Target, e.NeededBy, errmsg)
	}
	return fmt.Sprintf("deps chain:\n  %s\n %q %s", strings.Join(deps, " ->\n  "), e.Target, errmsg)
}

type scanState int

const (
	scanStateNotVisited scanState = iota
	scanStateVisiting
	scanStateIgnored
	scanStateDone
)

func (s scanState) String() string {
	switch s {
	case scanStateNotVisited:
		return "not-visited"
	case scanStateVisiting:
		return "visiting"
	case scanStateIgnored:
		return "ignored"
	case scanStateDone:
		return "done"
	default:
		return fmt.Sprintf("unknown=%d", int(s))
	}
}

type targetInfo struct {
	// scanState of the target.
	scan scanState
	// list of steps that wait the target becomes ready.
	waits []*Step
	// true if the target is source (no step generates the target).
	source bool
	// true if the target is generated output.
	output bool
	// true if the target is phony_output.
	phonyOutput bool
	// pointer to Step.
	step *Step
	// pointer to Edge.
	edge *Edge
	// weight of the target.
	weight int
	// accumulated weight of the target.
	criticalPathWeight int
}

// plan maintains which step to execute next.
type plan struct {
	mu     sync.Mutex
	closed bool
	// q is a channel where selected ready setps are pushed to.
	q chan *Step
	// ready is a queue of ready steps prioritized with weights.
	ready priorityQueue
	// indexed by Target
	targets []targetInfo
	// targets sorted topologically.
	// Used to calculate weights efficiently.
	targetsSorted []Target
	npendings     int
}

// priorityQueue is a pool of ready steps.
// It implements https://pkg.go.dev/container/heap#Interface to prioritize
// steps with larger weights.
// See also https://pkg.go.dev/container/heap#example-package-PriorityQueue
type priorityQueue []*Step

// Len is the number of ready steps in the queue.
func (pq priorityQueue) Len() int {
	return len(pq)
}

// Less reports whether the element i has higher priority than the element j.
func (pq priorityQueue) Less(i, j int) bool {
	// We want to prioritize a step with a larger weight.
	return pq[i].weight > pq[j].weight
}

// Swap swaps the steps with indexes i and j.
func (pq priorityQueue) Swap(i, j int) {
	pq[i], pq[j] = pq[j], pq[i]
}

// Push pushes a ready step to the end.
func (pq *priorityQueue) Push(x any) {
	s := x.(*Step)
	*pq = append(*pq, s)
}

// Pop removes and returns the last step from the priority queue.
func (pq *priorityQueue) Pop() any {
	old := *pq
	n := len(old)
	s := old[n-1]
	old[n-1] = nil
	*pq = old[0 : n-1]
	return s
}

// schedulerOption is scheduler option.
type schedulerOption struct {
	NumTargets  int
	Path        *Path
	HashFS      *hashfs.HashFS
	Prepare     bool
	EnableTrace bool

	// StepWeight, if non-nil, returns the intrinsic weight for a non-phony
	// step; values < 1 are clamped to 1. When nil, non-phony steps have
	// weight 1.
	StepWeight func(*Step) int

	// Selector selects the steps that the scheduler adds to the plan.
	Selector stepSelector
}

// stepSelector selects the steps that the scheduler adds to the plan.
type stepSelector interface {
	// add hands over st, a step whose inputs the walk over the graph
	// has scheduled, in the order of the walk.
	add(ctx context.Context, sched *scheduler, graph Graph, st scheduledStep) error
	// finish runs once the walk is done and the sources are checked.
	// Its error stops the build.
	finish(ctx context.Context, sched *scheduler, graph Graph) error
	// outputPath returns where a step that the selector added writes
	// its output fname.
	outputPath(fname string) string
	// beforeSteps runs once the plan is complete, before any step
	// runs. Its error stops the build.
	beforeSteps(ctx context.Context) error
	// prepareStep runs right before step runs. Its error fails step.
	prepareStep(ctx context.Context, step *Step) error
	// afterSteps runs once the build of the plan ended, also when
	// beforeSteps or a step failed.
	afterSteps() error
}

// scheduledStep is a step whose inputs the walk over the graph has
// scheduled.
type scheduledStep struct {
	target Target
	edge   *Edge
	step   *Step
	// inputs are the inputs and the order-only inputs of the step.
	inputs []Target
	ignore bool
	// validationOnly reports whether the targets reach the step only
	// through validations.
	validationOnly bool
}

// allSteps selects every step, as the walk hands it over.
type allSteps struct{}

var _ stepSelector = allSteps{}

func (allSteps) add(ctx context.Context, sched *scheduler, graph Graph, st scheduledStep) error {
	sched.addScheduled(ctx, graph, st)
	return nil
}

func (allSteps) finish(context.Context, *scheduler, Graph) error { return nil }

func (allSteps) outputPath(fname string) string { return fname }

func (allSteps) beforeSteps(context.Context) error { return nil }

func (allSteps) prepareStep(context.Context, *Step) error { return nil }

func (allSteps) afterSteps() error { return nil }

// scheduler creates a plan.
type scheduler struct {
	path   *Path
	hashFS *hashfs.HashFS

	outDirs ensureOutDirs

	plan *plan

	stepWeight func(*Step) int

	// number of steps scheduled.
	total int

	lastProgress time.Time
	visited      int

	// prepare runs steps to generate inputs for the requested targets,
	// but not run steps to generate requested targets.
	prepare bool

	// prepareHeaderOnly runs steps to generate headers needed for
	// the requested targets.
	prepareHeaderOnly bool

	enableTrace bool

	// selector selects the steps that the scheduler adds to the plan.
	selector stepSelector

	// sources are the source files marked by the walk over the graph,
	// in the order of the walk. checkSources stats them.
	sources []sourceFile
}

// sourceFile is a source file needed by the step of next.
type sourceFile struct {
	fname string
	next  StepDef
}

func targetPath(ctx context.Context, g Graph, t Target) string {
	p, err := g.TargetPath(ctx, t)
	if err != nil {
		return fmt.Sprint(err)
	}
	return p
}

// schedule schedules build plans for args from graph into sched.
func schedule(ctx context.Context, sched *scheduler, graph Graph, args ...string) (retErr error) {
	targets, err := resolveTargets(ctx, sched, graph, args...)
	started := time.Now()
	if err != nil {
		return err
	}
	if len(targets) == 0 {
		// No explicit targets requested and the build file has no
		// default/root targets. Return nil so the caller prints
		// "ninja: no work to do." and exits 0, matching Ninja behavior.
		return nil
	}
	sched.outDirs.init()
	go sched.outDirs.run(ctx, sched.path)

	err = walkTargets(ctx, sched, graph, targets)
	if err != nil {
		return err
	}
	if err := sched.checkSources(ctx); err != nil {
		return err
	}
	if err := sched.selector.finish(ctx, sched, graph); err != nil {
		return err
	}
	return sched.finish(ctx, started)
}

// resolveTargets returns the targets of graph for args, or its default
// targets when args is empty.
func resolveTargets(ctx context.Context, sched *scheduler, graph Graph, args ...string) ([]Target, error) {
	targets, err := graph.Targets(ctx, args...)
	clog.Infof(ctx, "schedule targets: %v [%d]: %v", targets, graph.NumTargets(), err)
	if err != nil {
		if !experiments.Enabled("ignore-missing-targets", "") {
			if len(args) <= 7 {
				return nil, TargetError{err: err, Suggests: suggestTargets(ctx, sched, graph, args...)}
			}
			return nil, TargetError{err: fmt.Errorf("%w\ntarget error in too many targets. use `SISO_EXPERIMENTS=ignore-missing-targets` to ignore missing targets", err)}
		}
		ui.Default.PrintLines(ui.SGR(ui.Yellow, fmt.Sprintf("WARNING: ignore missing targets: %v\n\n", err)))
	}
	if len(targets) == 0 && len(args) > 0 {
		return nil, TargetError{err: errors.New("no targets")}
	}
	if len(args) > 0 {
		var targetNames []string
		for _, t := range targets {
			targetNames = append(targetNames, sched.path.MaybeToWD(ctx, targetPath(ctx, graph, t)))
		}
		if !slices.Equal(args, targetNames) {
			ui.Default.PrintLines(fmt.Sprintf("target: %q\n    ->  %q\n\n", args, targetNames))
		}
	}
	return targets, nil
}

// walkTargets walks the graph from targets and from the validations that
// it finds, and hands the steps over to the selector of sched.
func walkTargets(ctx context.Context, sched *scheduler, graph Graph, targets []Target) error {
	// validationQueue collects validation targets found during scheduling.
	var validationQueue []Target
	var err error
	for _, t := range targets {
		switch sched.plan.targets[t].scan {
		case scanStateNotVisited:
		case scanStateVisiting:
			return fmt.Errorf("scan state %q: visiting", sched.path.MaybeToWD(ctx, targetPath(ctx, graph, t)))
		case scanStateDone, scanStateIgnored:
			continue
		}

		validationQueue, err = scheduleTarget(ctx, sched, graph, t, nil, sched.prepare, false, validationQueue)
		if err != nil {
			return fmt.Errorf("failed in schedule %s: %w", sched.path.MaybeToWD(ctx, targetPath(ctx, graph, t)), err)
		}
	}
	if !sched.prepare {
		for len(validationQueue) > 0 {
			t := validationQueue[0]
			validationQueue = validationQueue[1:]
			switch sched.plan.targets[t].scan {
			case scanStateNotVisited:
			case scanStateVisiting:
				return fmt.Errorf("scan state %q: visiting", sched.path.MaybeToWD(ctx, targetPath(ctx, graph, t)))
			case scanStateDone, scanStateIgnored:
				continue
			}
			validationQueue, err = scheduleTarget(ctx, sched, graph, t, nil, false, true, validationQueue)
			if err != nil {
				return fmt.Errorf("failed in schedule %s: %w", sched.path.MaybeToWD(ctx, targetPath(ctx, graph, t)), err)
			}
		}
	}
	return nil
}

// DependencyCycleError is error type for dependency cycle.
type DependencyCycleError struct {
	Targets []string
}

func (d DependencyCycleError) Error() string {
	return fmt.Sprintf("dependency cycle: %s", strings.Join(d.Targets, " -> "))
}

// scheduleTarget schedules a build plan for target, which is required to next StepDef, from graph into sched.
// validationOnly reports whether the targets reach target only through validations.
// It also returns validationQueue updated while scheduling.
func scheduleTarget(ctx context.Context, sched *scheduler, graph Graph, target Target, next StepDef, ignore, validationOnly bool, validationQueue []Target) ([]Target, error) {
	targets := sched.plan.targets
	scanState := targets[target].scan
	switch scanState {
	case scanStateNotVisited:
		targets[target].scan = scanStateVisiting
		defer func() {
			if ignore {
				targets[target].scan = scanStateIgnored
				clog.Infof(ctx, "scan state ignore target %s", targetPath(ctx, graph, target))
				return
			}
			if log.V(1) {
				clog.Infof(ctx, "scan state done target %s", targetPath(ctx, graph, target))
			}
			targets[target].scan = scanStateDone
		}()
	case scanStateVisiting:
		return validationQueue, DependencyCycleError{
			Targets: []string{sched.path.MaybeToWD(ctx, targetPath(ctx, graph, target))},
		}
	case scanStateIgnored:
		if ignore {
			return validationQueue, nil
		}
		clog.Infof(ctx, "need to scan ignored target %s", targetPath(ctx, graph, target))
		targets[target].scan = scanStateVisiting
		defer func() {
			targets[target].scan = scanStateDone
		}()

	case scanStateDone:
		return validationQueue, nil
	}
	if targets[target].source {
		if log.V(1) {
			clog.Infof(ctx, "sched target already marked: %v", targetPath(ctx, graph, target))
		}
		return validationQueue, nil
	}
	if log.V(1) {
		clog.Infof(ctx, "schedule target %v state=%v ignore:%t", targetPath(ctx, graph, target), scanState, ignore)
	}
	newEdge, err := graph.Edge(ctx, target, next)
	switch {
	case err == nil:
		// need to schedule.
	case errors.Is(err, ErrNoTarget):
		if log.V(1) {
			clog.Infof(ctx, "sched target not found? %v", targetPath(ctx, graph, target))
		}
		return validationQueue, err
	case errors.Is(err, ErrTargetIsSource):
		if log.V(1) {
			clog.Infof(ctx, "sched target is source? %v", targetPath(ctx, graph, target))
		}
		return validationQueue, sched.mark(ctx, graph, target, next)
	case errors.Is(err, ErrDuplicateStep):
		if scanState == scanStateIgnored {
			// need to check again.
			// It was ignored, but now required to generate *.h
			clog.Infof(ctx, "need to sched duplicate step for %s", targetPath(ctx, graph, target))
			break
		}
		// this step is already processed.
		if log.V(1) {
			clog.Infof(ctx, "sched duplicate step for %v", targetPath(ctx, graph, target))
		}
		return validationQueue, nil
	default:
		if log.V(1) {
			clog.Warningf(ctx, "sched error for %v: %v", target, err)
		}
		return validationQueue, err
	}
	// mark all other outputs are done, or ignored.
	defer func() {
		nextState := scanStateDone
		if ignore {
			nextState = scanStateIgnored
		}
		for _, out := range newEdge.Outputs {
			switch targets[out].scan {
			case scanStateNotVisited:
				targets[out].scan = nextState
				if log.V(1) {
					clog.Infof(ctx, "scan state %v other target %s", nextState, targetPath(ctx, graph, out))
				}
			}
		}
	}()
	// Add a back reference from targetInfo to Edge.
	targets[target].edge = newEdge

	// Add found validations to the validations queue to be scheduled later.
	validationQueue = append(validationQueue, newEdge.Validations...)
	newStep := newEdge.StepDef
	writesPhonyOutput := isPhonyOutput(newStep)
	targets[target].phonyOutput = writesPhonyOutput
	if log.V(1) {
		clog.Infof(ctx, "schedule %v inputs:%d outputs:%d", newStep, len(newEdge.Inputs), len(newEdge.Outputs))
	}
	sched.visited++
	next = newStep
	select {
	case <-ctx.Done():
		return validationQueue, fmt.Errorf("interrupted in schedule: %w", context.Cause(ctx))
	default:
	}

	if ignore && sched.prepareHeaderOnly {
		clog.Infof(ctx, "check outputs=%d for %s", len(newEdge.Outputs), targetPath(ctx, graph, target))
		// If this step generates header (even if build dependency
		// doesn't explicitly depend on the header), don't ignore this.
		// b/358693473
	outCheck:
		for _, out := range newEdge.Outputs {
			fname, err := graph.TargetPath(ctx, out)
			if err != nil {
				return validationQueue, fmt.Errorf("schedule bad target %s: %w", targetPath(ctx, graph, out), err)
			}
			switch filepath.Ext(fname) {
			case ".h", ".hxx", ".hpp", ".inc":
				clog.Infof(ctx, "need to schedule for %s", fname)
				ignore = false
				break outCheck
			}
			if log.V(1) {
				clog.Infof(ctx, "schedule %s ignore output=%s", targetPath(ctx, graph, target), fname)
			}
		}
	}
	if log.V(1) {
		clog.Infof(ctx, "target=%s ignore=%t prepareHeaderOnly=%t", targetPath(ctx, graph, target), ignore, sched.prepareHeaderOnly)
	}

	// we might not need to use depfile's dependencies to construct
	// build graph.
	// - if depfile's dependency is source file, the file already exists
	//   so no need to wait for it. doesn't change build graph.
	// - if depfile's dependency is generated file
	//   - and if it is included in step's inputs, or indirect inputs,
	//     then, it just adds redundant edge to build graph. Without
	//     the edge, step's order won't be changed, so no need to add
	//     such edge.
	//   - otherwise, it will change the build graph.
	//     it means original build graph without depfile contains
	//     missing dependencies. It would be better to fix gn/ninja's
	//     build graph, rather than mitigating here in the siso.
	step := &Step{
		def:   newStep,
		state: &stepState{},
	}
	targets[target].step = step
	orderOnlyIndex := len(newEdge.Inputs)
	inputs := slices.Concat(newEdge.Inputs, newEdge.OrderOnly)
	for i, in := range inputs {
		if targets[in].scan != scanStateDone {
			// if this target is ignored, but "in" is header,
			// then it will not ignore steps to generate "in"
			// and "in"'s inputs recursively.
			var inIgnore bool
			if ignore && sched.prepareHeaderOnly {
				fname, err := graph.TargetPath(ctx, in)
				if err != nil {
					return validationQueue, fmt.Errorf("schedule bad target %s: %w", targetPath(ctx, graph, in), err)
				}
				switch filepath.Ext(fname) {
				case ".h", ".hxx", ".hpp", ".inc":
				default:
					clog.Infof(ctx, "may ignore schedule for %s", fname)
					inIgnore = true
				}
			}
			validationQueue, err = scheduleTarget(ctx, sched, graph, in, next, inIgnore, validationOnly, validationQueue)
			if err != nil {
				if cycleErr, ok := errors.AsType[DependencyCycleError](err); ok {
					if len(cycleErr.Targets) <= 1 || cycleErr.Targets[0] != cycleErr.Targets[len(cycleErr.Targets)-1] {
						cur := sched.path.MaybeToWD(ctx, targetPath(ctx, graph, in))
						cycleErr.Targets = append(cycleErr.Targets, cur)
					}
					return validationQueue, cycleErr
				}
				if missingErr, ok := errors.AsType[MissingSourceError](err); ok {
					cur := sched.path.MaybeToWD(ctx, targetPath(ctx, graph, in))
					missingErr.Deps = append(missingErr.Deps, cur)
					return validationQueue, missingErr
				}
				return validationQueue, fmt.Errorf("schedule %s: %w", targetPath(ctx, graph, in), err)
			}
		}
		if i < orderOnlyIndex && targets[in].phonyOutput && !writesPhonyOutput {
			// non-phony_output rule can't depend on phony_output.
			// i.e. step's outputs should be phony outputs
			// phony_output is always dirty,
			// so such a non-phony output rule always rebuilds.
			return validationQueue, fmt.Errorf("schedule: non phony_output %q depends on phony_output %q", targetPath(ctx, graph, target), targetPath(ctx, graph, in))
		}
	}
	err = sched.selector.add(ctx, sched, graph, scheduledStep{
		target:         target,
		edge:           newEdge,
		step:           step,
		inputs:         inputs,
		ignore:         ignore,
		validationOnly: validationOnly,
	})
	if err != nil {
		return validationQueue, fmt.Errorf("schedule %s: %w", targetPath(ctx, graph, target), err)
	}
	return validationQueue, nil
}

// addScheduled adds st to the plan: it makes the step wait for the steps
// that produce its inputs, unless it is ignored.
func (s *scheduler) addScheduled(ctx context.Context, graph Graph, st scheduledStep) {
	targets := s.plan.targets
	step := st.step
	for _, in := range st.inputs {
		if !targets[in].source && !st.ignore {
			// If in is not marked (i.e. source), some step
			// will generate it, so need to wait for it
			// before running this step.
			//
			// If this step is ignored, no need to add the step
			// to in's wait.  Otherwise, ignored step may be
			// needed in other dependency chain, and add step
			// for that case, so step appeared several times
			// in targets[in].waits, which would run the same
			// step multiple time, and would fail with race.
			targets[in].waits = append(targets[in].waits, step)
			step.nwaits++
		}
	}
	if st.ignore {
		clog.Infof(ctx, "sched: ignore target %s", targetPath(ctx, graph, st.target))
		return
	}
	if log.V(1) {
		clog.Infof(ctx, "sched: add target %s: %s", targetPath(ctx, graph, st.target), st.edge.StepDef)
	}
	step.outputs = st.edge.Outputs
	s.addStep(ctx, step, graph, st.target)
}

// newScheduler creates new scheduler.
func newScheduler(ctx context.Context, opt schedulerOption) *scheduler {
	var prepareHeaderOnly bool
	if opt.Prepare {
		clog.Infof(ctx, "schedule: prepare mode")
		if experiments.Enabled("prepare-header-only", "prepare header only") {
			clog.Infof(ctx, "schedule: prepare header only mode")
			prepareHeaderOnly = true
		}
	}
	if opt.EnableTrace {
		clog.Infof(ctx, "schedule: enable trace")
	}
	clog.Infof(ctx, "schedule: new: targets=%d", opt.NumTargets)
	var ready priorityQueue
	heap.Init(&ready)
	targets := make([]targetInfo, opt.NumTargets)
	for i := range opt.NumTargets {
		// Default weight is 1.
		// If StepWeight is set, non-phony steps override this in addStep.
		// If the target is phony, it will be set to 0 during scheduling.
		targets[i].weight = 1
	}
	return &scheduler{
		path:   opt.Path,
		hashFS: opt.HashFS,
		plan: &plan{
			q:             make(chan *Step, 1),
			ready:         ready,
			targets:       targets,
			targetsSorted: make([]Target, 0, opt.NumTargets),
		},
		stepWeight:        opt.StepWeight,
		prepare:           opt.Prepare,
		prepareHeaderOnly: prepareHeaderOnly,
		enableTrace:       opt.EnableTrace,
		selector:          opt.Selector,
	}
}

// mark marks target (exec root relative) as source file.
// checkSources checks that the file exists once the walk over the graph is done.
func (s *scheduler) mark(ctx context.Context, graph Graph, target Target, next StepDef) error {
	fname, err := graph.TargetPath(ctx, target)
	if err != nil {
		return err
	}
	s.sources = append(s.sources, sourceFile{fname: fname, next: next})
	s.plan.targets[target].source = true
	return nil
}

// checkSources stats the marked source files, which hashfs looks up at the
// same time, and resolves those that are symlinks, as many at a time as
// forEachStat allows. It returns the error of the first missing file in
// the order of the walk.
func (s *scheduler) checkSources(ctx context.Context) error {
	fnames := make([]string, len(s.sources))
	for i, src := range s.sources {
		fnames[i] = src.fname
	}
	results := s.hashFS.StatMtimeAll(ctx, s.path.ExecRoot, fnames)
	errs := make([]error, len(results))
	forEachStat(len(results), func(i int) {
		errs[i] = s.resolveSource(ctx, fnames[i], results[i])
	})
	defer func() {
		s.sources = nil
	}()
	for i, err := range errs {
		if err == nil {
			continue
		}
		var neededBy string
		if next := s.sources[i].next; next != nil && len(next.Outputs(ctx)) > 0 {
			neededBy = s.path.MaybeToWD(ctx, next.Outputs(ctx)[0])
		}
		return MissingSourceError{
			Target:   s.path.MaybeToWD(ctx, s.sources[i].fname),
			NeededBy: neededBy,
			Err:      err,
		}
	}
	return nil
}

// forEachStat calls f for each index below n, as many at a time as the
// blocking thread share in runtimex allows, so the requests of f to a slow
// file system overlap. Each worker calls f for one contiguous range of the
// indices, in order. Neighbouring indices mostly name files in the same
// directory, and a FUSE file system looks up the names of one directory one
// after another, so workers on separate ranges wait less for each other
// than workers that take the next index in turn.
func forEachStat(n int, f func(i int)) {
	workers := min(runtimex.BlockingThreadLimit(), n)
	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			for i := n * w / workers; i < n*(w+1)/workers; i++ {
				f(i)
			}
		})
	}
	wg.Wait()
}

// resolveSource returns the error of result, the stat of the source file
// fname, or for a symlink, the error of the stat of the file it points to.
func (s *scheduler) resolveSource(ctx context.Context, fname string, result hashfs.StatResult) error {
	err := result.Err
	if err == nil && result.FileInfo.Target() != "" {
		// resolve symlink for source file.
		fsys := s.hashFS.FileSystem(ctx, s.path.ExecRoot)
		_, err = fsys.Stat(fname)
	}
	return err
}

func (s *scheduler) progressReport(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	ui.Default.PrintLines(msg)
}

// finish finishes the scheduling.
func (s *scheduler) finish(ctx context.Context, started time.Time) error {
	s.plan.mu.Lock()
	defer s.plan.mu.Unlock()

	// Propagate and accumulate weights in reverse topological order.
	for _, t := range slices.Backward(s.plan.targetsSorted) {
		curTarget := &s.plan.targets[t]
		// Downstream steps may consume any sibling output in edge.Outputs,
		// accumulating criticalPathWeight (which already includes
		// outTarget.weight) onto that sibling rather than t. Including
		// outTarget.weight in max also seeds terminal steps that have no
		// downstream consumers (criticalPathWeight == 0).
		var cpw int
		for _, out := range curTarget.edge.Outputs {
			outTarget := &s.plan.targets[out]
			cpw = max(cpw, outTarget.criticalPathWeight, outTarget.weight)
		}
		curTarget.criticalPathWeight = cpw
		if curTarget.step != nil {
			curTarget.step.weight = cpw
		}
		for _, in := range append(curTarget.edge.Inputs, curTarget.edge.OrderOnly...) {
			inTarget := &s.plan.targets[in]
			if inTarget.source {
				continue
			}
			inTarget.criticalPathWeight = max(inTarget.criticalPathWeight, addCriticalPathWeight(curTarget.criticalPathWeight, inTarget.weight))
			if inTarget.step != nil {
				inTarget.step.weight = inTarget.criticalPathWeight
			}
		}
		step := curTarget.step
		if step != nil && step.ReadyToRun("", Target(0)) {
			if log.V(1) {
				clog.Infof(ctx, "step state: %s ready to run", step.String())
			}
			s.plan.addReady(step)
		}
	}

	// free up s.plan.targetsSorted since it's not necessary anymore.
	s.plan.targetsSorted = nil

	s.plan.pushReadyUnlocked()
	nready := len(s.plan.q) + len(s.plan.ready)
	npendings := s.plan.npendings
	err := s.outDirs.wait(ctx, s.hashFS.OS)
	d := time.Since(started)
	clog.Infof(ctx, "schedule finish pending:%d+ready:%d (node:%d edge:%d) in %s", npendings, nready, len(s.plan.targets), s.visited, d)
	if d < ui.DurationThreshold {
		return err
	}
	s.progressReport("%6s schedule pending:%d+ready:%d (node:%d edge:%d)\n", ui.FormatDuration(d), npendings, nready, len(s.plan.targets), s.visited)
	return err
}

func addCriticalPathWeight(a, b int) int {
	if a == math.MaxInt || b == math.MaxInt || (b > 0 && a > math.MaxInt-b) {
		return math.MaxInt
	}
	return a + b
}

// addStep adds a Step to the scheduler.
// This is called before finish().
func (s *scheduler) addStep(ctx context.Context, step *Step, graph Graph, target Target) {
	s.plan.mu.Lock()
	defer s.plan.mu.Unlock()
	defer func() {
		if time.Since(s.lastProgress) < 1*time.Second {
			return
		}
		nready := len(s.plan.q) + len(s.plan.ready)
		npendings := s.plan.npendings
		s.progressReport("schedule pending:%d+ready:%d (node:%d edge:%d)", npendings, nready, len(s.plan.targets), s.visited)
		s.lastProgress = time.Now()
	}()
	s.total++
	step.idnum = s.total
	s.plan.targetsSorted = append(s.plan.targetsSorted, target)
	if step.def.IsPhony() {
		// It turned out that the step is phony, which doesn't have any weight.
		for _, output := range step.outputs {
			s.plan.targets[output].weight = 0
		}
	} else {
		stepWeight := 1
		if s.stepWeight != nil {
			stepWeight = max(s.stepWeight(step), 1)
		}
		// don't add output for phony targets. https://crbug.com/1517575
		for _, output := range step.outputs {
			s.plan.targets[output].output = true
			s.plan.targets[output].weight = stepWeight
			s.outDirs.ensure(s.selector.outputPath(targetPath(ctx, graph, output)))
		}
	}
	if log.V(1) {
		clog.Infof(ctx, "pending to run: %s (waits: %d)", step, step.NumWaits())
	}
	s.plan.npendings++
}

type planStats struct {
	npendings int
	nready    int
}

func (p *plan) stats() planStats {
	p.mu.Lock()
	defer p.mu.Unlock()
	return planStats{
		npendings: p.npendings,
		nready:    len(p.q) + len(p.ready),
	}
}

// pushReady pushes a ready step to q.
// This function is called after planning is done.
func (p *plan) pushReady() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.pushReadyUnlocked()
}

// pushReadyUnlocked pushes the highest priority step from ready pool to q.
// This function should be called with mutex held.
func (p *plan) pushReadyUnlocked() {
	if len(p.ready) == 0 {
		return
	}
	select {
	case p.q <- p.ready[0]:
		sent := heap.Pop(&p.ready).(*Step)
		sent.queueDuration = time.Since(sent.queueTime)
	default:
	}
}

// addReady adds a step to ready pool.
// This function should be called with mutex held.
func (p *plan) addReady(s *Step) {
	s.queueTime = time.Now()
	s.queueSize = len(p.ready)
	heap.Push(&p.ready, s)
	p.npendings--
}

func (p *plan) hasReady() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.q) > 0 || len(p.ready) > 0
}

// completeStep updates waiting pools and pushes unblocked steps to ready pool.
func (p *plan) completeStep(ctx context.Context, step *Step) {
	outs := step.outputs
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.closed {
		clog.Infof(ctx, "build already finished. nothing triggers")
		return
	}

	// Unblock waiting steps and send them to the queue if they are ready.
	npendings := p.npendings
	nready := 0
	for _, out := range outs {
		if log.V(1) {
			clog.Infof(ctx, "done %v", out)
		}
		i := 0
		for _, s := range p.targets[out].waits {
			prevProcessed := step.String()
			if step.metrics.skip || step.def.IsPhony() {
				prevProcessed = step.prevStepID
			}
			if s.ReadyToRun(prevProcessed, out) {
				nready++
				if log.V(1) {
					clog.Infof(ctx, "step state: %s ready to run %q", s.String(), s.def.Outputs(ctx)[0])
				}
				p.addReady(s)
				continue
			}
			p.targets[out].waits[i] = s
			i++
		}
		for j := i; j < len(p.targets[out].waits); j++ {
			p.targets[out].waits[j] = nil
		}
		if i == 0 {
			p.targets[out].waits = nil
			continue
		}
		p.targets[out].waits = p.targets[out].waits[:i]
	}
	if log.V(1) {
		if nready > 0 {
			clog.Infof(ctx, "trigger %d. pendings %d -> %d", nready, npendings, p.npendings)
		} else {
			clog.Infof(ctx, "zero-trigger outs=%v", outs)
		}
	}
	p.pushReadyUnlocked()
	if len(p.ready) == 0 && p.npendings == 0 && !p.closed {
		p.closed = true
		clog.Infof(ctx, "no step in pending. closing q")
		close(p.q)
	}
}

func (p *plan) dump(ctx context.Context, graph Graph) {
	p.mu.Lock()
	defer p.mu.Unlock()
	clog.Infof(ctx, "queue = %d pendings=%d", len(p.q), p.npendings)
	clog.Infof(ctx, "closed=%t", p.closed)
	var steps []*Step
	seen := make(map[*Step]bool)
	waits := make(map[string]bool)
	ready := make([]string, 0, len(p.ready))
	for _, s := range p.ready {
		ready = append(ready, s.String())
		seen[s] = true
		steps = append(steps, s)
	}
	waitTargets := 0
	clog.Infof(ctx, "ready=%q", ready)
	for node, ti := range p.targets {
		ws := ti.waits
		if len(ws) > 0 {
			waitTargets++
		}
		path, err := graph.TargetPath(ctx, Target(node))
		if err != nil {
			clog.Warningf(ctx, "invalid node %v: %v", node, err)
			continue
		}
		waits[path] = true
		for _, s := range ws {
			if seen[s] {
				continue
			}
			seen[s] = true
			steps = append(steps, s)
		}
	}
	for _, s := range steps {
		for _, o := range s.def.Outputs(ctx) {
			if !waits[o] {
				clog.Infof(ctx, "step %s output:%s no trigger", s, o)
				continue
			}
			delete(waits, o)
		}
	}
	outs := make([]string, 0, len(waits))
	for out := range waits {
		outs = append(outs, out)
	}
	sort.Strings(outs)
	clog.Infof(ctx, "waits=%d no-trigger=%d", waitTargets, len(outs))
	clog.Infof(ctx, "no steps will trigger %q", outs)
}

func suggestTargets(ctx context.Context, sched *scheduler, graph Graph, args ...string) []string {
	rel, err := filepath.Rel(filepath.Join(sched.path.ExecRoot, sched.path.Dir), sched.path.ExecRoot)
	if err != nil {
		clog.Warningf(ctx, "failed to get rel to exec root: %v", err)
		return nil
	}
	var suggests []string
	for _, arg := range args {
		_, err := graph.Targets(ctx, arg)
		if err == nil {
			// this target is ok as is.
			suggests = append(suggests, arg)
			continue
		}
		target := strings.TrimSuffix(arg, "^")
		_, err = sched.hashFS.Stat(ctx, sched.path.ExecRoot, filepath.Join(sched.path.Dir, target))
		if err == nil {
			// just missing ^?
			target := filepath.ToSlash(target) + "^"
			_, err = graph.Targets(ctx, target)
			if err == nil {
				suggests = append(suggests, target)
				continue
			}
		}
		_, err = sched.hashFS.Stat(ctx, sched.path.ExecRoot, target)
		if err == nil {
			// wrong relative dir?
			target := filepath.ToSlash(filepath.Join(rel, target) + "^")
			_, err = graph.Targets(ctx, target)
			if err == nil {
				suggests = append(suggests, target)
				continue
			}
		}
		t, err := graph.SpellcheckTarget(target)
		if err == nil {
			suggests = append(suggests, t)
			continue
		}
		t, err = graph.SpellcheckTarget(filepath.Join(rel, target))
		if err == nil {
			suggests = append(suggests, t+"^")
			continue
		}
	}
	return suggests
}

// prepare all output directories for local process and reproxy,
// to minimize mkdir operations.
// if we create out dirs before each action concurrently,
// need to check the dir many times and worry about race.
// run lists the directories while the plan is built, and wait creates
// them many at a time.
// TODO: remove this once generator makes sure out dirs in gen time.
// gn: https://crbug.com/gn/461698357
// soong: b/461917619
type ensureOutDirs struct {
	req       chan string
	done      chan error
	err       error
	knownDirs map[string]struct{}
	// newDirs are the directories to create, each once, in the order of
	// the first request for each.
	newDirs []string
}

func (e *ensureOutDirs) init() {
	e.req = make(chan string, 1000)
	e.done = make(chan error)
	e.knownDirs = make(map[string]struct{})
}

func (e *ensureOutDirs) run(ctx context.Context, path *Path) {
	defer func() {
		e.done <- e.err
	}()
	for {
		select {
		case <-ctx.Done():
			e.err = context.Cause(ctx)
			return
		case fname, ok := <-e.req:
			if !ok {
				return
			}
			dir := filepath.ToSlash(filepath.Dir(fname))
			if !filepath.IsAbs(dir) {
				dir = filepath.ToSlash(filepath.Join(path.ExecRoot, dir))
			}
			_, found := e.knownDirs[dir]
			if found {
				continue
			}
			e.newDirs = append(e.newDirs, dir)
			e.knownDirs[dir] = struct{}{}
			dir = filepath.ToSlash(filepath.Dir(dir))
			for {
				_, found := e.knownDirs[dir]
				if found {
					break
				}
				e.knownDirs[dir] = struct{}{}
				pdir := filepath.ToSlash(filepath.Dir(dir))
				if pdir == dir {
					break
				}
				dir = pdir
			}
		}
	}
}

func (e *ensureOutDirs) ensure(fname string) {
	e.req <- fname
}

// wait returns once run has listed the directories of all requests, and
// then creates them.
func (e *ensureOutDirs) wait(ctx context.Context, ofs *osfs.OSFS) error {
	close(e.req)
	if err := <-e.done; err != nil {
		return err
	}
	dirs := deepestDirs(e.newDirs)
	errs := make([]error, len(dirs))
	started := time.Now()
	workers, err := throughput.Run(ctx, "create output dirs", len(dirs), func(ctx context.Context, i int) error {
		errs[i] = ofs.MkdirAll(ctx, dirs[i], 0755)
		return errs[i]
	})
	// Which creation fails first depends on timing. The error of the
	// directory requested first is returned, so the same failing
	// directories always give the same error.
	if err := cmp.Or(append(errs, err)...); err != nil {
		return err
	}
	clog.Infof(ctx, "create output dirs %d in %s workers=%d", len(dirs), time.Since(started), workers)
	return nil
}

// deepestDirs returns the directories of dirs that are not a parent of
// another directory of dirs, in their order in dirs. os.MkdirAll of the
// returned directories creates all of dirs.
func deepestDirs(dirs []string) []string {
	parents := make(map[string]struct{})
	for _, dir := range dirs {
		for {
			pdir := filepath.ToSlash(filepath.Dir(dir))
			if _, found := parents[pdir]; found || pdir == dir {
				break
			}
			parents[pdir] = struct{}{}
			dir = pdir
		}
	}
	return slices.DeleteFunc(slices.Clone(dirs), func(dir string) bool {
		_, found := parents[dir]
		return found
	})
}
