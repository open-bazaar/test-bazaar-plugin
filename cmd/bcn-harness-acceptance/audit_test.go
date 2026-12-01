package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/open-bazaar/test-bazaar-plugin/pkg/bcnacceptance"
)

func makeAudit(name string, observedMs int64, ctx map[string]any, payload any) bcnacceptance.AuditEvent {
	raw, _ := json.Marshal(payload)
	return bcnacceptance.AuditEvent{
		Name:         name,
		ObservedAtMs: observedMs,
		Context:      ctx,
		RawPayload:   raw,
	}
}

func TestVerifyAuditInvariantsPass(t *testing.T) {
	rc := int64(0)
	dur := int64(42)
	exit0 := int64(0)
	exit1 := int64(1)
	events := []bcnacceptance.AuditEvent{
		makeAudit("harness.source.sent", 1005, map[string]any{"session_id": "s1"}, map[string]any{
			"source_id": "src1", "sequence": 1, "direction": "sent",
			"data": `{"id":1,"method":"thread/start"}`, "occurred_at_ms": 1000, "monotonic_ns": 10,
		}),
		makeAudit("harness.source.received", 1010, map[string]any{"session_id": "s1"}, map[string]any{
			"source_id": "src1", "sequence": 2, "direction": "received",
			"data": `{"id":1,"result":{"thread":{"id":"th1"},"model":"m1"}}`, "occurred_at_ms": 1008, "monotonic_ns": 20,
		}),
		makeAudit("harness.model.updated", 1015, map[string]any{"session_id": "s1", "turn_id": "t1"}, map[string]any{
			"payload": map[string]any{"type": "model.updated", "model": "m1"},
		}),
		makeAudit("harness.tool.completed", 1020, map[string]any{"session_id": "s1", "turn_id": "t1"}, map[string]any{
			"payload": map[string]any{
				"type": "tool.completed",
				"call": map[string]any{
					"call_id": "c1", "name": "bcc", "duration_ms": dur,
					"detail": map[string]any{"kind": "command", "command": "bcc message check", "cwd": "/w", "exit_code": exit0},
				},
			},
		}),
		makeAudit("harness.tool.failed", 1025, map[string]any{"session_id": "s1", "turn_id": "t1"}, map[string]any{
			"payload": map[string]any{
				"type": "tool.failed",
				"call": map[string]any{
					"call_id": "c2", "name": "bcc", "duration_ms": dur,
					"detail": map[string]any{"kind": "command", "command": "bcc message check", "cwd": "/w", "exit_code": exit1},
				},
			},
		}),
		makeAudit("harness.completed", 1030, map[string]any{"session_id": "s1", "turn_id": "t1"}, map[string]any{
			"payload": map[string]any{"type": "completed"},
		}),
		makeAudit("harness.source.closed", 1040, map[string]any{"session_id": "s1"}, map[string]any{
			"source_id": "src1", "sequence": 2, "returncode": rc,
		}),
	}
	if err := verifyAuditInvariants(events); err != nil {
		t.Fatalf("verifyAuditInvariants failed: %v", err)
	}
}

func TestVerifyAuditInvariantsCatchesViolations(t *testing.T) {
	base := []bcnacceptance.AuditEvent{
		makeAudit("harness.source.sent", 1005, map[string]any{"session_id": "s1"}, map[string]any{
			"source_id": "src1", "sequence": 1, "direction": "sent",
			"data": `{"id":1,"method":"thread/start"}`, "occurred_at_ms": 1000, "monotonic_ns": 10,
		}),
		makeAudit("harness.source.received", 1010, map[string]any{"session_id": "s1"}, map[string]any{
			"source_id": "src1", "sequence": 2, "direction": "received",
			"data": `{"id":1,"result":{"thread":{"id":"th1"},"model":"m1"}}`, "occurred_at_ms": 1008, "monotonic_ns": 20,
		}),
		makeAudit("harness.completed", 1030, map[string]any{"session_id": "s1", "turn_id": "t1"}, map[string]any{
			"payload": map[string]any{"type": "completed"},
		}),
	}
	// Missing harness.source.closed
	if err := verifyAuditInvariants(base); err == nil || !strings.Contains(err.Error(), "close") {
		t.Fatalf("expected close mismatch error, got %v", err)
	}
	// With close, still missing harness.model.updated
	withClose := append(append([]bcnacceptance.AuditEvent(nil), base...),
		makeAudit("harness.source.closed", 1040, map[string]any{"session_id": "s1"}, map[string]any{
			"source_id": "src1", "sequence": 2, "returncode": 0,
		}))
	if err := verifyAuditInvariants(withClose); err == nil || !strings.Contains(err.Error(), "model.updated") {
		t.Fatalf("expected missing model.updated error, got %v", err)
	}
}
