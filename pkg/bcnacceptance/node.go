package bcnacceptance

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"time"
)

// AuditEvent is one record of bcn's .audit service, as the node logs it.
type AuditEvent struct {
	ID           string          `json:"id"`
	RunID        string          `json:"run_id"`
	Seq          int64           `json:"sequence"`
	Name         string          `json:"event_name"`
	OccurredAtMs int64           `json:"occurred_at_ms"`
	ObservedAtMs int64           `json:"observed_at_ms"`
	Level        string          `json:"level"`
	Context      map[string]any  `json:"context"`
	Payload      map[string]any  `json:"-"`
	RawPayload   json.RawMessage `json:"payload"`
	Error        map[string]any  `json:"error,omitempty"`
}

// Str returns a context or payload string field ("" when absent): context first.
func (e AuditEvent) Str(key string) string {
	if v, ok := e.Context[key].(string); ok {
		return v
	}
	if v, ok := e.Payload[key].(string); ok {
		return v
	}
	return ""
}

// RunningBCN is a `bcn run` child process. Its stderr carries the node's JSON log,
// from which the audit events are read.
type RunningBCN struct {
	homeDir string
	logPath string
	cmd     *exec.Cmd
	logFile *os.File
	done    chan error

	mu      sync.Mutex
	exited  bool
	exitErr error
	stopped bool

	evMu   sync.Mutex
	offset int64
	tail   []byte
	events []AuditEvent
}

