// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package build

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"slices"
)

// deltaVerdict is the decision on a step of a build that selects its steps
// by a deltaMembership.
type deltaVerdict struct{ name string }

var (
	// deltaVerdictDelta: the step is in the delta.
	deltaVerdictDelta = deltaVerdict{"delta"}
	// deltaVerdictOutside: the step is outside the delta. In a delta
	// build, it is also current in the base build.
	deltaVerdictOutside = deltaVerdict{"outside"}
	// deltaVerdictNeedsBase: the step is outside the delta, and not
	// current in the base build.
	deltaVerdictNeedsBase = deltaVerdict{"needs base"}
	// deltaVerdictReadsNeedsBase: the step is outside the delta, and
	// reads an output of a step that the base build has to build first.
	deltaVerdictReadsNeedsBase = deltaVerdict{"reads needs base"}
)

// needsBase reports whether the base build has to build the step, or a
// step whose outputs it reads, before the delta build runs.
func (v deltaVerdict) needsBase() bool {
	return v == deltaVerdictNeedsBase || v == deltaVerdictReadsNeedsBase
}

// deltaReason is why the rule of a deltaMembership decides on a step.
type deltaReason interface {
	// verdict returns the verdict on a step that the rule decides on
	// for this reason.
	verdict() deltaVerdict
	// explain writes the reason into w for the step whose first output
	// is outname, relative to the working directory.
	explain(ctx context.Context, w io.Writer, path *Path, outname string)
}

// refersToVariable: the command or the rspfile content of the step refers
// to variable, a delta variable.
type refersToVariable struct{ variable string }

// readsDeltaOutput: the step reads input, an output of a step in the
// delta.
type readsDeltaOutput struct{ input string }

// readsNeedsBaseOutput: the step reads input, an output of a step that the
// base build has to build first.
type readsNeedsBaseOutput struct{ input string }

func (refersToVariable) verdict() deltaVerdict     { return deltaVerdictDelta }
func (readsDeltaOutput) verdict() deltaVerdict     { return deltaVerdictDelta }
func (readsNeedsBaseOutput) verdict() deltaVerdict { return deltaVerdictReadsNeedsBase }

// deltaMembership decides which steps of a graph are in the delta. A step
// is in the delta when its command or its rspfile content refers to one of
// the delta variables, directly or through the bindings and variables that
// they refer to, or when it reads an output of a step in the delta. A step
// that the targets reach only through validations is in the delta only
// when it refers to a delta variable or reads an output of another such
// step in the delta, so a validation of a step in the delta stays with
// the base build. The files that a step reads are its trigger inputs and
// its recorded deps, or its inputs and order-only inputs while it has no
// recorded deps. A step outside the delta that reads an output of a step
// that the base build has to build first follows that step.
//
// The build that prepares a delta build and the delta build itself both
// select their steps by it, so both split the graph alike.
type deltaMembership struct {
	path      *Path
	variables DeltaVariables

	// steps are the steps that the walks over the graph handed over, in
	// the order of the walks, and levels are their levels.
	steps  []scheduledStep
	levels stepLevels
	// writers are the indexes in steps of the steps that write each
	// output.
	writers map[string]int
	// verdicts are the verdicts on the steps decided so far, by their
	// indexes in steps.
	verdicts map[int]deltaVerdict
}

func newDeltaMembership(path *Path, variables DeltaVariables) *deltaMembership {
	return &deltaMembership{
		path:      path,
		variables: variables,
		levels:    newStepLevels(),
		writers:   make(map[string]int),
		verdicts:  make(map[int]deltaVerdict),
	}
}

// add records st, a step that the walk over the graph handed over.
func (m *deltaMembership) add(ctx context.Context, st scheduledStep) {
	i := len(m.steps)
	m.levels.add(i, st)
	m.steps = append(m.steps, st)
	for _, out := range st.edge.StepDef.Outputs(ctx) {
		m.writers[out] = i
	}
}

