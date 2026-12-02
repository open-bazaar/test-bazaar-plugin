package main

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/open-bazaar/test-bazaar-plugin/pkg/bcnacceptance"
)

type sourceEventPayload struct {
	SourceID     string `json:"source_id"`
	Sequence     int64  `json:"sequence"`
	Direction    string `json:"direction"`
	Data         string `json:"data"`
	OccurredAtMs int64  `json:"occurred_at_ms"`
	MonotonicNs  int64  `json:"monotonic_ns"`
}

type sourceClosedPayload struct {
	SourceID   string `json:"source_id"`
	Sequence   int64  `json:"sequence"`
	ReturnCode *int64 `json:"returncode"`
}

type turnAuditEnvelope struct {
	Payload struct {
		Type  string `json:"type"`
		Model string `json:"model"`
		Call  *struct {
			CallID     string          `json:"call_id"`
			Name       string          `json:"name"`
			DurationMs *int64          `json:"duration_ms"`
			Detail     json.RawMessage `json:"detail"`
		} `json:"call"`
	} `json:"payload"`
}

type detailKindEnvelope struct {
	Kind string `json:"kind"`
}

type commandDetailPayload struct {
	Kind     string  `json:"kind"`
	Command  string  `json:"command"`
	CWD      string  `json:"cwd"`
	Output   *string `json:"output"`
	ExitCode *int64  `json:"exit_code"`
}

// approvalCallID resolves the tool call id from an approval record according to field:
// "request_id" reads ApprovalRecord.RequestID directly; any other value walks dot-separated
// keys inside ApprovalRecord.Details (e.g. "itemId" for Codex, "toolCall.toolCallId" for ACP).
func approvalCallID(a bcnacceptance.ApprovalRecord, field string) string {
	if field == "request_id" {
		return a.RequestID
	}
	var cur any = a.Details
	for _, part := range strings.Split(field, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return ""
		}
		cur = m[part]
	}
	s, _ := cur.(string)
	return s
}

