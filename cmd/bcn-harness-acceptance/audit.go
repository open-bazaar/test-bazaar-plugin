package main

import (
	"encoding/json"
	"fmt"
	"sort"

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
			CallID     string  `json:"call_id"`
			Name       string  `json:"name"`
			DurationMs *int64  `json:"duration_ms"`
			Detail     *struct {
				Kind     string `json:"kind"`
				Command  string `json:"command"`
				CWD      string `json:"cwd"`
				ExitCode *int64 `json:"exit_code"`
			} `json:"detail"`
		} `json:"call"`
	} `json:"payload"`
}

// verifyAuditInvariants enforces the audit checks 0.3's bcc_application.py runs on
// every scenario shutdown: source event sequence/monotonicity/close parity, model
// reporting on every active turn, and command tool call detail completeness.
func verifyAuditInvariants(events []bcnacceptance.AuditEvent) error {
	sources := map[string][]sourceEventPayload{}
	closed := map[string]sourceClosedPayload{}
	answered := map[string]map[string]bool{}
	reported := map[string]map[string]bool{}
	type turnKey struct{ session, turn string }
	turns := map[turnKey]bool{}

	for _, ev := range events {
		switch ev.Name {
		case "harness.source.sent", "harness.source.received":
			var src sourceEventPayload
			if err := json.Unmarshal(ev.RawPayload, &src); err != nil {
				return fmt.Errorf("invalid %s payload: %w", ev.Name, err)
			}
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
			if src.Direction == "received" {
				if model := extractSessionModel(src.Data); model != "" {
					if answered[sessionID] == nil {
						answered[sessionID] = map[string]bool{}
					}
					answered[sessionID][model] = true
				}
			}
		case "harness.source.closed":
			var cl sourceClosedPayload
			if err := json.Unmarshal(ev.RawPayload, &cl); err != nil {
				return fmt.Errorf("invalid harness.source.closed payload: %w", err)
			}
			closed[cl.SourceID] = cl
		case "harness.content.delta", "harness.tool.started", "harness.completed":
			sid, _ := ev.Context["session_id"].(string)
			tid, _ := ev.Context["turn_id"].(string)
			turns[turnKey{sid, tid}] = true
		case "harness.model.updated":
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
			var env turnAuditEnvelope
			if err := json.Unmarshal(ev.RawPayload, &env); err != nil {
				return fmt.Errorf("invalid %s payload: %w", ev.Name, err)
			}
			if env.Payload.Call != nil && env.Payload.Call.Detail != nil && env.Payload.Call.Detail.Kind == "command" {
				d := env.Payload.Call.Detail
				if d.Command == "" || d.CWD == "" {
					return fmt.Errorf("%s command detail missing command or cwd: %s", ev.Name, string(ev.RawPayload))
				}
				if env.Payload.Call.DurationMs == nil {
					return fmt.Errorf("%s command call missing duration_ms: %s", ev.Name, string(ev.RawPayload))
				}
				exitZero := d.ExitCode != nil && *d.ExitCode == 0
				completed := ev.Name == "harness.tool.completed"
				if exitZero != completed {
					return fmt.Errorf("%s command exit_code=%v inconsistent with completion state", ev.Name, d.ExitCode)
				}
			}
		}
	}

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
	return nil
}

// extractSessionModel mirrors 0.3 provider.session_model for Codex thread/start and
// thread/resume JSON-RPC answers.
func extractSessionModel(raw string) string {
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
}
