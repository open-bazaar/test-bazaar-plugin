//go:build !unix

package bcnacceptance

import "os"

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
