// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package build

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"go.chromium.org/build/siso/hashfs"
)

// DeltaTargets are the targets of a later delta build: the listed targets,
// or the default targets of the graph when the list is empty.
type DeltaTargets struct {
	targets []string
}

// ParseDeltaTargets returns the delta targets in value, a comma-separated
// list of targets, or the default targets when value is empty. It fails
// when the list contains an empty target.
func ParseDeltaTargets(value string) (DeltaTargets, error) {
	if value == "" {
		return DeltaTargets{}, nil
	}
	targets := strings.Split(value, ",")
	if slices.Contains(targets, "") {
		return DeltaTargets{}, fmt.Errorf("the delta targets %q contain an empty target", value)
	}
	return DeltaTargets{targets: targets}, nil
}

// DeltaPreparationOptions configures a build that prepares a delta build
// on the same graph. Besides the steps that its own targets need, the
// build runs every step outside the delta (see deltaMembership) that the
// targets of the delta build need, so the delta build finds them current.
// It leaves out the steps in the delta that only the targets of the delta
// build need.
type DeltaPreparationOptions struct {
	targets   DeltaTargets
	variables DeltaVariables
}

var _ DeltaMode = (*DeltaPreparationOptions)(nil)

// NewDeltaPreparationOptions returns the options of a build that prepares
// a delta build of targets with variables.
func NewDeltaPreparationOptions(targets DeltaTargets, variables DeltaVariables) *DeltaPreparationOptions {
	return &DeltaPreparationOptions{
		targets:   targets,
		variables: variables,
	}
}

// DeltaBuild returns the delta build that o prepares, as the state of the
// build records it.
func (o *DeltaPreparationOptions) DeltaBuild() hashfs.DeltaBuild {
	return hashfs.DeltaBuild{Targets: o.targets.targets, Variables: o.variables.names}
}

// CheckWriteDir accepts every dir, as the build writes where a regular
// build writes.
func (o *DeltaPreparationOptions) CheckWriteDir(string) error { return nil }

// ContinuesBaseBuild reports false, as the build that prepares a delta
// build is a base build itself.
func (o *DeltaPreparationOptions) ContinuesBaseBuild() bool { return false }

func (o *DeltaPreparationOptions) newSelector(ctx context.Context, b *Builder) stepSelector {
	return &deltaPreparer{
		targets:    o.targets,
		membership: newDeltaMembership(b.path, o.variables),
	}
}

// deltaPreparer selects the steps of a build that prepares a delta build.
type deltaPreparer struct {
	targets    DeltaTargets
	membership *deltaMembership
}

var _ stepSelector = (*deltaPreparer)(nil)

// add records st for finish.
func (p *deltaPreparer) add(ctx context.Context, sched *scheduler, graph Graph, st scheduledStep) error {
	p.membership.add(ctx, st)
	return nil
}

// finish walks the graph from the targets of the delta build once the
// walk from the targets of the build is done, and selects the steps in the
// delta level after level, as the delta build does. It adds to the plan of
// sched every step that the targets of the build need, and every other
// step that is outside the delta. It marks the outputs of the steps that
// it leaves out as sources before it adds any step, so no step waits for
// one of them.
func (p *deltaPreparer) finish(ctx context.Context, sched *scheduler, graph Graph) error {
	own := len(p.membership.steps)
	targets, err := resolveTargets(ctx, sched, graph, p.targets.targets...)
	if err != nil {
		return fmt.Errorf("could not resolve the delta targets: %w", err)
	}
	err = walkTargets(ctx, sched, graph, targets)
	if err != nil {
		return fmt.Errorf("could not walk the delta targets: %w", err)
	}
	err = sched.checkSources(ctx)
	if err != nil {
		return fmt.Errorf("could not check the sources of the delta targets: %w", err)
	}

	leftOut := make([]bool, len(p.membership.steps))
	err = p.membership.selectSteps(ctx, graph, func(int) (deltaVerdict, error) {
		return deltaVerdictOutside, nil
	}, func(i int, verdict deltaVerdict, _ deltaReason) error {
		leftOut[i] = i >= own && verdict == deltaVerdictDelta
		return nil
	})
	if err != nil {
		return err
	}
	for i, st := range p.membership.steps {
		if leftOut[i] {
			for _, out := range st.edge.Outputs {
				sched.plan.targets[out].source = true
			}
		}
	}
	for i, st := range p.membership.steps {
		if !leftOut[i] {
			sched.addScheduled(ctx, graph, st)
		}
	}
	return nil
}

func (p *deltaPreparer) outputPath(fname string) string { return fname }

func (p *deltaPreparer) beforeSteps(context.Context) error { return nil }

func (p *deltaPreparer) prepareStep(context.Context, *Step) error { return nil }

func (p *deltaPreparer) afterSteps() error { return nil }
