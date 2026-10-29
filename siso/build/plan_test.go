// Copyright 2026 The Chromium Authors
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package build

import (
	"context"
	"errors"
	"math"
	"slices"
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
		StepWeight: func(step *Step) int {
			if slices.Contains(step.outputs, tMojomH) {
				return 10
			}
			return 1
		},
	})

	stampStep := NewStepForTest(1, fakeStepDef{actionName: "stamp"})
	stampStep.outputs = []Target{tStamp}
	sched.plan.targets[tStamp].step = stampStep
	sched.plan.targets[tStamp].edge = &Edge{Outputs: []Target{tStamp}}

	// Multi-output step scheduled via tMojomCC, while StepWeight and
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

	// bin (1) + obj (1) + phony (0) + mojom (StepWeight[tMojomH]=10) + stamp (1).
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

func TestScheduler_StepWeight(t *testing.T) {
	ctx := t.Context()
	const (
		tSrc Target = iota
		tStamp
		tObj
		tPhony
		tBin
		tFailed
	)
	g := classifyGraph{paths: map[Target]string{
		tSrc:    "base/foo.cc",
		tStamp:  "out/Default/gen/input.stamp",
		tObj:    "out/Default/obj/foo.o",
		tPhony:  "out/Default/phony_deps",
		tBin:    "out/Default/chrome",
		tFailed: "out/Default/obj/failed.o",
	}}
	sched := newTestScheduler(t, schedulerOption{
		NumTargets: 6,
		Path:       NewPath(t.TempDir(), "out/Default"),
		StepWeight: func(step *Step) int {
			if slices.Contains(step.outputs, tFailed) {
				return math.MaxInt
			}
			switch step.def.ActionName() {
			case "link":
				return 15000
			case "cxx":
				return 7500
			case "stamp":
				// Non-positive weights must clamp to 1 on non-phony steps.
				return 0
			default:
				return 500
			}
		},
	})
	sched.plan.targets[tSrc].source = true

	stampStep := NewStepForTest(1, fakeStepDef{actionName: "stamp"})
	stampStep.outputs = []Target{tStamp}
	sched.plan.targets[tStamp].step = stampStep
	sched.plan.targets[tStamp].edge = &Edge{Outputs: []Target{tStamp}}

	objStep := NewStepForTest(2, fakeStepDef{actionName: "cxx"})
	objStep.outputs = []Target{tObj}
	objStep.nwaits = 1
	sched.plan.targets[tStamp].waits = []*Step{objStep}
	sched.plan.targets[tObj].step = objStep
	sched.plan.targets[tObj].edge = &Edge{Inputs: []Target{tSrc, tStamp}, Outputs: []Target{tObj}}

	phonyStep := NewStepForTest(3, classifyStepDef{phony: true})
	phonyStep.outputs = []Target{tPhony}
	phonyStep.nwaits = 1
	sched.plan.targets[tObj].waits = []*Step{phonyStep}
	sched.plan.targets[tPhony].step = phonyStep
	sched.plan.targets[tPhony].edge = &Edge{Inputs: []Target{tObj}, Outputs: []Target{tPhony}}

	binStep := NewStepForTest(4, fakeStepDef{actionName: "link"})
	binStep.outputs = []Target{tBin}
	binStep.nwaits = 1
	sched.plan.targets[tPhony].waits = []*Step{binStep}
	sched.plan.targets[tBin].step = binStep
	sched.plan.targets[tBin].edge = &Edge{Inputs: []Target{tPhony}, Outputs: []Target{tBin}}

	failedStep := NewStepForTest(5, fakeStepDef{actionName: "cxx"})
	failedStep.outputs = []Target{tFailed}
	sched.plan.targets[tFailed].step = failedStep
	sched.plan.targets[tFailed].edge = &Edge{Inputs: []Target{tSrc}, Outputs: []Target{tFailed}}

	sched.addStep(ctx, stampStep, g, tStamp)
	sched.addStep(ctx, objStep, g, tObj)
	sched.addStep(ctx, phonyStep, g, tPhony)
	sched.addStep(ctx, binStep, g, tBin)
	sched.addStep(ctx, failedStep, g, tFailed)
	if err := sched.finish(ctx, time.Now()); err != nil {
		t.Fatalf("sched.finish() failed: %v", err)
	}

	// link (15000) + phony (0, ignores StepWeight=500) + obj (7500) + stamp (0 clamped to 1).
	if binStep.weight != 15000 {
		t.Errorf("binStep.weight = %d, want 15000", binStep.weight)
	}
	if phonyStep.weight != 15000 {
		t.Errorf("phonyStep.weight = %d, want 15000", phonyStep.weight)
	}
	if objStep.weight != 22500 {
		t.Errorf("objStep.weight = %d, want 22500", objStep.weight)
	}
	if stampStep.weight != 22501 {
		t.Errorf("stampStep.weight = %d, want 22501", stampStep.weight)
	}
	if failedStep.weight != math.MaxInt {
		t.Errorf("failedStep.weight = %d, want math.MaxInt (%d)", failedStep.weight, math.MaxInt)
	}
}
