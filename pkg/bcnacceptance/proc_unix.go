//go:build unix

package bcnacceptance

import (
	"os"
	"syscall"
)

// SignalTerminate sends SIGTERM to p on Unix systems.
func SignalTerminate(p *os.Process) error {
	return p.Signal(syscall.SIGTERM)
}

// TerminatePID sends SIGTERM to pid.
func TerminatePID(pid int) {
	_ = syscall.Kill(pid, syscall.SIGTERM)
}

// KillPID sends SIGKILL to pid.
func KillPID(pid int) {
	_ = syscall.Kill(pid, syscall.SIGKILL)
}
