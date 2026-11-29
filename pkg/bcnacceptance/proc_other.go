//go:build !unix

package bcnacceptance

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// PIDAlive reports whether pid exists on Windows via tasklist.
func PIDAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	out, err := exec.Command("tasklist", "/FI", fmt.Sprintf("PID eq %d", pid), "/NH", "/FO", "CSV").Output()
	if err != nil {
		return false
	}
	return strings.Contains(string(out), fmt.Sprintf(`"%d"`, pid))
}

// SignalTerminate terminates p on non-Unix systems.
func SignalTerminate(p *os.Process) error {
	return p.Kill()
}

// TerminatePID terminates pid on non-Unix systems.
func TerminatePID(pid int) {
	if p, err := os.FindProcess(pid); err == nil {
		_ = p.Kill()
	}
}

// KillPID kills pid on non-Unix systems.
func KillPID(pid int) {
	if p, err := os.FindProcess(pid); err == nil {
		_ = p.Kill()
	}
}
