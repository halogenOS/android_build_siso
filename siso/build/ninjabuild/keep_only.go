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
// through, and the edges whose edge rules replace, accumulate, or add
// solibs to inputs. It keeps the whole graph when a step reads the graph
// upstream of it, or when a step is not a step of g. After it, only steps
// relocated by a delta build run, which read relocatedDeps.
func (g *Graph) KeepOnly(ctx context.Context, steps []build.StepDef) (map[build.Target]build.Target, bool) {
	if build.ChecksInputDeps() {
		clog.Infof(ctx, "keep the whole graph, as deps are checked against it")
		return nil, false
	}
	defs := make([]*StepDef, len(steps))
	for i, step := range steps {
		def, ok := step.(*StepDef)
		if !ok {
			clog.Infof(ctx, "keep the whole graph, as the step of %s is a %T, not a step of the Ninja graph", step.FirstOutput(), step)
			return nil, false
		}
		defs[i] = def
	}
	kept, notInGraph := collectNextChains(defs)
	if notInGraph != nil {
		clog.Infof(ctx, "keep the whole graph, as the step of %s that needs a step of the delta is a %T, not a step of the Ninja graph", notInGraph.FirstOutput(), notInGraph)
		return nil, false
	}
	var commands []*StepDef
	for _, def := range defs {
		if def.edge.IsPhony() {
			continue
		}
		def.EnsureRule(ctx)
		if def.rule.IndirectInputs.enabled() {
			clog.Infof(ctx, "keep the whole graph, as %s reads the graph upstream of it: indirect inputs true", def.FirstOutput())
			return nil, false
		}
		commands = append(commands, def)
	}
	needed := collectNeededEdges(ctx, g.globals, kept, commands)
	nstate, edgeCopies, nodeCopies := g.globals.nstate.Subgraph(needed)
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

func collectNeededEdges(ctx context.Context, globals *globals, kept, commands []*StepDef) []*ninjautil.Edge {
	walk := &expandedInputWalk{
		globals:         globals,
		needed:          edgeSet{has: make(map[*ninjautil.Edge]bool)},
		checkEdgeRules:  globals.stepConfig.hasReplaceOrAccumulate(),
		visitedPhony:    make(map[*ninjautil.Edge]bool),
		visitedPath:     make(map[string]bool),
		visitedEdgeRule: make(map[*edgeRule]bool),
	}
	for _, def := range kept {
		walk.needed.add(def.edge)
	}
	for _, def := range commands {
		walk.addStepSeeds(ctx, def)
	}
	for _, p := range globals.stepConfig.expandInputDepPaths(ctx, globals.path, walk.seedPaths) {
		walk.enqueuePath(p)
	}
	walk.expandEdgeRules(ctx)
	return walk.needed.edges
}

type expandedInputWalk struct {
	globals         *globals
	needed          edgeSet
	checkEdgeRules  bool
	visitedPhony    map[*ninjautil.Edge]bool
	visitedPath     map[string]bool
	visitedEdgeRule map[*edgeRule]bool
	seedPaths       []string
	pathQueue       []string
}

func (w *expandedInputWalk) addStepSeeds(ctx context.Context, def *StepDef) {
	for _, in := range def.edge.Inputs() {
		if inEdge, ok := in.InEdge(); ok && inEdge.IsPhony() {
			w.walkPhony(inEdge)
			continue
		}
		w.seedPaths = append(w.seedPaths, w.globals.targetPath(in))
	}
	for solib := range edgeSolibs(def.edge) {
		w.seedPaths = append(w.seedPaths, w.globals.path.MaybeFromWD(ctx, solib))
	}
	w.seedPaths = append(w.seedPaths, def.rule.Inputs...)
}

func (w *expandedInputWalk) walkPhony(edge *ninjautil.Edge) {
	if w.visitedPhony[edge] {
		return
	}
	w.visitedPhony[edge] = true
	w.needed.add(edge)
	for _, in := range edge.Inputs() {
		if inEdge, ok := in.InEdge(); ok && inEdge.IsPhony() {
			w.walkPhony(inEdge)
			continue
		}
		w.seedPaths = append(w.seedPaths, w.globals.targetPath(in))
	}
}

func (w *expandedInputWalk) enqueuePath(p string) {
	if w.visitedPath[p] {
		return
	}
	w.visitedPath[p] = true
	w.pathQueue = append(w.pathQueue, p)
}

func (w *expandedInputWalk) expandEdgeRules(ctx context.Context) {
	globals := w.globals
	for i := 0; i < len(w.pathQueue); i++ {
		inpath := globals.path.MaybeToWD(ctx, w.pathQueue[i])
		innode, ok := globals.nstate.LookupNodeByPath(inpath)
		if !ok {
			continue
		}
		er := globals.edgeRules[innode.ID()].get()
		if er == nil || w.visitedEdgeRule[er] {
			continue
		}
		w.visitedEdgeRule[er] = true
		replace, accumulate, hasSolibs := er.peekExpansion(ctx, globals, w.checkEdgeRules)
		if !replace && !accumulate && !hasSolibs {
			continue
		}
		w.needed.add(er.edge)
		if replace || accumulate {
			for _, in := range er.edge.Inputs() {
				w.enqueuePath(globals.targetPath(in))
			}
		}
		if !replace && hasSolibs {
			for in := range edgeSolibs(er.edge) {
				w.enqueuePath(globals.path.MaybeFromWD(ctx, in))
			}
		}
	}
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
	for edge, copied := range copies {
		if v, ok := m[edge]; ok {
			kept[copied] = v
		}
	}
	return kept
}
