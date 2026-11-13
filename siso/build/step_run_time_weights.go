// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package build

import (
	"fmt"
	"time"
)

// selectStepWeights returns the weights that the steps are scheduled by.
// Where a weights file is given, the weights come from that file, and a
// file that cannot be loaded is an error. Otherwise each step weighs the
// run time recorded for it in recorded.
func (b *Builder) selectStepWeights(recorded []recordedStep) (*stepWeights, error) {
	if b.weightsFile == "" {
		return newRunTimeWeights(recorded), nil
	}
	sw, err := loadStepWeights(b.weightsFile)
	if err != nil {
		return nil, fmt.Errorf("could not load the weights file %q: %w", b.weightsFile, err)
	}
	sw.source = b.weightsFile
	return sw, nil
}

// newRunTimeWeights returns, as weights for the steps, the run time that
// each step in recorded took when it last ran. The weights are nil where no
// step in recorded has a run time.
func newRunTimeWeights(recorded []recordedStep) *stepWeights {
	outputs := make(map[string]int)
	for _, r := range recorded {
		if r.usage.runTime != nil {
			outputs[string(r.step.output)] = runTimeWeight(*r.usage.runTime)
		}
	}
	if len(outputs) == 0 {
		return nil
	}
	return &stepWeights{outputs: outputs, source: "run times recorded in the usage file"}
}

// runTimeWeight returns runTime in milliseconds, the same unit as the
// weights file uses, clamped to [1, maxStepWeight], the range that
// loadStepWeights uses. A run shorter than a millisecond weighs 1, the
// lowest weight a step can have.
func runTimeWeight(runTime time.Duration) int {
	return int(min(max(runTime.Milliseconds(), 1), maxStepWeight))
}
