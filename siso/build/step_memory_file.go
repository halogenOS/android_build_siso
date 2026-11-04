// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package build

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/klauspost/compress/zstd"
	"google.golang.org/protobuf/proto"

	pb "go.chromium.org/build/siso/build/proto"
	"go.chromium.org/build/siso/machineresources"
	"go.chromium.org/build/siso/o11y/clog"
)

// loadStepPeaks returns the peaks recorded in file for the steps that
// hasStep still finds, by first output. A file that is missing or cannot be
// read records none.
func loadStepPeaks(ctx context.Context, file string, hasStep func(output string) bool) map[string]stepPeak {
	peaks := make(map[string]stepPeak)
	record, err := readStepMemory(file)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		clog.Infof(ctx, "local steps start without recorded memory peaks: %v", err)
		return peaks
	case err != nil:
		clog.Warningf(ctx, "local steps start without recorded memory peaks: %v", err)
		return peaks
	}
	for _, r := range record.GetRules() {
		for _, s := range r.GetSteps() {
			if hasStep(s.GetOutput()) {
				peaks[s.GetOutput()] = stepPeak{rule: r.GetRule(), peak: machineresources.Bytes(s.GetPeakBytes())}
			}
		}
	}
	clog.Infof(ctx, "local steps start with the memory peaks of %d steps recorded in %s", len(peaks), file)
	return peaks
}

// readStepMemory reads the record of the memory peaks in file.
func readStepMemory(file string) (*pb.StepMemory, error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	r, err := zstd.NewReader(f)
	if err != nil {
		return nil, fmt.Errorf("could not read %s: %w", file, err)
	}
	defer r.Close()
	b, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("could not read %s: %w", file, err)
	}
	record := &pb.StepMemory{}
	if err := proto.Unmarshal(b, record); err != nil {
		return nil, fmt.Errorf("could not parse %s: %w", file, err)
	}
	return record, nil
}

// saveStepPeaks replaces file with the record of peaks, by first output.
// The rules and their steps are sorted, so equal peaks give equal files.
func saveStepPeaks(file string, peaks map[string]stepPeak) error {
	byRule := make(map[string][]*pb.StepPeak)
	for output, p := range peaks {
		byRule[p.rule] = append(byRule[p.rule], &pb.StepPeak{Output: output, PeakBytes: uint64(p.peak)})
	}
	record := &pb.StepMemory{}
	for _, rule := range slices.Sorted(maps.Keys(byRule)) {
		steps := byRule[rule]
		slices.SortFunc(steps, func(a, b *pb.StepPeak) int { return cmp.Compare(a.GetOutput(), b.GetOutput()) })
		record.Rules = append(record.Rules, &pb.RuleSteps{Rule: rule, Steps: steps})
	}
	b, err := proto.Marshal(record)
	if err != nil {
		return fmt.Errorf("could not encode the memory peaks: %w", err)
	}
	return replaceWithCompressed(file, b)
}

// replaceWithCompressed replaces file with data compressed, through a
// temporary file in the same directory renamed in its place, so a reader
// sees the old file or the new one in full.
func replaceWithCompressed(file string, data []byte) (retErr error) {
	f, err := os.CreateTemp(filepath.Dir(file), filepath.Base(file)+".*")
	if err != nil {
		return fmt.Errorf("could not create a file in place of %s: %w", file, err)
	}
	defer func() {
		if retErr != nil {
			retErr = errors.Join(retErr, os.Remove(f.Name()))
		}
	}()
	w, err := zstd.NewWriter(f)
	if err != nil {
		return errors.Join(fmt.Errorf("could not compress %s: %w", f.Name(), err), f.Close())
	}
	if _, err := w.Write(data); err != nil {
		return errors.Join(fmt.Errorf("could not write %s: %w", f.Name(), err), w.Close(), f.Close())
	}
	if err := w.Close(); err != nil {
		return errors.Join(fmt.Errorf("could not write %s: %w", f.Name(), err), f.Close())
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("could not write %s: %w", f.Name(), err)
	}
	if err := os.Rename(f.Name(), file); err != nil {
		return fmt.Errorf("could not replace %s: %w", file, err)
	}
	return nil
}
