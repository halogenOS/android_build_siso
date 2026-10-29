// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build

import (
	"context"
	"errors"
	"testing"
	"time"

	"go.chromium.org/build/siso/execute"
	"go.chromium.org/build/siso/hashfs"
)

// classifyStepDef embeds fakeStepDef and makes IsRemoteRule/IsPhony
// controllable, the two facts classifyLocallyNeeded reads off a step.
type classifyStepDef struct {
	fakeStepDef
	remote bool
	phony  bool
}

func (d classifyStepDef) IsRemoteRule() bool { return d.remote }
func (d classifyStepDef) IsPhony() bool      { return d.phony }

// classifyGraph embeds fakeGraph and resolves Target -> path from a map,
// the only graph method classifyLocallyNeeded uses.
type classifyGraph struct {
	fakeGraph
	paths map[Target]string
}

func (g classifyGraph) TargetPath(_ context.Context, t Target) (string, error) {
	if p, ok := g.paths[t]; ok {
		return p, nil
	}
	return "", errors.New("classifyGraph: no path for target")
}

// NewStepForTest returns a Step initialized for testing.
func NewStepForTest(idnum int, def StepDef) *Step {
	return &Step{
		idnum: idnum,
		def:   def,
		cmd:   &execute.Cmd{},
		state: &stepState{},
	}
}

// newTestScheduler returns a scheduler of opt that selects all steps
// and creates their output dirs on finish, as schedule sets it up.
func newTestScheduler(t *testing.T, opt schedulerOption) *scheduler {
	t.Helper()
	ctx := t.Context()
	hfs, err := hashfs.New(ctx, hashfs.Option{})
	if err != nil {
		t.Fatalf("hashfs.New() failed: %v", err)
	}
	t.Cleanup(func() {
		if err := hfs.Close(context.WithoutCancel(ctx)); err != nil {
			t.Errorf("hfs.Close() failed: %v", err)
		}
	})
	opt.HashFS = hfs
	opt.Selector = allSteps{}
	sched := newScheduler(ctx, opt)
	sched.outDirs.init()
	go sched.outDirs.run(ctx, sched.path)
	return sched
}

func TestScheduler_MultiOutputWeightPropagation(t *testing.T) {
	ctx := t.Context()
	const (
		tStamp Target = iota
		tMojomCC
		tMojomH
		tPhonyA
		tPhonyB
		tObj
		tBin
	)
	g := classifyGraph{paths: map[Target]string{
		tStamp:   "out/Default/gen/input.stamp",
		tMojomCC: "out/Default/gen/foo.mojom.cc",
		tMojomH:  "out/Default/gen/foo.mojom.h",
		tPhonyA:  "out/Default/phony_a",
		tPhonyB:  "out/Default/phony_b",
		tObj:     "out/Default/obj/bar.o",
		tBin:     "out/Default/chrome",
	}}
	sched := newTestScheduler(t, schedulerOption{
		NumTargets: 7,
		Path:       NewPath(t.TempDir(), "out/Default"),
		KnownWeights: map[Target]int{
			tMojomH: 10,
		},
	})

	stampStep := NewStepForTest(1, fakeStepDef{actionName: "stamp"})
	stampStep.outputs = []Target{tStamp}
	sched.plan.targets[tStamp].step = stampStep
	sched.plan.targets[tStamp].edge = &Edge{Outputs: []Target{tStamp}}

	// Multi-output step scheduled via tMojomCC, while KnownWeights and
	// downstream consumers only reference sibling output tMojomH.
	mojomStep := NewStepForTest(2, fakeStepDef{actionName: "__mojom__rule"})
	mojomStep.outputs = []Target{tMojomCC, tMojomH}
	mojomStep.nwaits = 1
	sched.plan.targets[tStamp].waits = []*Step{mojomStep}
	sched.plan.targets[tMojomCC].step = mojomStep
	sched.plan.targets[tMojomCC].edge = &Edge{Inputs: []Target{tStamp}, Outputs: []Target{tMojomCC, tMojomH}}

	// Multi-output phony step scheduled via tPhonyA, consumed via sibling tPhonyB.
	phonyStep := NewStepForTest(3, classifyStepDef{phony: true})
	phonyStep.outputs = []Target{tPhonyA, tPhonyB}
	phonyStep.nwaits = 1
	sched.plan.targets[tMojomH].waits = []*Step{phonyStep}
	sched.plan.targets[tPhonyA].step = phonyStep
	sched.plan.targets[tPhonyA].edge = &Edge{Inputs: []Target{tMojomH}, Outputs: []Target{tPhonyA, tPhonyB}}

	objStep := NewStepForTest(4, fakeStepDef{actionName: "cxx"})
	objStep.outputs = []Target{tObj}
	objStep.nwaits = 1
	sched.plan.targets[tPhonyB].waits = []*Step{objStep}
	sched.plan.targets[tObj].step = objStep
	sched.plan.targets[tObj].edge = &Edge{Inputs: []Target{tPhonyB}, Outputs: []Target{tObj}}

	binStep := NewStepForTest(5, fakeStepDef{actionName: "link"})
	binStep.outputs = []Target{tBin}
	binStep.nwaits = 1
	sched.plan.targets[tObj].waits = []*Step{binStep}
	sched.plan.targets[tBin].step = binStep
	sched.plan.targets[tBin].edge = &Edge{Inputs: []Target{tObj}, Outputs: []Target{tBin}}

	sched.addStep(ctx, stampStep, g, tStamp)
	sched.addStep(ctx, mojomStep, g, tMojomCC)
	sched.addStep(ctx, phonyStep, g, tPhonyA)
	sched.addStep(ctx, objStep, g, tObj)
	sched.addStep(ctx, binStep, g, tBin)
	if err := sched.finish(ctx, time.Now()); err != nil {
		t.Fatalf("sched.finish() failed: %v", err)
	}

	// bin (1) + obj (1) + phony (0) + mojom (KnownWeights[tMojomH]=10) + stamp (1).
	if binStep.weight != 1 {
		t.Errorf("binStep.weight = %d, want 1", binStep.weight)
	}
	if objStep.weight != 2 {
		t.Errorf("objStep.weight = %d, want 2", objStep.weight)
	}
	if phonyStep.weight != 2 {
		t.Errorf("phonyStep.weight = %d, want 2", phonyStep.weight)
	}
	if mojomStep.weight != 12 {
		t.Errorf("mojomStep.weight = %d, want 12", mojomStep.weight)
	}
	if stampStep.weight != 13 {
		t.Errorf("stampStep.weight = %d, want 13", stampStep.weight)
	}
}
