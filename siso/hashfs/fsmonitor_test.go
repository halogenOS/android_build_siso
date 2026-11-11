// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

package hashfs

import (
	"context"
	"errors"
	"testing"

	pb "go.chromium.org/build/siso/hashfs/proto"
	"go.chromium.org/build/siso/runtimex"
)

// The lstat that checks a stored file on its first use waits for a thread
// of the blocking thread share in runtimex. When it called os.Lstat
// directly, thousands of steps that looked up stored files at once each
// blocked a thread in it, and the runtime ended the build at its thread
// limit.
func TestOSFSInfoer_FileInfoWaitsForThreadOfShare(t *testing.T) {
	reserved := runtimex.ReserveBlockingThreads(runtimex.BlockingThreadLimit())
	defer runtimex.ReleaseBlockingThreads(reserved)
	// With the share used up by workers, one call still runs. This one
	// uses that thread until the check is done.
	holding := make(chan struct{})
	proceed := make(chan struct{})
	done := make(chan error)
	go func() {
		done <- runtimex.CallOnBlockingThread(t.Context(), func() error {
			close(holding)
			<-proceed
			return nil
		})
	}()
	<-holding
	defer func() {
		close(proceed)
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := osfsInfoer{}.FileInfo(ctx, &pb.Entry{Name: t.TempDir()})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("FileInfo with the share used up and ctx cancelled: err=%v, want %v", err, context.Canceled)
	}
}
