//go:build !windows

package main

import (
	"os/exec"
	"syscall"
)

// isolate puts the command in its OWN process group, so a task can be killed together with every
// child it spawned (a `bash -c "make; make test"` leaves children behind otherwise).
func isolate(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// killGroup kills the whole process group started by isolate. A negative pid means "the group".
func killGroup(pid int) {
	if pid > 0 {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	}
}
