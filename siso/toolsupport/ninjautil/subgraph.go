// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package ninjautil

import (
	"bytes"
	"slices"
)

// Subgraph returns a state with copies of edges, the copy of each of them
// and the copy of each node that they read, write and validate. The copied
// nodes are numbered from 1 in the order that edges name them. The state
// has copies of the rules and the scopes whose bindings the edges look up.
// A copied node has the copy of its in-edge when edges contains it, and no
// in-edge otherwise. The copies share no memory with s apart from the
// pools, so s and the edges and nodes that are not copied become
// unreachable once the caller drops them. The scopes of the copy have no
// rules, as rules are looked up by name only while the manifest is parsed.
func (s *State) Subgraph(edges []*Edge) (*State, map[*Edge]*Edge, map[*Node]*Node) {
	nodes := nodesOf(edges)
	sub := &State{
		nodeMap:   newNodeMapFor(len(nodes)),
		nodes:     make([]*Node, 1, len(nodes)+1),
		edges:     make([]*Edge, len(edges)),
		filenames: s.filenames,
	}
	c := subgraphCopy{
		edges:  make(map[*Edge]*Edge, len(edges)),
		nodes:  make(map[*Node]*Node, len(nodes)),
		rules:  make(map[*rule]*rule),
		scopes: make(map[*fileScope]*fileScope),
	}
	sub.scope = c.copyScope(s.scope)
	for i, edge := range edges {
		sub.edges[i] = &Edge{}
		c.edges[edge] = sub.edges[i]
	}
	localNodes := sub.nodeMap.localNodeMap(len(nodes))
	for _, node := range nodes {
		copied := localNodes.node([]byte(node.path))
		copied.id = int32(len(sub.nodes))
		copied.inEdge.Store(c.edges[node.inEdge.Load()])
		sub.nodes = append(sub.nodes, copied)
		c.nodes[node] = copied
	}
	for _, edge := range edges {
		c.fillEdge(edge)
	}
	for _, node := range s.defaults {
		if copied, ok := c.nodes[node]; ok {
			sub.defaults = append(sub.defaults, copied)
		}
	}
	s.pools.Range(func(name, pool any) bool {
		sub.pools.Store(name, pool)
		return true
	})
	return sub, c.edges, c.nodes
}

// nodesOf returns the nodes that edges read, write and validate, each
// once, in the order that edges name them.
func nodesOf(edges []*Edge) []*Node {
	seen := make(map[*Node]bool)
	var nodes []*Node
	for _, edge := range edges {
		for _, named := range [][]*Node{edge.inputs, edge.outputs, edge.validations} {
			for _, node := range named {
				if !seen[node] {
					seen[node] = true
					nodes = append(nodes, node)
				}
			}
		}
	}
	return nodes
}

// subgraphCopy holds the copies that Subgraph made, by the originals.
type subgraphCopy struct {
	edges  map[*Edge]*Edge
	nodes  map[*Node]*Node
	rules  map[*rule]*rule
	scopes map[*fileScope]*fileScope
}

// fillEdge fills the copy of edge, which c.edges holds.
func (c *subgraphCopy) fillEdge(edge *Edge) {
	copied := c.edges[edge]
	*copied = Edge{
		rule:          c.copyRule(edge.rule),
		pool:          edge.pool,
		pos:           edge.pos,
		env:           buildScope{buf: bytes.Clone(edge.env.buf), statements: slices.Clone(edge.env.statements)},
		scope:         c.copyScope(edge.scope),
		inputs:        c.copyNodes(edge.inputs),
		outputs:       c.copyNodes(edge.outputs),
		validations:   c.copyNodes(edge.validations),
		implicitDeps:  edge.implicitDeps,
		orderOnlyDeps: edge.orderOnlyDeps,
		implicitOuts:  edge.implicitOuts,
	}
	for _, in := range copied.inputs {
		in.hasOut.Store(true)
	}
}

// copyNodes returns the copies of nodes.
func (c *subgraphCopy) copyNodes(nodes []*Node) []*Node {
	if nodes == nil {
		return nil
	}
	copies := make([]*Node, len(nodes))
	for i, node := range nodes {
		copies[i] = c.nodes[node]
	}
	return copies
}

// copyRule returns the copy of r, made once. The phony rule stays, as it
// tells phony edges apart.
func (c *subgraphCopy) copyRule(r *rule) *rule {
	if r == phonyRule {
		return r
	}
	if copied, ok := c.rules[r]; ok {
		return copied
	}
	copied := &rule{name: r.name, bindings: cloneBindings(r.bindings)}
	c.rules[r] = copied
	return copied
}

// copyScope returns the copy of s and of its parents, made once, without
// rules.
func (c *subgraphCopy) copyScope(s *fileScope) *fileScope {
	if s == nil {
		return nil
	}
	if copied, ok := c.scopes[s]; ok {
		return copied
	}
	copied := &fileScope{bindings: s.bindings.clone(), parent: c.copyScope(s.parent)}
	c.scopes[s] = copied
	return copied
}

// clone returns a copy of sb with copies of its bindings.
func (sb *shardBindings) clone() *shardBindings {
	if sb == nil {
		return nil
	}
	copied := &shardBindings{seed: sb.seed, shards: make([]bindingList, len(sb.shards))}
	for i := range sb.shards {
		m := &sb.shards[i]
		m.mu.Lock()
		copied.shards[i].list = cloneBindings(m.list)
		m.mu.Unlock()
	}
	return copied
}

// cloneBindings returns copies of bindings.
func cloneBindings(bindings []binding) []binding {
	if bindings == nil {
		return nil
	}
	copies := make([]binding, len(bindings))
	for i, b := range bindings {
		copies[i] = binding{
			name:  bytes.Clone(b.name),
			value: evalString{pos: b.value.pos, v: bytes.Clone(b.value.v), esc: b.value.esc},
		}
	}
	return copies
}
