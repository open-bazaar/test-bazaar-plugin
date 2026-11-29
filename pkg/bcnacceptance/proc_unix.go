//go:build unix

package bcnacceptance

import (
	"os"
	"runtime"
	"syscall"
)

// PIDAlive reports whether pid exists and is not a zombie.
func PIDAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	if runtime.GOOS == "linux" {
		return PIDAliveLinux(pid)
	}
	err := syscall.Kill(pid, 0)
	return err == nil || err == syscall.EPERM
}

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
