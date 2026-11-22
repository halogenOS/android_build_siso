// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package hashfs

import (
	"time"

	"google.golang.org/protobuf/proto"

	pb "go.chromium.org/build/siso/hashfs/proto"
)

// StepStart is when the step that generated a file started. State saved
// by an older siso records none.
type StepStart struct {
	at       time.Time
	recorded bool
}

// StepStartAt returns the start of a step that started at t.
func StepStartAt(t time.Time) StepStart {
	return StepStart{at: t, recorded: true}
}

// Time returns the start, and false when none is recorded.
func (s StepStart) Time() (time.Time, bool) {
	return s.at, s.recorded
}

func stepStartFromProto(nsec *int64) StepStart {
	if nsec == nil {
		return StepStart{}
	}
	return StepStartAt(time.Unix(0, *nsec))
}

func (s StepStart) proto() *int64 {
	if !s.recorded {
		return nil
	}
	return proto.Int64(s.at.UnixNano())
}

// OutputFinish is the recorded time of an output that tells when the step
// that generated it finished.
type OutputFinish struct{ name string }

var (
	// finishUpdated is the update time, for a restat step, whose command
	// may leave an output untouched.
	finishUpdated = OutputFinish{"updated"}
	// finishModified is the modification time.
	finishModified = OutputFinish{"modified"}
)

// OutputFinishOf returns the OutputFinish for the outputs of a step whose
// restat binding is restat.
func OutputFinishOf(restat string) OutputFinish {
	if restat != "" {
		return finishUpdated
	}
	return finishModified
}

// outputTimes are the times that the state records for an output.
type outputTimes struct {
	start    StepStart
	updated  time.Time
	modified time.Time
}

// inputCutoff returns the start, or the time that finish picks when no
// start is recorded.
func (t outputTimes) inputCutoff(finish OutputFinish) time.Time {
	if start, ok := t.start.Time(); ok {
		return start
	}
	if finish == finishUpdated {
		return t.updated
	}
	return t.modified
}

// InputCutoff returns the time that every input of the step that
// generated fi must be older than for fi to be current: when the step
// started, or when it finished, as finish picks, for state without a
// recorded start.
func (fi FileInfo) InputCutoff(finish OutputFinish) time.Time {
	fi.e.mu.RLock()
	defer fi.e.mu.RUnlock()
	return outputTimes{start: fi.e.startedTime, updated: fi.e.updatedTime, modified: fi.e.mtime}.inputCutoff(finish)
}

// EntryInputCutoff is FileInfo.InputCutoff for ent, an entry of a saved
// state.
func EntryInputCutoff(ent *pb.Entry, finish OutputFinish) time.Time {
	return outputTimes{
		start:    stepStartFromProto(ent.StartedTime),
		updated:  time.Unix(0, ent.GetUpdatedTime()),
		modified: time.Unix(0, ent.GetId().GetModTime()),
	}.inputCutoff(finish)
}
