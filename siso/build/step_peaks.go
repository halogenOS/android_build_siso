// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package build

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"slices"
	"sync"

	"google.golang.org/protobuf/encoding/protodelim"

	pb "go.chromium.org/build/siso/build/proto"
	"go.chromium.org/build/siso/hashfs/osfs"
	"go.chromium.org/build/siso/machineresources"
	"go.chromium.org/build/siso/o11y/clog"
)

// stepPeaksSignature starts the file of the peaks. It changes with the
// format of the file.
const stepPeaksSignature = "# siso_step_peaks v1\n"

// StepPeaks is the file with the most memory that each local step used the
// last time it ran in a separate cgroup, from one build to the next.
//
// Each peak is appended to the file as soon as it is measured, so a build
// that is killed keeps the peaks it measured. The last record of a step
// wins. The file is read when the first build of the run asks for the
// peaks, so a run whose steps cannot run in separate cgroups neither reads
// nor writes it. Close rewrites the file with one record for each step that
// a build of the run found in its graph, when the file has other records or
// content that does not decode. A file that cannot be read for another
// reason stays as it is. A nil StepPeaks has no peaks and saves none.
type StepPeaks struct {
	file string

	mu sync.Mutex
	// read is whether the file was read.
	read bool
	// unreadable is why the file could not be read. The file is then
	// neither used nor written.
	unreadable error
	// peaks are the peaks of the last record of each step.
	peaks map[StepOutput]machineresources.Bytes
	// found are the steps that the graph of a build of the run has.
	found map[StepOutput]struct{}
	// records is the number of records in the file.
	records int
	// broken is whether the file has content that does not decode after
	// its records, or an append to it failed. The file is then rewritten
	// before the next append and at Close.
	broken bool
	// w appends to the file. It is nil until the first append of the run.
	w *os.File
	// appendErr is why an append failed. The peaks measured after it are
	// written at Close only.
	appendErr error
}

// NewStepPeaks returns the peaks saved in file.
func NewStepPeaks(file string) *StepPeaks {
	return &StepPeaks{file: file}
}

// recordedIn returns the peaks saved for the steps of graph, with the
// digest of the command that graph gives each step.
func (p *StepPeaks) recordedIn(ctx context.Context, graph Graph) []recordedPeak {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.read {
		p.load(ctx)
	}
	var recorded []recordedPeak
	for output, peak := range p.peaks {
		command, ok := graph.StepCommandDigest(output)
		if !ok {
			continue
		}
		p.found[output] = struct{}{}
		recorded = append(recorded, recordedPeak{step: slotStep{output: output, command: command}, peak: peak})
	}
	return recorded
}

// load reads the file. p.mu must be held.
func (p *StepPeaks) load(ctx context.Context) {
	p.read = true
	p.peaks = make(map[StepOutput]machineresources.Bytes)
	p.found = make(map[StepOutput]struct{})
	err := p.replay()
	var readErr *fs.PathError
	switch {
	case errors.Is(err, fs.ErrNotExist):
		clog.Infof(ctx, "local steps start without recorded memory peaks: %v", err)
	case errors.As(err, &readErr):
		p.unreadable = err
		p.peaks = make(map[StepOutput]machineresources.Bytes)
		clog.Warningf(ctx, "local steps start without recorded memory peaks, and the file stays as it is: %v", err)
	case err != nil:
		p.broken = true
		clog.Warningf(ctx, "local steps start with the memory peaks of %d steps recorded in %s, which is rewritten: %v", len(p.peaks), p.file, err)
	default:
		clog.Infof(ctx, "local steps start with the memory peaks of %d steps recorded in %s", len(p.peaks), p.file)
	}
}

// replay reads the records of the file into p.peaks. Where the file cannot
// be read, the error wraps an fs.PathError. Any other error is content that
// does not decode, and p.peaks then has the records before it. p.mu must be
// held.
func (p *StepPeaks) replay() error {
	f, err := os.Open(p.file)
	if err != nil {
		return fmt.Errorf("could not open the memory peaks: %w", err)
	}
	defer f.Close()
	r := bufio.NewReader(f)
	signature := make([]byte, len(stepPeaksSignature))
	if _, err := io.ReadFull(r, signature); err != nil {
		return fmt.Errorf("could not read the signature of %s: %w", p.file, err)
	}
	if string(signature) != stepPeaksSignature {
		return fmt.Errorf("%s starts with %q in place of %q", p.file, signature, stepPeaksSignature)
	}
	for {
		record := &pb.StepPeak{}
		err := protodelim.UnmarshalFrom(r, record)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("could not decode record %d of %s: %w", p.records+1, p.file, err)
		}
		p.records++
		// A peak of 0 was not measured.
		if peak := machineresources.Bytes(record.GetPeakBytes()); peak > 0 {
			p.peaks[StepOutput(record.GetOutput())] = peak
		}
	}
}

