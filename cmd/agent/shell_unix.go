//go:build !windows

package main

import "os/exec"

// shellCommand returns the argv to run a shell line on a POSIX runner (Linux, macOS, the BSDs).
//
// THE OPERATOR WRITES A `run:`-STYLE COMMAND, which is bash. Use bash when present (pipefail, [[ ]],
// arrays are bash, not sh), else fall back to /bin/sh. This is the ONLY platform-specific part of the
// agent besides the build tag; the WebSocket, git config and HTTP forwarding are identical everywhere.
func shellCommand(line string) []string {
	if _, err := exec.LookPath("bash"); err == nil {
		return []string{"bash", "-c", line}
	}
	return []string{"/bin/sh", "-c", line}
}
