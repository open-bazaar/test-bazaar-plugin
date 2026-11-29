package bcnacceptance

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"time"
)

// AuditEvent mirrors a single event returned by BCN admin IPC events.since.
type AuditEvent struct {
	ID           string         `json:"id,omitempty"`
	Seq          int64          `json:"seq"`
	RunID        string         `json:"runId"`
	Type         string         `json:"type"`
	Level        string         `json:"level,omitempty"`
	AgentID      string         `json:"agentId"`
	ActorID      string         `json:"actorId"`
	PluginID     string         `json:"pluginId"`
	OccurredAtMs int64          `json:"occurredAtMs,omitempty"`
	MonotonicNs  int64          `json:"monotonicNs,omitempty"`
	Context      map[string]any `json:"context,omitempty"`
	Payload      map[string]any `json:"payload"`
	Error        map[string]any `json:"error,omitempty"`
	CreatedAt    int64          `json:"createdAt"`
}

// ReviewConversation mirrors a pending conversation returned by reviews.list.
type ReviewConversation struct {
	ID              string `json:"id"`
	AgentID         string `json:"agentId"`
	ChannelID       string `json:"channelId"`
	Target          string `json:"target"`
	ConversationKey string `json:"conversationKey"`
	ProviderTarget  string `json:"providerTarget"`
	Kind            string `json:"kind"`
	ReviewStatus    string `json:"reviewStatus"`
}

// InspectReport mirrors an entry returned by agents.inspect.
type InspectReport struct {
	AgentID   string `json:"agentId"`
	HarnessID string `json:"harnessId"`
	PluginID  string `json:"pluginId"`
	Result    struct {
		Available bool   `json:"available"`
		Version   string `json:"version"`
		Error     string `json:"error"`
		Models    []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"models"`
		Skills []struct {
			Name string `json:"name"`
		} `json:"skills"`
		MCPServers []struct {
			Name       string `json:"name"`
			Connection string `json:"connection,omitempty"`
			Auth       string `json:"auth,omitempty"`
			Status     string `json:"status,omitempty"`
			Error      string `json:"error,omitempty"`
			Tools      []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"mcpServers"`
	} `json:"result"`
}

// RunningBCN manages a live bcn run child process and its admin IPC channel.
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

	recMu       sync.Mutex
	recEvents   []AuditEvent
	recCursor   int64
	recStopCh   chan struct{}
	recStopOnce sync.Once
	recDone     chan struct{}
}

// StartBCNNode launches `bcn --home <homeDir> run` and waits until admin IPC is ready.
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
	node := &RunningBCN{
		homeDir:   homeDir,
		logPath:   logPath,
		cmd:       cmd,
		logFile:   lf,
		done:      make(chan error, 1),
		recStopCh: make(chan struct{}),
		recDone:   make(chan struct{}),
	}
	go func() {
		err := cmd.Wait()
		node.mu.Lock()
		node.exited = true
		node.exitErr = err
		node.mu.Unlock()
		node.done <- err
	}()

	deadline := time.Now().Add(45 * time.Second)
	adminFile := filepath.Join(homeDir, "runtime", "admin-ipc.json")
	for time.Now().Before(deadline) {
		if exited, err := node.Exited(); exited {
			raw, _ := os.ReadFile(logPath)
			return nil, fmt.Errorf("bcn run exited before ready (%v):\n%s", err, string(raw))
		}
		raw, _ := os.ReadFile(logPath)
		if bytes.Contains(raw, []byte("bcn ready")) {
			if _, statErr := os.Stat(adminFile); statErr == nil {
				node.startEventRecorder()
				return node, nil
			}
		}
		time.Sleep(150 * time.Millisecond)
	}
	close(node.recDone)
	_ = node.Stop()
	raw, _ := os.ReadFile(logPath)
	return nil, fmt.Errorf("timed out waiting for bcn ready:\n%s", string(raw))
}

// Exited reports whether the bcn process has already exited.
func (n *RunningBCN) Exited() (bool, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.exited, n.exitErr
}

