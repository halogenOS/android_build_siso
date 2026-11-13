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
	"time"

	"google.golang.org/protobuf/encoding/protodelim"
	"google.golang.org/protobuf/types/known/durationpb"

	pb "go.chromium.org/build/siso/build/proto"
	"go.chromium.org/build/siso/hashfs/osfs"
	"go.chromium.org/build/siso/machineresources"
	"go.chromium.org/build/siso/o11y/clog"
)

// stepUsageSignature is the first line of the file. It changes with the
// format of the file. A record without peak_bytes, cpu_time or run_time
// decodes as one in which that part was not measured, so the signature
// applies to records with and without those fields.
const stepUsageSignature = "# siso_step_peaks v1\n"

// stepUsage is what one local step used when it last ran. A part that was
// not measured is nil.
type stepUsage struct {
	// peak is the most memory that the step used when it ran in a separate
	// cgroup.
	peak *machineresources.Bytes
	// cpu is the CPU time that the step used and how long it ran.
	cpu *cpuUse
	// runTime is how long the step ran. The file has one run time for each
	// step, so cpu is read back with this run time.
	runTime *time.Duration
}

// updatedBy returns u with the parts that measured has.
func (u stepUsage) updatedBy(measured stepUsage) stepUsage {
	if measured.peak != nil {
		u.peak = measured.peak
	}
	if measured.cpu != nil {
		u.cpu = measured.cpu
	}
	if measured.runTime != nil {
		u.runTime = measured.runTime
	}
	return u
}

// usageFromRecord returns the usage in record. A CPU time without a
// positive run time reads as not measured.
func usageFromRecord(record *pb.StepUsage) stepUsage {
	usage := stepUsage{peak: (*machineresources.Bytes)(record.PeakBytes)}
	if record.RunTime != nil {
		runTime := record.GetRunTime().AsDuration()
		usage.runTime = &runTime
	}
	if record.CpuTime != nil {
		usage.cpu = newCPUUse(record.GetCpuTime().AsDuration(), record.GetRunTime().AsDuration())
	}
	return usage
}

// newUsageRecord returns the record of usage for output.
func newUsageRecord(output StepOutput, usage stepUsage) *pb.StepUsage {
	record := &pb.StepUsage{Output: string(output), PeakBytes: (*uint64)(usage.peak)}
	if usage.cpu != nil {
		record.CpuTime = durationpb.New(usage.cpu.cpuTime)
	}
	if usage.runTime != nil {
		record.RunTime = durationpb.New(*usage.runTime)
	}
	return record
}

// StepUsageFile is the file with what each local step used the last time
// it ran, from one build to the next: the most memory, where the step ran
// in a separate cgroup, and the CPU time and run time of its process.
//
// Each record is appended to the file as soon as it is measured, so the
// file still has what a build measured when the build is killed. The last
// record of a step is the one used. The file is read when the first build
// of the run asks for the records. Close rewrites the file with one record
// for each step that a build of the run found in the graph it loaded, when
// the file has other records or content that does not decode. A file that
// cannot be read for another reason is left as it is. A nil StepUsageFile
// has no records and saves none.
type StepUsageFile struct {
	file string

	mu sync.Mutex
	// read is whether the file was read.
	read bool
	// unreadable is why the file could not be read. The file is then
	// neither used nor written.
	unreadable error
	// usage is the usage of the last record of each step.
	usage map[StepOutput]stepUsage
	// found are the steps that builds of the run found in the graphs they
	// loaded.
	found map[StepOutput]struct{}
	// records is the number of records in the file.
	records int
	// broken is whether the file has content that does not decode after
	// its records, or an append to it failed. The file is then rewritten
	// before the next append and at Close.
	broken bool
	// w appends to the file. It is nil until the first append of the run.
	w *os.File
	// appendErr is why an append failed. The usage measured after it is
	// written at Close only.
	appendErr error
}

// NewStepUsageFile returns the usage of the steps saved in file.
func NewStepUsageFile(file string) *StepUsageFile {
	return &StepUsageFile{file: file}
}

// recordedStep is what a step used when it last ran in an earlier build.
type recordedStep struct {
	step  slotStep
	usage stepUsage
}

// recordedIn returns the usage saved for the steps of graph, with the
// digest of the command that graph gives each step.
func (p *StepUsageFile) recordedIn(ctx context.Context, graph Graph) []recordedStep {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.read {
		p.load(ctx)
	}
	var recorded []recordedStep
	for output, usage := range p.usage {
		command, ok := graph.StepCommandDigest(output)
		if !ok {
			continue
		}
		p.found[output] = struct{}{}
		recorded = append(recorded, recordedStep{step: slotStep{output: output, command: command}, usage: usage})
	}
	return recorded
}

