// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package ninja

import (
	"context"
	"sync"

	"go.chromium.org/build/siso/build"
	"go.chromium.org/build/siso/build/ninjabuild"
	"go.chromium.org/build/siso/toolsupport/ninjautil"
)

// ninjaLoad is a load of the Ninja files that runs while the caller does
// other work.
type ninjaLoad struct {
	cancel context.CancelFunc
	wg     sync.WaitGroup
	nstate *ninjautil.State
	err    error
}

// startNinjaLoad starts loading the Ninja files of fname.
// The caller must call stop once it does not need the load any more.
func startNinjaLoad(ctx context.Context, fname string, buildPath *build.Path) *ninjaLoad {
	ctx, cancel := context.WithCancel(ctx)
	l := &ninjaLoad{cancel: cancel}
	l.wg.Go(func() {
		l.nstate, l.err = ninjabuild.Load(ctx, fname, buildPath)
	})
	return l
}

// wait returns the state of the Ninja files once the load has finished,
// and drops its own reference to it.
func (l *ninjaLoad) wait() (*ninjautil.State, error) {
	l.wg.Wait()
	nstate := l.nstate
	l.nstate = nil
	return nstate, l.err
}

// stop cancels the load, returns once the load has returned and drops what
// it read. It is safe to call after wait and more than once.
func (l *ninjaLoad) stop() {
	l.cancel()
	l.wg.Wait()
	l.nstate = nil
}
