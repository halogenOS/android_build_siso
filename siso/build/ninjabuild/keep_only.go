// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package ninjabuild

import (
	"context"

	"go.chromium.org/build/siso/build"
	"go.chromium.org/build/siso/o11y/clog"
	"go.chromium.org/build/siso/toolsupport/ninjautil"
)

var _ build.Graph = (*Graph)(nil)

// KeepOnly keeps of g what steps, the steps that the build runs, need, and
// drops the rest of the graph and the recorded deps of the base build of a
// delta build. It keeps the edges of the steps and of the steps that
// needed them, which their backtraces name, and the edges that the
// expanded inputs of the steps read: the phony edges that their inputs go
// through, and the edges whose edge rules an expansion may read in any
// order of the rule checks. It keeps
// the whole graph when a step reads the graph upstream of it, or when a
// step is not a step of g. After it, only steps relocated by a delta build
// run, which read relocatedDeps.
func (g *Graph) KeepOnly(ctx context.Context, steps []build.StepDef) (map[build.Target]build.Target, bool) {
	defs := make([]*StepDef, len(steps))
	var commands []*StepDef
	checksInputDeps := build.ChecksInputDeps()
	for i, step := range steps {
		def, ok := step.(*StepDef)
		if !ok {
			clog.Infof(ctx, "keep the whole graph, as the step of %s is a %T, not a step of the Ninja graph", step.FirstOutput(), step)
			return nil, false
		}
		defs[i] = def
		if def.edge.IsPhony() {
			continue
		}
		rule, _ := g.globals.stepConfig.Lookup(ctx, g.globals.path, def.edge)
		if checksInputDeps || rule.IndirectInputs.enabled() {
			clog.Infof(ctx, "keep the whole graph, as %s reads the graph upstream of it: indirect inputs %t, deps checked against it %t", def.FirstOutput(), rule.IndirectInputs.enabled(), checksInputDeps)
			return nil, false
		}
		// The step runs with the rule of the config, or with no rule
		// when the check of another step dropped its edge rule first.
		withRule := *def
		withRule.rule = rule
		commands = append(commands, def, &withRule)
	}
	kept, notInGraph := collectNextChains(defs)
	if notInGraph != nil {
		clog.Infof(ctx, "keep the whole graph, as the step of %s that needs a step of the delta is a %T, not a step of the Ninja graph", notInGraph.FirstOutput(), notInGraph)
		return nil, false
	}
	needed := edgeSet{has: make(map[*ninjautil.Edge]bool)}
	for _, def := range kept {
		needed.add(def.edge)
	}
	for _, command := range commands {
		command.expandInputs(ctx, accumulateEveryRule, needed.add)
	}
	nstate, edgeCopies, nodeCopies := g.globals.nstate.Subgraph(needed.edges)
	for _, def := range kept {
		def.edge = edgeCopies[def.edge]
		def.deps, def.deperr = nil, nil
	}
	g.visited = nil
	g.globals.switchToSubgraph(ctx, nstate, edgeCopies)
	newTargets := make(map[build.Target]build.Target, len(nodeCopies))
	for node, copied := range nodeCopies {
		newTargets[build.Target(node.ID())] = build.Target(copied.ID())
	}
	return newTargets, true
}

// collectNextChains returns steps and the steps that needed them in turn,
// as Next names them, each once. It returns the first step of a chain that
// is not a step of the Ninja graph in place of them, when there is one.
func collectNextChains(steps []*StepDef) ([]*StepDef, build.StepDef) {
	seen := make(map[*StepDef]bool)
	var chains []*StepDef
	for _, def := range steps {
		for step := def; !seen[step]; {
			seen[step] = true
			chains = append(chains, step)
			if step.next == nil {
				break
			}
			next, ok := step.next.(*StepDef)
			if !ok {
				return nil, step.next
			}
			step = next
		}
	}
	return chains, nil
}

// edgeSet is a set of edges in the order they were added.
type edgeSet struct {
	has   map[*ninjautil.Edge]bool
	edges []*ninjautil.Edge
}

func (s *edgeSet) add(edge *ninjautil.Edge) {
	if s.has[edge] {
		return
	}
	s.has[edge] = true
	s.edges = append(s.edges, edge)
}

// accumulateEveryRule lets every edge rule that an expansion reads
// accumulate inputs, so the expansion adds the inputs of each one, which
// an expansion at run time may reach in any order of the rule checks.
func accumulateEveryRule(*edgeRule) (replace, accumulate bool) {
	return false, true
}

// switchToSubgraph makes g use nstate, which holds edgeCopies, the copies
// of the edges that stay, and drops what the other edges needed.
func (g *globals) switchToSubgraph(ctx context.Context, nstate *ninjautil.State, edgeCopies map[*ninjautil.Edge]*ninjautil.Edge) {
	edgeRules := make([]edgeRuleHolder, nstate.NumNodes())
	for edge, copied := range edgeCopies {
		for i, out := range edge.Outputs() {
			if er := g.edgeRules[out.ID()].get(); er != nil {
				er.edge = copied
				edgeRules[copied.Outputs()[i].ID()].set(er)
			}
		}
	}
	oldPhony := g.phony
	g.nstate = nstate
	g.targetPaths = make([]string, nstate.NumNodes())
	g.phony = make(map[string]bool)
	for _, node := range nstate.AllNodes() {
		if path := g.targetPath(node); oldPhony[path] {
			g.phony[path] = true
		}
	}
	for _, copied := range edgeCopies {
		for solib := range edgeSolibs(copied) {
			if path := g.path.MaybeFromWD(ctx, solib); oldPhony[path] {
				g.phony[path] = true
			}
		}
	}
	g.commandDigests = newCommandDigests()
	g.deps = nil
	g.edgeRules = edgeRules
	g.gnTargets = rekeyToCopies(g.gnTargets, edgeCopies)
}

// rekeyToCopies returns the entries of m whose edges copies has, under
// the copies.
func rekeyToCopies[V any](m map[*ninjautil.Edge]V, copies map[*ninjautil.Edge]*ninjautil.Edge) map[*ninjautil.Edge]V {
	kept := make(map[*ninjautil.Edge]V)
	for edge, v := range m {
		if copied, ok := copies[edge]; ok {
			kept[copied] = v
		}
	}
	return kept
}