// PID returns the OS process ID of the running bcn daemon.
func (n *RunningBCN) PID() int {
	if n.cmd != nil && n.cmd.Process != nil {
		return n.cmd.Process.Pid
	}
	return 0
}

func (n *RunningBCN) startEventRecorder() {
	go func() {
		defer close(n.recDone)
		ticker := time.NewTicker(150 * time.Millisecond)
		defer ticker.Stop()
		for {
			n.drainRecorder()
			select {
			case <-n.recStopCh:
				n.drainRecorder()
				return
			case <-ticker.C:
			}
		}
	}()
}

func (n *RunningBCN) drainRecorder() {
	n.recMu.Lock()
	cursor := n.recCursor
	n.recMu.Unlock()
	evs, err := n.EventsSinceAll(cursor)
	if err != nil || len(evs) == 0 {
		return
	}
	n.recMu.Lock()
	for _, ev := range evs {
		if ev.Seq > n.recCursor {
			n.recEvents = append(n.recEvents, ev)
			n.recCursor = ev.Seq
		}
	}
	n.recMu.Unlock()
}

func (n *RunningBCN) stopEventRecorder() {
	n.recStopOnce.Do(func() {
		if n.recStopCh != nil {
			close(n.recStopCh)
		}
	})
	if n.recDone != nil {
		select {
		case <-n.recDone:
		case <-time.After(3 * time.Second):
		}
	}
}

// RecordedEvents drains any pending events and returns the full lossless event log collected since startup.
func (n *RunningBCN) RecordedEvents() []AuditEvent {
	n.drainRecorder()
	n.recMu.Lock()
	defer n.recMu.Unlock()
	out := make([]AuditEvent, len(n.recEvents))
	copy(out, n.recEvents)
	return out
}

// Stop gracefully shuts down the bcn process and closes its log handle.
func (n *RunningBCN) Stop() error {
	n.stopEventRecorder()
	n.mu.Lock()
	if n.stopped {
		n.mu.Unlock()
		return nil
	}
	n.stopped = true
	alreadyExited := n.exited
	exitErr := n.exitErr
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
	if n.logFile != nil {
		_ = n.logFile.Close()
	}
	if runtime.GOOS == "windows" {
		return nil
	}
	return waitErr
}

// LogText returns the full contents of the node log file.
func (n *RunningBCN) LogText() string {
	raw, _ := os.ReadFile(n.logPath)
	return string(raw)
}

// AdminCall invokes a method on BCN's control IPC endpoint.
func (n *RunningBCN) AdminCall(method string, params any, resultOut any) error {
	raw, err := os.ReadFile(filepath.Join(n.homeDir, "runtime", "admin-ipc.json"))
	if err != nil {
		return err
	}
	var ep struct {
		Endpoint string `json:"endpoint"`
		Token    string `json:"token"`
	}
	if err := json.Unmarshal(raw, &ep); err != nil {
		return err
	}
	network := "unix"
	if runtime.GOOS == "windows" {
		network = "tcp"
	}
	conn, err := net.DialTimeout(network, ep.Endpoint, 5*time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))

	innerParams := map[string]any{
		"method": method,
		"params": params,
	}
	rawParams, err := json.Marshal(innerParams)
	if err != nil {
		return err
	}
	reqLine, err := json.Marshal(map[string]any{
		"token":  ep.Token,
		"method": "control.call",
		"params": json.RawMessage(rawParams),
	})
	if err != nil {
		return err
	}
	if _, err := conn.Write(append(reqLine, '\n')); err != nil {
		return err
	}
	sc := bufio.NewScanner(conn)
	sc.Buffer(make([]byte, 64<<10), 8<<20)
	if !sc.Scan() {
		if err := sc.Err(); err != nil {
			return err
		}
		return io.ErrUnexpectedEOF
	}
	var resp struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(sc.Bytes(), &resp); err != nil {
		return err
	}
	if resp.Error != nil {
		return fmt.Errorf("ipc %s error (%s): %s", method, resp.Error.Code, resp.Error.Message)
	}
	if resultOut != nil && len(resp.Result) > 0 {
		return json.Unmarshal(resp.Result, resultOut)
	}
	return nil
}