// verifyAuditInvariants enforces the opt-in audit checks declared in profile:
// source event sequence/monotonicity/close parity, model reporting on active turns,
// and command tool call detail shape.
func verifyAuditInvariants(events []bcnacceptance.AuditEvent, profile HarnessProfile) error {
	if !profile.VerifySourceAudit && profile.VerifyModelUpdated == "" && profile.CommandDetailMode == "" {
		return nil
	}

	sources := map[string][]sourceEventPayload{}
	closed := map[string]sourceClosedPayload{}
	answered := map[string]map[string]bool{}
	reported := map[string]map[string]bool{}
	type turnKey struct{ session, turn string }
	turns := map[turnKey]bool{}

	for _, ev := range events {
		switch ev.Name {
		case "harness.source.sent", "harness.source.received":
			if !profile.VerifySourceAudit && profile.VerifyModelUpdated == "" {
				continue
			}
			var src sourceEventPayload
			if err := json.Unmarshal(ev.RawPayload, &src); err != nil {
				return fmt.Errorf("invalid %s payload: %w", ev.Name, err)
			}
			if profile.VerifySourceAudit {
				if ev.Name != "harness.source."+src.Direction {
					return fmt.Errorf("source event %s has mismatched direction %q", ev.Name, src.Direction)
				}
				sessionID, _ := ev.Context["session_id"].(string)
				if sessionID == "" {
					return fmt.Errorf("source event %s missing context.session_id", ev.Name)
				}
				if ev.ObservedAtMs < src.OccurredAtMs {
					return fmt.Errorf("source event %s observed_at_ms (%d) < occurred_at_ms (%d)", ev.Name, ev.ObservedAtMs, src.OccurredAtMs)
				}
				sources[src.SourceID] = append(sources[src.SourceID], src)
			}
			if profile.VerifyModelUpdated != "" && src.Direction == "received" {
				if model := extractSessionModel(profile.VerifyModelUpdated, src.Data); model != "" {
					sessionID, _ := ev.Context["session_id"].(string)
					if answered[sessionID] == nil {
						answered[sessionID] = map[string]bool{}
					}
					answered[sessionID][model] = true
				}
			}
		case "harness.source.closed":
			if !profile.VerifySourceAudit {
				continue
			}
			var cl sourceClosedPayload
			if err := json.Unmarshal(ev.RawPayload, &cl); err != nil {
				return fmt.Errorf("invalid harness.source.closed payload: %w", err)
			}
			closed[cl.SourceID] = cl
		case "harness.content.delta", "harness.tool.started", "harness.completed":
			if profile.VerifyModelUpdated == "" {
				continue
			}
			sid, _ := ev.Context["session_id"].(string)
			tid, _ := ev.Context["turn_id"].(string)
			turns[turnKey{sid, tid}] = true
		case "harness.model.updated":
			if profile.VerifyModelUpdated == "" {
				continue
			}
			var env turnAuditEnvelope
			if err := json.Unmarshal(ev.RawPayload, &env); err != nil {
				return fmt.Errorf("invalid harness.model.updated payload: %w", err)
			}
			if env.Payload.Type != "model.updated" || env.Payload.Model == "" {
				return fmt.Errorf("harness.model.updated missing model: %s", string(ev.RawPayload))
			}
			tid, _ := ev.Context["turn_id"].(string)
			if reported[tid] == nil {
				reported[tid] = map[string]bool{}
			}
			reported[tid][env.Payload.Model] = true
		case "harness.tool.completed", "harness.tool.failed":
			if profile.CommandDetailMode == "" {
				continue
			}
			var env turnAuditEnvelope
			if err := json.Unmarshal(ev.RawPayload, &env); err != nil {
				return fmt.Errorf("invalid %s payload: %w", ev.Name, err)
			}
			if env.Payload.Call != nil && len(env.Payload.Call.Detail) > 0 && string(env.Payload.Call.Detail) != "null" {
				var dk detailKindEnvelope
				if err := json.Unmarshal(env.Payload.Call.Detail, &dk); err != nil {
					return fmt.Errorf("invalid %s detail: %w", ev.Name, err)
				}
				if dk.Kind != "command" {
					continue
				}
				var d commandDetailPayload
				if err := json.Unmarshal(env.Payload.Call.Detail, &d); err != nil {
					return fmt.Errorf("invalid %s command detail: %w", ev.Name, err)
				}
				completed := ev.Name == "harness.tool.completed"
				switch profile.CommandDetailMode {
				case "exit_and_cwd":
					if d.Command == "" || d.CWD == "" {
						return fmt.Errorf("%s command detail missing command or cwd: %s", ev.Name, string(ev.RawPayload))
					}
					if env.Payload.Call.DurationMs == nil {
						return fmt.Errorf("%s command call missing duration_ms: %s", ev.Name, string(ev.RawPayload))
					}
					exitZero := d.ExitCode != nil && *d.ExitCode == 0
					if exitZero != completed {
						return fmt.Errorf("%s command exit_code=%v inconsistent with completion state", ev.Name, d.ExitCode)
					}
				case "output_only":
					if d.Command == "" || d.Output == nil {
						return fmt.Errorf("%s command detail missing command or output: %s", ev.Name, string(ev.RawPayload))
					}
					if d.ExitCode != nil || d.CWD != "" {
						return fmt.Errorf("%s expected nil exit_code and empty cwd: %s", ev.Name, string(ev.RawPayload))
					}
					if env.Payload.Call.DurationMs == nil {
						return fmt.Errorf("%s command call missing duration_ms: %s", ev.Name, string(ev.RawPayload))
					}
				case "output_on_complete":
					if d.Command == "" {
						return fmt.Errorf("%s command detail missing command: %s", ev.Name, string(ev.RawPayload))
					}
					if completed && d.Output == nil {
						return fmt.Errorf("%s command detail missing output: %s", ev.Name, string(ev.RawPayload))
					}
				default:
					return fmt.Errorf("unknown command_detail_mode %q", profile.CommandDetailMode)
				}
			}
		}
	}

	if profile.VerifySourceAudit {
		if len(sources) == 0 {
			return fmt.Errorf("no harness.source.sent/received audit events recorded")
		}
		if len(sources) != len(closed) {
			return fmt.Errorf("source close mismatch: opened=%d closed=%d", len(sources), len(closed))
		}
		for id := range sources {
			if _, ok := closed[id]; !ok {
				return fmt.Errorf("source %s never emitted harness.source.closed", id)
			}
		}
		for id := range closed {
			if _, ok := sources[id]; !ok {
				return fmt.Errorf("harness.source.closed emitted for unknown source %s", id)
			}
		}
		coverage := map[string]any{}
		for id, msgs := range sources {
			sort.Slice(msgs, func(i, j int) bool { return msgs[i].Sequence < msgs[j].Sequence })
			cl := closed[id]
			if int64(len(msgs)) != cl.Sequence {
				return fmt.Errorf("source %s closed at sequence %d, but %d events were recorded", id, cl.Sequence, len(msgs))
			}
			hasSent, hasRecv := false, false
			sentCount, recvCount := 0, 0
			methods := map[string]bool{}
			for i, m := range msgs {
				wantSeq := int64(i + 1)
				if m.Sequence != wantSeq {
					return fmt.Errorf("source %s sequence gap: got %d, want %d", id, m.Sequence, wantSeq)
				}
				if i > 0 && msgs[i-1].MonotonicNs > m.MonotonicNs {
					return fmt.Errorf("source %s monotonic_ns went backwards at seq %d (%d > %d)", id, m.Sequence, msgs[i-1].MonotonicNs, m.MonotonicNs)
				}
				switch m.Direction {
				case "sent":
					hasSent = true
					sentCount++
				case "received":
					hasRecv = true
					recvCount++
				}
				var pkt struct {
					Method string `json:"method"`
				}
				if json.Unmarshal([]byte(m.Data), &pkt) == nil && pkt.Method != "" {
					methods[pkt.Method] = true
				}
			}
			if !hasSent || !hasRecv {
				return fmt.Errorf("source %s missing direction(s): sent=%v received=%v", id, hasSent, hasRecv)
			}
			methodList := make([]string, 0, len(methods))
			for m := range methods {
				methodList = append(methodList, m)
			}
			sort.Strings(methodList)
			coverage[id] = map[string]any{
				"messages": len(msgs),
				"sent":     sentCount,
				"received": recvCount,
				"closed":   cl,
				"methods":  methodList,
			}
		}
		if summary, err := json.Marshal(map[string]any{"source_audit_coverage": coverage}); err == nil {
			fmt.Println(string(summary))
		}
	}

	if profile.VerifyModelUpdated != "" {
		if len(turns) == 0 {
			return fmt.Errorf("no harness turn activity audit events recorded")
		}
		for tk := range turns {
			models := reported[tk.turn]
			if len(models) == 0 {
				return fmt.Errorf("turn %s (session %s) emitted no harness.model.updated", tk.turn, tk.session)
			}
			if expected := answered[tk.session]; len(expected) > 0 {
				for m := range models {
					if !expected[m] {
						return fmt.Errorf("turn %s reported model %q not in session %s models %v", tk.turn, m, tk.session, expected)
					}
				}
			}
		}
	}
	return nil
}

