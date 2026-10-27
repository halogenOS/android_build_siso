// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package build

// stepLevels are the levels of the steps that the walk over the graph
// hands over. A step is one level above the highest level of the steps
// whose outputs it waits for, so the steps of one level do not read the
// outputs of each other.
type stepLevels struct {
	// outputs are the levels of the outputs of the steps.
	outputs map[Target]int
	// steps are the indexes of the steps by level, from the lowest
	// level up, each in the order of the walk.
	steps [][]int
}

func newStepLevels() stepLevels {
	return stepLevels{outputs: make(map[Target]int)}
}

// add records st, the step with index i.
func (l *stepLevels) add(i int, st scheduledStep) {
	level := 0
	for _, in := range st.inputs {
		level = max(level, l.outputs[in])
	}
	for _, out := range st.edge.Outputs {
		l.outputs[out] = level + 1
	}
	for len(l.steps) <= level {
		l.steps = append(l.steps, nil)
	}
	l.steps[level] = append(l.steps[level], i)
}

// forEachLevel runs check on the steps of each level, as many at a time
// as forEachStat allows, and then apply on each of them in the order of
// the walk, level after level. It stops at the first error.
func forEachLevel[V any](levels stepLevels, check func(i int) (V, error), apply func(i int, v V) error) error {
	for _, level := range levels.steps {
		results := make([]V, len(level))
		errs := make([]error, len(level))
		forEachStat(len(level), func(j int) {
			results[j], errs[j] = check(level[j])
		})
		for j, i := range level {
			if errs[j] != nil {
				return errs[j]
			}
			err := apply(i, results[j])
			if err != nil {
				return err
			}
		}
	}
	return nil
}
