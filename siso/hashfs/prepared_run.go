// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package hashfs

import (
	"slices"
	"time"

	pb "go.chromium.org/build/siso/hashfs/proto"
)

// DeltaBuild is a delta build as the state records it: its targets, empty
// for the default targets, and its delta variables.
type DeltaBuild struct {
	Targets   []string
	Variables []string
}

// equal reports whether d and other list the same targets and variables
// in the same order.
func (d DeltaBuild) equal(other DeltaBuild) bool {
	return slices.Equal(d.Targets, other.Targets) && slices.Equal(d.Variables, other.Variables)
}

// PreparedRun is a completed run that prepared a delta build: when it
// started and finished, by the clock of siso, and the delta build that it
// prepared.
type PreparedRun struct {
	Start, Finish time.Time
	Delta         DeltaBuild
}

// Covers reports whether t lies between the start and the finish of the
// run. The delta build passes the modification time of a file as t, which
// the clock that stamped the file set, so the result relies on that clock
// agreeing with the clock of siso.
func (r PreparedRun) Covers(t time.Time) bool {
	return !t.Before(r.Start) && !t.After(r.Finish)
}

// preparedRunFromProto returns the run that run records, or nil for a
// nil run.
func preparedRunFromProto(run *pb.RunSpan) *PreparedRun {
	if run == nil {
		return nil
	}
	return &PreparedRun{
		Start:  time.Unix(0, run.StartTime),
		Finish: time.Unix(0, run.FinishTime),
		Delta: DeltaBuild{
			Targets:   run.DeltaTargets,
			Variables: run.DeltaVariables,
		},
	}
}

// proto returns r as the state records it, or nil for a nil r.
func (r *PreparedRun) proto() *pb.RunSpan {
	if r == nil {
		return nil
	}
	return &pb.RunSpan{
		StartTime:      r.Start.UnixNano(),
		FinishTime:     r.Finish.UnixNano(),
		DeltaTargets:   r.Delta.Targets,
		DeltaVariables: r.Delta.Variables,
	}
}
