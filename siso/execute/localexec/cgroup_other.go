// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

//go:build !linux

package localexec

import (
	"os"
	"os/exec"
)

// startInCgroup does nothing, as cgroups exist on Linux only.
func startInCgroup(*exec.Cmd, *os.File) {}
