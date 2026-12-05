//go:build windows

package main

import (
	"os/exec"
	"strconv"
)

// isolate is a no-op on Windows: there is no portable process group, so a task's own kill is used.
func isolate(cmd *exec.Cmd) {}

// killGroup terminates the task's process tree with taskkill (which does understand /T on Windows).
func killGroup(pid int) {
	if pid > 0 {
		_ = exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(pid)).Run()
	}
}
