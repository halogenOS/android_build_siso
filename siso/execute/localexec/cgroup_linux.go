// SPDX-FileCopyrightText: The halogenOS Project
// SPDX-License-Identifier: BSD-3-Clause

//go:build linux

package localexec

import (
	"os"
	"os/exec"
	"syscall"
)

// startInCgroup makes c start the process in the cgroup v2 cgroup open as
// dir.
func startInCgroup(c *exec.Cmd, dir *os.File) {
	if c.SysProcAttr == nil {
		c.SysProcAttr = &syscall.SysProcAttr{}
	}
	c.SysProcAttr.UseCgroupFD = true
	c.SysProcAttr.CgroupFD = int(dir.Fd())
}