// selectSteps decides on every step, level after level. It decides on the
// steps of one level as many at a time as forEachStat allows, and then
// hands each of them to record in the order of the walk, so the steps of
// the next level read their verdicts. A step that the rule decides on gets
// the verdict of its reason. outside gives the verdict on every other step.
// record receives the verdict on the step with index i, with its reason,
// or with a nil reason for a step that the rule leaves to outside.
func (m *deltaMembership) selectSteps(ctx context.Context, graph Graph, outside func(i int) (deltaVerdict, error), record func(i int, verdict deltaVerdict, reason deltaReason) error) error {
	type decision struct {
		verdict deltaVerdict
		reason  deltaReason
	}
	wrap := func(i int, err error) error {
		return fmt.Errorf("schedule %s: %w", targetPath(ctx, graph, m.steps[i].target), err)
	}
	return forEachLevel(m.levels, func(i int) (decision, error) {
		reason, err := m.selectByRule(ctx, i)
		switch {
		case err != nil:
			return decision{}, wrap(i, err)
		case reason != nil:
			return decision{verdict: reason.verdict(), reason: reason}, nil
		}
		verdict, err := outside(i)
		if err != nil {
			return decision{}, wrap(i, err)
		}
		return decision{verdict: verdict}, nil
	}, func(i int, d decision) error {
		m.verdicts[i] = d.verdict
		err := record(i, d.verdict, d.reason)
		if err != nil {
			return wrap(i, err)
		}
		return nil
	})
}

// selectByRule returns the reason for which the rule decides on the step
// with index i, or nil when the rule leaves the step to the caller. It
// fails when the step reads an output of another step that the walk
// handed over and that has no verdict yet, because the graph does not
// order that step before it.
func (m *deltaMembership) selectByRule(ctx context.Context, i int) (deltaReason, error) {
	def := m.steps[i].edge.StepDef
	variable, ok, err := def.RefersTo(m.variables.names)
	if err != nil {
		return nil, err
	}
	if ok {
		return refersToVariable{variable: variable}, nil
	}
	inputs, err := readInputs(ctx, def)
	if err != nil {
		return nil, err
	}
	var needsBase deltaReason
	for in := range inputs {
		writer, ok := m.writers[in]
		if !ok || writer == i {
			continue
		}
		verdict, ok := m.verdicts[writer]
		switch {
		case !ok:
			return nil, UnorderedReadError{
				Reader: m.firstOutput(ctx, i),
				Input:  m.path.MaybeToWD(ctx, in),
				Writer: m.firstOutput(ctx, writer),
			}
		case verdict == deltaVerdictDelta && m.joinsDeltaOf(i, writer):
			return readsDeltaOutput{input: in}, nil
		case verdict.needsBase() && needsBase == nil:
			needsBase = readsNeedsBaseOutput{input: in}
		}
	}
	return needsBase, nil
}

// joinsDeltaOf reports whether the step with index reader is in the delta
// for reading an output of the step with index writer, a step in the
// delta. A step that the targets reach only through validations joins only
// the delta of another such step.
func (m *deltaMembership) joinsDeltaOf(reader, writer int) bool {
	return !m.steps[reader].validationOnly || m.steps[writer].validationOnly
}

// firstOutput returns the first output of the step with index i, relative
// to the working directory.
func (m *deltaMembership) firstOutput(ctx context.Context, i int) string {
	return m.path.MaybeToWD(ctx, m.steps[i].edge.StepDef.Outputs(ctx)[0])
}

// readInputs returns the files that the command of def reads: its trigger
// inputs and its recorded deps. When its deps are missing, as before its
// first run, or stale, as when its output is gone, its inputs and its
// order-only inputs stand in for them.
func readInputs(ctx context.Context, def StepDef) (iter.Seq[string], error) {
	reads, depsRecorded, err := recordedReads(ctx, def)
	switch {
	case err != nil:
		return nil, err
	case !depsRecorded:
		return slices.Values(def.Inputs(ctx)), nil
	}
	return reads, nil
}

// recordedReads returns the trigger inputs and the recorded deps of def,
// and whether def has deps that still describe its output. Its deps are
// missing before its first run and stale once its output no longer matches
// them, and then the result has only its trigger inputs.
func recordedReads(ctx context.Context, def StepDef) (reads iter.Seq[string], depsRecorded bool, err error) {
	deps, err := def.DepInputs(ctx)
	switch {
	case errors.Is(err, ErrMissingDeps), errors.Is(err, ErrStaleDeps):
		return slices.Values(def.TriggerInputs(ctx)), false, nil
	case err != nil:
		return nil, false, fmt.Errorf("could not read the deps: %w", err)
	}
	return appendSeq(def.TriggerInputs(ctx), deps), true, nil
}

// UnorderedReadError is an error of a build that selects the steps of a
// delta when a step reads an output of another step that the graph does
// not order before it, so the verdict on the other step is not known yet.
type UnorderedReadError struct {
	// Reader is the first output of the step that reads Input, Writer
	// the first output of the step that writes it. All are relative to
	// the working directory.
	Reader, Input, Writer string
}

func (e UnorderedReadError) Error() string {
	return fmt.Sprintf("%s reads %s, an output of %s, without depending on that step, so its place in the delta is not known. "+
		"The build graph has to list %s as an input of %s", e.Reader, e.Input, e.Writer, e.Input, e.Reader)
}