func extractSessionModel(mode, raw string) string {
	switch mode {
	case "codex":
		var pkt struct {
			Result map[string]any `json:"result"`
		}
		if json.Unmarshal([]byte(raw), &pkt) != nil || pkt.Result == nil {
			return ""
		}
		if _, hasThread := pkt.Result["thread"]; !hasThread {
			return ""
		}
		model, _ := pkt.Result["model"].(string)
		return model
	case "claudecode":
		var pkt struct {
			Type    string `json:"type"`
			Subtype string `json:"subtype"`
			Model   string `json:"model"`
		}
		if json.Unmarshal([]byte(raw), &pkt) == nil && pkt.Type == "system" && pkt.Subtype == "init" {
			return pkt.Model
		}
	case "acp":
		var pkt struct {
			Method string         `json:"method"`
			Result map[string]any `json:"result"`
			Params struct {
				Update map[string]any `json:"update"`
			} `json:"params"`
		}
		if json.Unmarshal([]byte(raw), &pkt) != nil {
			return ""
		}
		if pkt.Result != nil {
			return acpCurrentOption(pkt.Result, "model")
		}
		if pkt.Method == "session/update" && pkt.Params.Update != nil {
			return acpCurrentOption(pkt.Params.Update, "model")
		}
	}
	return ""
}

func acpCurrentOption(obj map[string]any, id string) string {
	opts, _ := obj["configOptions"].([]any)
	for _, raw := range opts {
		opt, _ := raw.(map[string]any)
		if opt["id"] == id || opt["category"] == id {
			if v, _ := opt["currentValue"].(string); v != "" {
				return v
			}
		}
	}
	return ""
}