// StartBCNNode launches `bcn --home <homeDir> run`, logging to logPath, and waits until
// its IPC endpoint is up. Write the configuration with WriteNodeConfig first so the
// log is JSON.
func StartBCNNode(bcnBin, homeDir string, extraEnv map[string]string, logPath string) (*RunningBCN, error) {
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		return nil, fmt.Errorf("mkdir log dir: %w", err)
	}
	lf, err := os.Create(logPath)
	if err != nil {
		return nil, fmt.Errorf("create node log %s: %w", logPath, err)
	}
	cmd := exec.Command(bcnBin, "--home", homeDir, "run")
	cmd.Env = CleanEnv(extraEnv)
	cmd.Stdout = lf
	cmd.Stderr = lf
	if err := cmd.Start(); err != nil {
		_ = lf.Close()
		return nil, fmt.Errorf("start bcn run: %w", err)
	}
	node := &RunningBCN{homeDir: homeDir, logPath: logPath, cmd: cmd, logFile: lf, done: make(chan error, 1)}
	go func() {
		err := cmd.Wait()
		node.mu.Lock()
		node.exited, node.exitErr = true, err
		node.mu.Unlock()
		node.done <- err
	}()

	deadline := time.Now().Add(45 * time.Second)
	for time.Now().Before(deadline) {
		if exited, err := node.Exited(); exited {
			return nil, fmt.Errorf("bcn run exited before ready (%v):\n%s", err, node.LogText())
		}
		if node.endpointReady() {
			return node, nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	_ = node.Stop()
	return nil, fmt.Errorf("timed out waiting for the bcn IPC endpoint:\n%s", node.LogText())
}

func (n *RunningBCN) endpointReady() bool {
	if runtime.GOOS == "windows" {
		// a named pipe has no file to look for; the first audit event shows the node runs
		return len(n.Events()) > 0
	}
	conn, err := net.DialTimeout("unix", filepath.Join(DataDir(n.homeDir), "bcn.sock"), time.Second)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// Exited reports whether the bcn process has already exited.
func (n *RunningBCN) Exited() (bool, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.exited, n.exitErr
}

// PID returns the OS process ID of the running bcn node.
func (n *RunningBCN) PID() int {
	if n.cmd != nil && n.cmd.Process != nil {
		return n.cmd.Process.Pid
	}
	return 0
}

// Stop shuts the node down gracefully (SIGTERM; Kill on Windows) and closes its log.
func (n *RunningBCN) Stop() error {
	n.mu.Lock()
	if n.stopped {
		n.mu.Unlock()
		return nil
	}
	n.stopped = true
	alreadyExited, exitErr := n.exited, n.exitErr
	n.mu.Unlock()

	var waitErr error
	if alreadyExited {
		waitErr = exitErr
	} else {
		if n.cmd != nil && n.cmd.Process != nil {
			if runtime.GOOS == "windows" {
				_ = n.cmd.Process.Kill()
			} else {
				_ = SignalTerminate(n.cmd.Process)
			}
		}
		select {
		case waitErr = <-n.done:
		case <-time.After(20 * time.Second):
			if n.cmd != nil && n.cmd.Process != nil {
				_ = n.cmd.Process.Kill()
			}
			waitErr = <-n.done
		}
	}
	n.Events() // read what the node logged while stopping
	if n.logFile != nil {
		_ = n.logFile.Close()
	}
	return waitErr
}

// LogText returns the node log written so far.
func (n *RunningBCN) LogText() string {
	raw, _ := os.ReadFile(n.logPath)
	return string(raw)
}

// logLine is a phuslu/log JSON record; audit records are its message.
type logLine struct {
	Message   string `json:"message"`
	Msg       string `json:"msg"`
	Publisher string `json:"publisher"`
}

// Events reads the audit events the node has logged so far, in order.
func (n *RunningBCN) Events() []AuditEvent {
	n.evMu.Lock()
	defer n.evMu.Unlock()
	f, err := os.Open(n.logPath)
	if err == nil {
		if _, err := f.Seek(n.offset, 0); err == nil {
			var buf bytes.Buffer
			read, _ := buf.ReadFrom(f)
			n.offset += read
			data := append(n.tail, buf.Bytes()...)
			end := bytes.LastIndexByte(data, '\n')
			if end < 0 {
				n.tail = data
			} else {
				n.tail = append([]byte(nil), data[end+1:]...)
				sc := bufio.NewScanner(bytes.NewReader(data[:end+1]))
				sc.Buffer(make([]byte, 64<<10), 64<<20)
				for sc.Scan() {
					if ev, ok := parseAuditLine(sc.Bytes()); ok {
						n.events = append(n.events, ev)
					}
				}
			}
		}
		_ = f.Close()
	}
	return append([]AuditEvent(nil), n.events...)
}

func parseAuditLine(line []byte) (AuditEvent, bool) {
	var l logLine
	if len(line) == 0 || line[0] != '{' || json.Unmarshal(line, &l) != nil || l.Publisher != "audit" {
		return AuditEvent{}, false
	}
	msg := l.Message
	if msg == "" {
		msg = l.Msg
	}
	var ev AuditEvent
	if json.Unmarshal([]byte(msg), &ev) != nil || ev.Name == "" {
		return AuditEvent{}, false
	}
	if len(ev.RawPayload) > 0 && ev.RawPayload[0] == '{' {
		_ = json.Unmarshal(ev.RawPayload, &ev.Payload)
	}
	return ev, true
}

// EventCount is how many audit events were logged so far; pass it to EventsSince.
func (n *RunningBCN) EventCount() int { return len(n.Events()) }

// EventsSince returns the audit events after the first count.
func (n *RunningBCN) EventsSince(count int) []AuditEvent {
	evs := n.Events()
	if count >= len(evs) {
		return nil
	}
	return evs[count:]
}

// WaitEvent waits up to timeout for an audit event after the first count that match
// accepts.
func (n *RunningBCN) WaitEvent(timeout time.Duration, count int, match func(AuditEvent) bool) (AuditEvent, error) {
	deadline := time.Now().Add(timeout)
	for {
		for _, ev := range n.EventsSince(count) {
			if match(ev) {
				return ev, nil
			}
		}
		if exited, err := n.Exited(); exited {
			return AuditEvent{}, fmt.Errorf("bcn exited (%v)", err)
		}
		if time.Now().After(deadline) {
			return AuditEvent{}, errors.New("timed out waiting for audit event")
		}
		time.Sleep(150 * time.Millisecond)
	}
}

// DumpEventsToFile writes every audit event as JSON lines to path.
func (n *RunningBCN) DumpEventsToFile(path string) {
	f, err := os.Create(path)
	if err != nil {
		return
	}
	defer f.Close()
	for _, ev := range n.Events() {
		line, _ := json.Marshal(struct {
			AuditEvent
			Payload json.RawMessage `json:"payload"`
		}{ev, ev.RawPayload})
		_, _ = f.Write(append(line, '\n'))
	}
}

// Remote calls service.method on the running node over its IPC socket, as `bcn agent`
// does, and returns the decoded result.
func (n *RunningBCN) Remote(service, method string, args ...any) (any, error) {
	return RemoteCall(n.homeDir, service, method, args...)
}

// RemoteCall calls service.method on the node whose home is homeDir over its IPC
// socket. Unix only: Windows nodes listen on a named pipe.
func RemoteCall(homeDir, service, method string, args ...any) (any, error) {
	if runtime.GOOS == "windows" {
		return nil, errors.New("bcn IPC over named pipes is not supported by the acceptance runner")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", filepath.Join(DataDir(homeDir), "bcn.sock"))
	if err != nil {
		return nil, fmt.Errorf("dial bcn IPC: %w", err)
	}
	defer conn.Close()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	if args == nil {
		args = []any{}
	}
	id := "acceptance-" + RandomHex(8)
	frame, _ := json.Marshal(map[string]any{
		"kind": "call", "id": id,
		"request": map[string]any{"service": service, "method": method, "args": args},
	})
	if _, err := conn.Write(append(frame, '\n')); err != nil {
		return nil, err
	}
	sc := bufio.NewScanner(conn)
	sc.Buffer(make([]byte, 64<<10), 64<<20)
	for sc.Scan() {
		var rep struct {
			ID       string `json:"id"`
			Response struct {
				Kind    string `json:"kind"`
				Value   any    `json:"value"`
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"response"`
		}
		if json.Unmarshal(sc.Bytes(), &rep) != nil || rep.ID != id {
			continue
		}
		if rep.Response.Kind == "error" {
			return nil, fmt.Errorf("%s.%s: %s: %s", service, method, rep.Response.Type, rep.Response.Message)
		}
		return rep.Response.Value, nil
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return nil, fmt.Errorf("%s.%s: connection closed without an answer", service, method)
}

// ApprovePendingReviews lets in every conversation of agentID still waiting for review
// and reports how many it let in.
func (n *RunningBCN) ApprovePendingReviews(agentID string) int {
	res, err := n.Remote("collaboration", "pending_contacts", agentID)
	if err != nil {
		return 0
	}
	targets, _ := res.([]any)
	approved := 0
	for _, t := range targets {
		target, _ := t.(map[string]any)
		thread, _ := target["thread_id"].(string)
		if thread == "" {
			continue
		}
		if _, err := n.Remote("collaboration", "review_contact", thread, "approved"); err == nil {
			approved++
		}
	}
	return approved
}