// load reads the file. p.mu must be held.
func (p *StepUsageFile) load(ctx context.Context) {
	p.read = true
	p.usage = make(map[StepOutput]stepUsage)
	p.found = make(map[StepOutput]struct{})
	err := p.replay()
	var readErr *fs.PathError
	switch {
	case errors.Is(err, fs.ErrNotExist):
		clog.Infof(ctx, "local steps start without recorded usage: %v", err)
	case errors.As(err, &readErr):
		p.unreadable = err
		p.usage = make(map[StepOutput]stepUsage)
		clog.Warningf(ctx, "local steps start without recorded usage, and the file is left as it is: %v", err)
	case err != nil:
		p.broken = true
		clog.Warningf(ctx, "local steps start with the usage of %d steps recorded in %s, which is rewritten: %v", len(p.usage), p.file, err)
	default:
		clog.Infof(ctx, "local steps start with the usage of %d steps recorded in %s", len(p.usage), p.file)
	}
}

// replay reads the records of the file into p.usage. Where the file cannot
// be read, the error wraps an fs.PathError. Any other error is content that
// does not decode, and p.usage then has the records before it. p.mu must be
// held.
func (p *StepUsageFile) replay() error {
	f, err := os.Open(p.file)
	if err != nil {
		return fmt.Errorf("could not open the usage of the steps: %w", err)
	}
	defer f.Close()
	r := bufio.NewReader(f)
	signature := make([]byte, len(stepUsageSignature))
	if _, err := io.ReadFull(r, signature); err != nil {
		return fmt.Errorf("could not read the signature of %s: %w", p.file, err)
	}
	if string(signature) != stepUsageSignature {
		return fmt.Errorf("%s starts with %q in place of %q", p.file, signature, stepUsageSignature)
	}
	for {
		record := &pb.StepUsage{}
		err := protodelim.UnmarshalFrom(r, record)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("could not decode record %d of %s: %w", p.records+1, p.file, err)
		}
		p.records++
		p.usage[StepOutput(record.GetOutput())] = usageFromRecord(record)
	}
}

// record saves the parts that measured has as the usage of the step that
// writes output first. The parts it does not have are unchanged from the
// recorded usage.
func (p *StepUsageFile) record(ctx context.Context, output StepOutput, measured stepUsage) {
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
	usage := p.usage[output].updatedBy(measured)
	if p.appendErr == nil {
		if err := p.append(output, usage); err != nil {
			p.appendErr = err
			p.broken = true
			clog.Warningf(ctx, "local slots: the usage measured from now on is saved when siso ends: %v", err)
		}
	}
	p.usage[output] = usage
	p.found[output] = struct{}{}
}

// append appends the record of usage for output to the file. It first
// rewrites a broken file. p.mu must be held.
func (p *StepUsageFile) append(output StepOutput, usage stepUsage) error {
	if p.w == nil {
		if p.broken {
			if err := p.rewrite(p.usage); err != nil {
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
	if _, err := protodelim.MarshalTo(&record, newUsageRecord(output, usage)); err != nil {
		return fmt.Errorf("could not encode the usage of %s: %w", output, err)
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
		return nil, fmt.Errorf("could not open the usage of the steps: %w", err)
	}
	info, err := f.Stat()
	if err == nil && info.Size() == 0 {
		_, err = f.WriteString(stepUsageSignature)
	}
	if err != nil {
		return nil, errors.Join(fmt.Errorf("could not start %s: %w", file, err), f.Close())
	}
	return f, nil
}

// rewrite replaces the file with one record for each step of usage, sorted
// by first output. p.mu must be held.
func (p *StepUsageFile) rewrite(usage map[StepOutput]stepUsage) (retErr error) {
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
	if _, err := w.WriteString(stepUsageSignature); err != nil {
		return fmt.Errorf("could not write %s: %w", f.Name(), err)
	}
	for _, output := range slices.Sorted(maps.Keys(usage)) {
		if _, err := protodelim.MarshalTo(w, newUsageRecord(output, usage[output])); err != nil {
			return fmt.Errorf("could not write %s: %w", f.Name(), err)
		}
	}
	if err := w.Flush(); err != nil {
		return fmt.Errorf("could not write %s: %w", f.Name(), err)
	}
	if err := f.Replace(); err != nil {
		return err
	}
	p.records = len(usage)
	p.broken = false
	return nil
}

// Close closes the file. It rewrites the file with the usage of the steps
// that a build of the run found in the graph it loaded, when the file has
// other records too or content that does not decode.
func (p *StepUsageFile) Close() error {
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
	found := make(map[StepOutput]stepUsage, len(p.found))
	for output := range p.found {
		found[output] = p.usage[output]
	}
	if !p.broken && p.records == len(found) {
		return closeErr
	}
	return errors.Join(closeErr, p.rewrite(found))
}