// openSessionSources returns the source_ids observed for sessionID in events
// that have not yet emitted harness.source.closed, in first-seen order.
func openSessionSources(events []bcnacceptance.AuditEvent, sessionID string) ([]string, error) {
	if sessionID == "" {
		return nil, nil
	}
	seen := map[string]bool{}
	var order []string
	closed := map[string]bool{}
	for _, ev := range events {
		switch ev.Name {
		case "harness.source.sent", "harness.source.received":
			sid, _ := ev.Context["session_id"].(string)
			if sid != sessionID {
				continue
			}
			var src sourceEventPayload
			if err := json.Unmarshal(ev.RawPayload, &src); err != nil {
				return nil, fmt.Errorf("invalid %s payload: %w", ev.Name, err)
			}
			if src.SourceID != "" && !seen[src.SourceID] {
				seen[src.SourceID] = true
				order = append(order, src.SourceID)
			}
		case "harness.source.closed":
			if sid, _ := ev.Context["session_id"].(string); sid != "" && sid != sessionID {
				continue
			}
			var cl sourceClosedPayload
			if err := json.Unmarshal(ev.RawPayload, &cl); err != nil {
				return nil, fmt.Errorf("invalid harness.source.closed payload: %w", err)
			}
			if cl.SourceID != "" {
				closed[cl.SourceID] = true
			}
		}
	}
	var open []string
	for _, id := range order {
		if !closed[id] {
			open = append(open, id)
		}
	}
	return open, nil
}

// sourceCloseTracker tracks the specific source_ids whose harness.source.closed
// audit events must arrive before recovery sends the next turn.
type sourceCloseTracker struct {
	sessionID string
	pending   map[string]bool
}

func newSourceCloseTracker(sessionID string, sourceIDs []string) *sourceCloseTracker {
	pending := make(map[string]bool, len(sourceIDs))
	for _, id := range sourceIDs {
		if id != "" {
			pending[id] = true
		}
	}
	return &sourceCloseTracker{
		sessionID: sessionID,
		pending:   pending,
	}
}

func (t *sourceCloseTracker) observe(ev bcnacceptance.AuditEvent) (bool, error) {
	if ev.Name != "harness.source.closed" {
		return len(t.pending) == 0, nil
	}
	if t.sessionID != "" {
		if sid, _ := ev.Context["session_id"].(string); sid != "" && sid != t.sessionID {
			return len(t.pending) == 0, nil
		}
	}
	var cl sourceClosedPayload
	if err := json.Unmarshal(ev.RawPayload, &cl); err != nil {
		return false, fmt.Errorf("invalid harness.source.closed payload: %w", err)
	}
	delete(t.pending, cl.SourceID)
	return len(t.pending) == 0, nil
}

func (t *sourceCloseTracker) remaining() []string {
	out := make([]string, 0, len(t.pending))
	for id := range t.pending {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

func waitForSourcesClosed(n *bcnacceptance.RunningBCN, afterCount int, sessionID string, sourceIDs []string, timeout time.Duration) error {
	return waitForSourcesClosedWith(n.EventsSince, n.Exited, afterCount, sessionID, sourceIDs, timeout, 50*time.Millisecond)
}

func waitForSourcesClosedWith(
	eventsSince func(int) []bcnacceptance.AuditEvent,
	exited func() (bool, error),
	afterCount int,
	sessionID string,
	sourceIDs []string,
	timeout time.Duration,
	pollInterval time.Duration,
) error {
	tracker := newSourceCloseTracker(sessionID, sourceIDs)
	if len(tracker.remaining()) == 0 {
		return nil
	}
	idx := afterCount
	deadline := time.Now().Add(timeout)
	for {
		for _, ev := range eventsSince(idx) {
			idx++
			done, err := tracker.observe(ev)
			if err != nil {
				return err
			}
			if done {
				return nil
			}
		}
		if done, err := exited(); done {
			return fmt.Errorf("bcn exited while waiting for harness.source.closed (%v); remaining=%v", err, tracker.remaining())
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("timed out waiting for harness.source.closed for %v", tracker.remaining())
		}
		time.Sleep(pollInterval)
	}
}
