//go:build windows

package main

import (
	"os"
	"os/exec"
)

// shellCommand returns the argv to run a shell line on a WINDOWS runner.
//
// A `run:` step on a Windows runner is PowerShell by default, but a control operator may type anything.
// Use cmd.exe when present (most compatible for simple command lines, and what `cmd /c` expects), else
// PowerShell. THE POINT: this is the platform-specific shell choice, nothing else about the agent
// changes - it still connects over the same WebSocket, sets the same git identity, forwards HTTP.
func shellCommand(line string) []string {
	if _, err := exec.LookPath("cmd.exe"); err == nil {
		return []string{"cmd.exe", "/d", "/s", "/c", line}
	}
	// fall back to PowerShell if cmd is somehow absent
	_ = os.Getenv
	return []string{"powershell.exe", "-NoProfile", "-Command", line}
}