// EventsSince fetches one page of audit events with seq > afterSeq.
func (n *RunningBCN) EventsSince(afterSeq int64) ([]AuditEvent, error) {
	var resp struct {
		Events []AuditEvent `json:"events"`
	}
	if err := n.AdminCall("events.since", map[string]any{"afterSeq": afterSeq, "limit": 500}, &resp); err != nil {
		return nil, err
	}
	return resp.Events, nil
}

// EventsSinceAll paginates through all audit events with seq > afterSeq.
func (n *RunningBCN) EventsSinceAll(afterSeq int64) ([]AuditEvent, error) {
	var all []AuditEvent
	cursor := afterSeq
	for {
		page, err := n.EventsSince(cursor)
		if err != nil {
			if len(all) > 0 {
				return all, nil
			}
			return nil, err
		}
		if len(page) == 0 {
			break
		}
		all = append(all, page...)
		next := page[len(page)-1].Seq
		if next <= cursor {
			break
		}
		cursor = next
		if len(page) < 500 {
			break
		}
	}
	return all, nil
}

// LastEventSeq returns the latest audit event sequence number (or 0 if none).
func (n *RunningBCN) LastEventSeq() int64 {
	evs, err := n.EventsSinceAll(0)
	if err != nil || len(evs) == 0 {
		return 0
	}
	return evs[len(evs)-1].Seq
}

// WaitEvent polls until a matching audit event arrives or timeout elapses.
func (n *RunningBCN) WaitEvent(timeout time.Duration, afterSeq int64, match func(AuditEvent) bool) (AuditEvent, error) {
	deadline := time.Now().Add(timeout)
	cursor := afterSeq
	for time.Now().Before(deadline) {
		if exited, err := n.Exited(); exited {
			return AuditEvent{}, fmt.Errorf("bcn exited while waiting for audit event: %v", err)
		}
		evs, err := n.EventsSinceAll(cursor)
		if err == nil {
			for _, ev := range evs {
				if ev.Seq > cursor {
					cursor = ev.Seq
				}
				if match(ev) {
					return ev, nil
				}
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	return AuditEvent{}, errors.New("timed out waiting for matching audit event")
}

// ListPendingReviews returns all pending review conversations for agentID.
func (n *RunningBCN) ListPendingReviews(agentID string) ([]ReviewConversation, error) {
	var resp struct {
		Reviews []ReviewConversation `json:"reviews"`
	}
	if err := n.AdminCall("reviews.list", map[string]any{"agent": agentID, "status": "pending"}, &resp); err != nil {
		return nil, err
	}
	return resp.Reviews, nil
}

// ApprovePendingReviews approves all pending conversations for agentID.
func (n *RunningBCN) ApprovePendingReviews(agentID string) int {
	revs, err := n.ListPendingReviews(agentID)
	if err != nil {
		return 0
	}
	approved := 0
	for _, r := range revs {
		if err := n.AdminCall("reviews.decide", map[string]any{
			"agentId":        agentID,
			"conversationId": r.ID,
			"decision":       "approved",
		}, nil); err == nil {
			approved++
		}
	}
	return approved
}

// DumpEventsToFile writes all captured audit events to path as JSONL.
func (n *RunningBCN) DumpEventsToFile(path string) {
	evs := n.RecordedEvents()
	if len(evs) == 0 {
		var err error
		evs, err = n.EventsSinceAll(0)
		if err != nil {
			return
		}
	}
	var buf bytes.Buffer
	for _, ev := range evs {
		b, _ := json.Marshal(ev)
		buf.Write(b)
		buf.WriteByte('\n')
	}
	_ = os.WriteFile(path, buf.Bytes(), 0o644)
}

// InspectHarnesses invokes online agents.inspect for agentID.
func (n *RunningBCN) InspectHarnesses(agentID string) ([]InspectReport, error) {
	var resp struct {
		Inspections []InspectReport `json:"inspections"`
	}
	if err := n.AdminCall("agents.inspect", map[string]any{"agent": agentID, "refresh": true}, &resp); err != nil {
		return nil, err
	}
	return resp.Inspections, nil
}
