// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

//go:build linux

package machineresources

import (
	"fmt"
	"testing"

	"golang.org/x/sys/unix"
)

func TestIsProcessGone_ESRCH(t *testing.T) {
	if !isProcessGone(fmt.Errorf("wrapped: %w", unix.ESRCH)) {
		t.Errorf("isProcessGone(unix.ESRCH) = false, want true")
	}
}
