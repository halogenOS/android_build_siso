// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package build

import (
	"context"
	"fmt"
	"iter"
	"strings"
	"time"

	"go.chromium.org/build/siso/ui"
)

// DeltaInputTime describes the delta variable that a delta build sets to
// the newest modification time of the files that the steps of its delta
// read and that none of them writes, in UTC and in a layout of
// time.Format.
type DeltaInputTime struct {
	variable, layout string
}

// layoutProbe is an afternoon instant whose fields all differ from the
// values that time.Parse fills in for fields missing from a layout.
var layoutProbe = time.Date(2001, time.February, 3, 16, 5, 6, 789000000, time.UTC)

// ParseDeltaInputTime returns the delta input time in value, the name of a
// variable and a layout of time.Format joined by a colon. It fails when
// the name is empty, or when the layout does not contain the time to the
// second, since a change of an input within the lost precision would then
// not move the value.
func ParseDeltaInputTime(value string) (DeltaInputTime, error) {
	variable, layout, ok := strings.Cut(value, ":")
	if !ok || variable == "" {
		return DeltaInputTime{}, fmt.Errorf("the delta input time %q needs the form name:layout", value)
	}
	parsed, err := time.Parse(layout, layoutProbe.Format(layout))
	if err != nil || parsed.Before(layoutProbe.Truncate(time.Second)) || parsed.After(layoutProbe) {
		return DeltaInputTime{}, fmt.Errorf("the layout %q of the delta input time does not contain the time to the second. "+
			"Give a layout of time.Format with the date, the hour of the day, the minute and the second, such as 20060102-150405", layout)
	}
	return DeltaInputTime{variable: variable, layout: layout}, nil
}

// format returns mtime in UTC and in the layout of t.
func (t DeltaInputTime) format(mtime time.Time) string {
	return mtime.UTC().Format(t.layout)
}

// setInputTime sets the variable of the delta input time to the
// modification time of the newest file that steps in the delta read and
// that none of them writes, and prints the value with that file. The
// variable has the same value when the steps read no such file. It runs
// before addPathFiles adds the path files that the steps read to the files
// of the delta, and before relocateSteps evaluates the commands.
func (d *deltaRun) setInputTime(ctx context.Context, graph Graph) error {
	variable := d.inputTime.variable
	newest := d.newestInputOfDelta(ctx, graph)
	switch {
	case newest.err != nil:
		return fmt.Errorf("could not find the newest input for the delta input time %s: %w", variable, newest.err)
	case newest.name == "":
		ui.Default.PrintLines(fmt.Sprintf("%s is unchanged at %s: the steps of the delta read no file that they do not write\n", variable, graph.Binding(variable)))
		return nil
	}
	value := d.inputTime.format(newest.mtime)
	err := graph.ReplaceBinding(variable, value)
	if err != nil {
		return fmt.Errorf("could not set the delta input time %s: %w", variable, err)
	}
	ui.Default.PrintLines(fmt.Sprintf("%s = %s, the modification time of %s\n", variable, value, absFromExecRoot(d.path.ExecRoot, newest.name)))
	return nil
}

// newestInputOfDelta returns the state of the files that steps in the
// delta read and that none of them writes, from the file state of the
// build, as many steps at a time as forEachStat allows. Its name is empty
// when the steps read no such file.
func (d *deltaRun) newestInputOfDelta(ctx context.Context, graph Graph) inputState {
	inDelta := d.stepsInDelta()
	states := make([]inputState, len(inDelta))
	forEachStat(len(inDelta), func(i int) {
		states[i] = d.newestInputOf(ctx, inDelta[i].edge.StepDef)
	})
	var newest inputState
	for i, state := range states {
		if state.err != nil {
			return inputState{err: fmt.Errorf("%s: %w", targetPath(ctx, graph, inDelta[i].target), state.err)}
		}
		if state.newer(newest) {
			newest = state
		}
	}
	return newest
}

// newestInputOf returns the state of the files that def, a step in the
// delta, reads and that no step in the delta writes. Before its first run
// and once its output no longer matches its recorded deps, its trigger
// inputs alone count. Its order-only inputs never count.
func (d *deltaRun) newestInputOf(ctx context.Context, def StepDef) inputState {
	reads, _, err := recordedReads(ctx, def)
	if err != nil {
		return inputState{err: err}
	}
	return newestInput(ctx, d.notWrittenByDelta(reads), keepEveryInput, d.base.loadTargetState)
}

// notWrittenByDelta returns the files of fnames that no step in the delta
// writes.
func (d *deltaRun) notWrittenByDelta(fnames iter.Seq[string]) iter.Seq[string] {
	return func(yield func(string) bool) {
		for fname := range fnames {
			if !d.writtenByDelta(fname) && !yield(fname) {
				return
			}
		}
	}
}