// record saves peak as the peak of the step that writes output first.
func (p *StepPeaks) record(ctx context.Context, output StepOutput, peak machineresources.Bytes) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.read {
		p.load(ctx)
	}
	if p.unreadable != nil {
		return
	}
	if p.appendErr == nil {
		if err := p.append(output, peak); err != nil {
			p.appendErr = err
			p.broken = true
			clog.Warningf(ctx, "local slots: the memory peaks measured from now on are saved when siso ends: %v", err)
		}
	}
	p.peaks[output] = peak
	p.found[output] = struct{}{}
}

// append appends the record of peak for output to the file. It first
// rewrites a broken file. p.mu must be held.
func (p *StepPeaks) append(output StepOutput, peak machineresources.Bytes) error {
	if p.w == nil {
		if p.broken {
			if err := p.rewrite(p.peaks); err != nil {
				return err
			}
		}
		w, err := openForAppend(p.file)
		if err != nil {
			return err
		}
		p.w = w
	}
	// The record goes out in one write, so a build that is killed between
	// two records leaves whole records only.
	var record bytes.Buffer
	if _, err := protodelim.MarshalTo(&record, &pb.StepPeak{Output: string(output), PeakBytes: uint64(peak)}); err != nil {
		return fmt.Errorf("could not encode the memory peak of %s: %w", output, err)
	}
	if _, err := p.w.Write(record.Bytes()); err != nil {
		return fmt.Errorf("could not append to %s: %w", p.file, err)
	}
	p.records++
	return nil
}

// openForAppend opens file for appending records, and starts it with the
// signature when it is new.
func openForAppend(file string) (*os.File, error) {
	f, err := os.OpenFile(file, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, fmt.Errorf("could not open the memory peaks: %w", err)
	}
	info, err := f.Stat()
	if err == nil && info.Size() == 0 {
		_, err = f.WriteString(stepPeaksSignature)
	}
	if err != nil {
		return nil, errors.Join(fmt.Errorf("could not start %s: %w", file, err), f.Close())
	}
	return f, nil
}

// rewrite replaces the file with one record for each of peaks, sorted by
// first output. p.mu must be held.
func (p *StepPeaks) rewrite(peaks map[StepOutput]machineresources.Bytes) (retErr error) {
	if p.w != nil {
		err := p.w.Close()
		p.w = nil
		if err != nil {
			return fmt.Errorf("could not close %s: %w", p.file, err)
		}
	}
	f, err := osfs.CreateReplacement(p.file)
	if err != nil {
		return err
	}
	defer func() {
		retErr = errors.Join(retErr, f.Discard())
	}()
	w := bufio.NewWriter(f)
	if _, err := w.WriteString(stepPeaksSignature); err != nil {
		return fmt.Errorf("could not write %s: %w", f.Name(), err)
	}
	for _, output := range slices.Sorted(maps.Keys(peaks)) {
		if _, err := protodelim.MarshalTo(w, &pb.StepPeak{Output: string(output), PeakBytes: uint64(peaks[output])}); err != nil {
			return fmt.Errorf("could not write %s: %w", f.Name(), err)
		}
	}
	if err := w.Flush(); err != nil {
		return fmt.Errorf("could not write %s: %w", f.Name(), err)
	}
	if err := f.Replace(); err != nil {
		return err
	}
	p.records = len(peaks)
	p.broken = false
	return nil
}

// Close closes the file. It rewrites the file with the peaks of the steps
// that a build of the run found in its graph, when the file has other
// records too or content that does not decode.
func (p *StepPeaks) Close() error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.read || p.unreadable != nil {
		return nil
	}
	var closeErr error
	if p.w != nil {
		if err := p.w.Close(); err != nil {
			closeErr = fmt.Errorf("could not close %s: %w", p.file, err)
		}
		p.w = nil
	}
	found := make(map[StepOutput]machineresources.Bytes, len(p.found))
	for output := range p.found {
		found[output] = p.peaks[output]
	}
	if !p.broken && p.records == len(found) {
		return closeErr
	}
	return errors.Join(closeErr, p.rewrite(found))
}
