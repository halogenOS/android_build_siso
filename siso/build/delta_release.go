// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package build

import (
	"context"
	"fmt"
	"runtime"
	"runtime/debug"
	"runtime/metrics"

	"go.chromium.org/build/siso/o11y/clog"
)

// dropStepsOutsideDelta drops what only the steps outside the delta need,
// once finish has added the steps of the delta to the plan of sched: their
// steps and edges in the plan, the steps of the walk and their selection,
// and the parts of graph that the steps of the delta do not need. The plan
// and the steps of the delta then refer to the kept targets by their new
// ids. It returns the freed memory to the OS. It fails when the graph
// keeps no node for a target of the steps of the delta.
func (d *deltaRun) dropStepsOutsideDelta(ctx context.Context, sched *scheduler, graph Graph) error {
	inDelta := d.stepsInDelta()
	if len(inDelta) == 0 {
		return nil
	}
	runtime.GC()
	before, beforeMeasured := heapObjectBytes()
	defs := make([]StepDef, len(inDelta))
	for i, st := range inDelta {
		defs[i] = st.edge.StepDef
	}
	newTargets, ok := graph.KeepOnly(ctx, defs)
	if !ok {
		return nil
	}
	for _, st := range d.steps {
		if !st.inDelta {
			target := &sched.plan.targets[st.target]
			target.step, target.edge = nil, nil
		}
	}
	err := renumberPlan(sched.plan, inDelta, newTargets)
	if err != nil {
		return err
	}
	d.steps, d.membership = nil, nil
	debug.FreeOSMemory()
	after, afterMeasured := heapObjectBytes()
	if !beforeMeasured || !afterMeasured {
		clog.Infof(ctx, "kept %d steps of the delta and dropped the rest of the graph; the runtime reports no heap object bytes", len(inDelta))
		return nil
	}
	clog.Infof(ctx, "kept %d steps of the delta and dropped the rest of the graph: heap objects %s before, %s after", len(inDelta), before, after)
	return nil
}

// renumberPlan gives the targets of p the ids in newTargets, which has the
// new id of each target that p keeps, and makes steps, the steps in the
// delta, and their edges refer to the targets by them. It fails when
// newTargets has no id for one of their targets.
func renumberPlan(p *plan, steps []*deltaStep, newTargets map[Target]Target) error {
	targets := make([]targetInfo, len(newTargets)+1)
	for old, renumbered := range newTargets {
		targets[renumbered] = p.targets[old]
	}
	p.targets = targets
	var err error
	p.targetsSorted, err = renumberTargets(p.targetsSorted, newTargets)
	if err != nil {
		return err
	}
	edges := make(map[*Edge]bool)
	for _, st := range steps {
		st.step.outputs, err = renumberTargets(st.step.outputs, newTargets)
		if err != nil {
			return err
		}
		edges[st.edge] = true
	}
	for edge := range edges {
		for _, edgeTargets := range []*[]Target{&edge.Inputs, &edge.OrderOnly, &edge.Outputs, &edge.Validations} {
			*edgeTargets, err = renumberTargets(*edgeTargets, newTargets)
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// renumberTargets returns targets by their ids in newTargets. It fails
// when newTargets has no id for one of them.
func renumberTargets(targets []Target, newTargets map[Target]Target) ([]Target, error) {
	renumbered := make([]Target, len(targets))
	for i, target := range targets {
		id, ok := newTargets[target]
		if !ok {
			return nil, fmt.Errorf("could not renumber target %d of the steps of the delta: the graph kept no node for it", target)
		}
		renumbered[i] = id
	}
	return renumbered, nil
}

// heapObjectBytes returns the bytes that the objects in the Go heap take,
// and false when the runtime does not report them.
func heapObjectBytes() (numBytes, bool) {
	sample := []metrics.Sample{{Name: heapObjectsMetric}}
	metrics.Read(sample)
	if sample[0].Value.Kind() != metrics.KindUint64 {
		return 0, false
	}
	return numBytes(sample[0].Value.Uint64()), true
}
