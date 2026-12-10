package main

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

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

func auditProfile() HarnessProfile {
	return HarnessProfile{
		VerifySourceAudit:  true,
		VerifyModelUpdated: true,
		CommandDetailMode:  "exit_and_cwd",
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
	if err := verifyAuditInvariants(events, auditProfile()); err != nil {
		t.Fatalf("verifyAuditInvariants failed: %v", err)
	}
	// Model reporting works without source audit enabled and without harness-specific wire parsing.
	modelOnly := []bcnacceptance.AuditEvent{
		makeAudit("harness.model.updated", 1015, map[string]any{"session_id": "s1", "turn_id": "t1"}, map[string]any{
			"payload": map[string]any{"type": "model.updated", "model": "any-provider/any-model"},
		}),
		makeAudit("harness.completed", 1030, map[string]any{"session_id": "s1", "turn_id": "t1"}, map[string]any{
			"payload": map[string]any{"type": "completed"},
		}),
	}
	if err := verifyAuditInvariants(modelOnly, HarnessProfile{VerifyModelUpdated: true}); err != nil {
		t.Fatalf("verifyAuditInvariants model-only failed: %v", err)
	}
	// Opt-out profile skips all checks cleanly.
	if err := verifyAuditInvariants(nil, HarnessProfile{}); err != nil {
		t.Fatalf("empty profile should skip audit invariants: %v", err)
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
	if err := verifyAuditInvariants(base, auditProfile()); err == nil || !strings.Contains(err.Error(), "close") {
		t.Fatalf("expected close mismatch error, got %v", err)
	}
	withClose := append(append([]bcnacceptance.AuditEvent(nil), base...),
		makeAudit("harness.source.closed", 1040, map[string]any{"session_id": "s1"}, map[string]any{
			"source_id": "src1", "sequence": 2, "returncode": 0,
		}))
	if err := verifyAuditInvariants(withClose, auditProfile()); err == nil || !strings.Contains(err.Error(), "model.updated") {
		t.Fatalf("expected missing model.updated error, got %v", err)
	}
	blankModel := []bcnacceptance.AuditEvent{
		makeAudit("harness.model.updated", 1015, map[string]any{"session_id": "s1", "turn_id": "t1"}, map[string]any{
			"payload": map[string]any{"type": "model.updated", "model": "   "},
		}),
		makeAudit("harness.completed", 1030, map[string]any{"session_id": "s1", "turn_id": "t1"}, map[string]any{
			"payload": map[string]any{"type": "completed"},
		}),
	}
	if err := verifyAuditInvariants(blankModel, HarnessProfile{VerifyModelUpdated: true}); err == nil || !strings.Contains(err.Error(), "missing model") {
		t.Fatalf("expected blank model error, got %v", err)
	}
}

func TestApprovalCallIDPaths(t *testing.T) {
	rec := bcnacceptance.ApprovalRecord{
		RequestID: "req-1",
		Details: map[string]any{
			"itemId":   "item-1",
			"toolCall": map[string]any{"toolCallId": "tc-1"},
		},
	}
	if got := approvalCallID(rec, "request_id"); got != "req-1" {
		t.Fatalf("request_id = %q", got)
	}
	if got := approvalCallID(rec, "itemId"); got != "item-1" {
		t.Fatalf("itemId = %q", got)
	}
	if got := approvalCallID(rec, "toolCall.toolCallId"); got != "tc-1" {
		t.Fatalf("toolCall.toolCallId = %q", got)
	}
}

func TestVerifyAuditInvariantsAllowsStructuredOtherDetailAndRejectsNonStringCommandOutput(t *testing.T) {
	profile := HarnessProfile{CommandDetailMode: "output_on_complete"}
	okEvents := []bcnacceptance.AuditEvent{
		makeAudit("harness.tool.completed", 1000, map[string]any{"session_id": "s1", "turn_id": "t1"}, map[string]any{
			"payload": map[string]any{
				"type": "tool.completed",
				"call": map[string]any{
					"call_id": "c1", "name": "write_file",
					"detail": map[string]any{
						"kind":   "other",
						"output": map[string]any{"path": "hello.txt", "written": true},
					},
				},
			},
		}),
		makeAudit("harness.tool.completed", 1010, map[string]any{"session_id": "s1", "turn_id": "t1"}, map[string]any{
			"payload": map[string]any{
				"type": "tool.completed",
				"call": map[string]any{
					"call_id": "c2", "name": "run_command",
					"detail": map[string]any{
						"kind":    "command",
						"command": "echo hi",
						"output":  "hi\n",
					},
				},
			},
		}),
	}
	if err := verifyAuditInvariants(okEvents, profile); err != nil {
		t.Fatalf("expected structured other detail to pass, got %v", err)
	}

	badCommand := []bcnacceptance.AuditEvent{
		makeAudit("harness.tool.completed", 1020, map[string]any{"session_id": "s1", "turn_id": "t1"}, map[string]any{
			"payload": map[string]any{
				"type": "tool.completed",
				"call": map[string]any{
					"call_id": "c3", "name": "run_command",
					"detail": map[string]any{
						"kind":    "command",
						"command": "echo hi",
						"output":  map[string]any{"raw": "hi"},
					},
				},
			},
		}),
	}
	if err := verifyAuditInvariants(badCommand, profile); err == nil || !strings.Contains(err.Error(), "command detail") {
		t.Fatalf("expected non-string command output to fail, got %v", err)
	}
}

func TestOpenSessionSourcesFiltersClosedAndOtherSessions(t *testing.T) {
	events := []bcnacceptance.AuditEvent{
		makeAudit("harness.source.sent", 1000, map[string]any{"session_id": "s1"}, map[string]any{
			"source_id": "src-old", "sequence": 1, "direction": "sent",
		}),
		makeAudit("harness.source.closed", 1005, map[string]any{"session_id": "s1"}, map[string]any{
			"source_id": "src-old", "sequence": 1, "returncode": 0,
		}),
		makeAudit("harness.source.sent", 1010, map[string]any{"session_id": "s2"}, map[string]any{
			"source_id": "src-other-session", "sequence": 1, "direction": "sent",
		}),
		makeAudit("harness.source.sent", 1015, map[string]any{"session_id": "s1"}, map[string]any{
			"source_id": "src-active", "sequence": 1, "direction": "sent",
		}),
		makeAudit("harness.source.received", 1020, map[string]any{"session_id": "s1"}, map[string]any{
			"source_id": "src-active", "sequence": 2, "direction": "received",
		}),
	}
	got, err := openSessionSources(events, "s1")
	if err != nil {
		t.Fatalf("openSessionSources: %v", err)
	}
	want := []string{"src-active"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("openSessionSources = %v, want %v", got, want)
	}
}

func TestWaitForSourcesClosedCorrelatesTargetAndEnforcesTimeout(t *testing.T) {
	log := []bcnacceptance.AuditEvent{
		makeAudit("harness.source.closed", 1000, map[string]any{"session_id": "s1"}, map[string]any{
			"source_id": "src-old", "sequence": 1, "returncode": 0,
		}),
	}
	beforeKill := len(log)

	// Unrelated/stale close events after beforeKill must not satisfy src-active.
	log = append(log,
		makeAudit("harness.source.closed", 1010, map[string]any{"session_id": "s1"}, map[string]any{
			"source_id": "src-old", "sequence": 1, "returncode": 0,
		}),
		makeAudit("harness.source.closed", 1011, map[string]any{"session_id": "s2"}, map[string]any{
			"source_id": "src-active", "sequence": 2, "returncode": 143,
		}),
		makeAudit("harness.source.closed", 1012, map[string]any{"session_id": "s1"}, map[string]any{
			"source_id": "src-unrelated", "sequence": 2, "returncode": 143,
		}),
	)
	eventsSince := func(idx int) []bcnacceptance.AuditEvent {
		if idx >= len(log) {
			return nil
		}
		return log[idx:]
	}
	notExited := func() (bool, error) { return false, nil }

	err := waitForSourcesClosedWith(eventsSince, notExited, beforeKill, "s1", []string{"src-active"}, 20*time.Millisecond, 5*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "timed out") || !strings.Contains(err.Error(), "src-active") {
		t.Fatalf("expected timeout naming src-active, got %v", err)
	}

	// Node exit must fail promptly instead of waiting for timeout.
	exited := func() (bool, error) { return true, errors.New("signal: killed") }
	err = waitForSourcesClosedWith(eventsSince, exited, beforeKill, "s1", []string{"src-active"}, time.Second, 5*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "bcn exited") || !strings.Contains(err.Error(), "src-active") {
		t.Fatalf("expected exit error naming src-active, got %v", err)
	}

	// Once the exact killed source closes on a subsequent poll, wait succeeds.
	polls := 0
	delayedSince := func(idx int) []bcnacceptance.AuditEvent {
		polls++
		if polls == 2 {
			log = append(log, makeAudit("harness.source.closed", 1020, map[string]any{"session_id": "s1"}, map[string]any{
				"source_id": "src-active", "sequence": 106, "returncode": 143,
			}))
		}
		if idx >= len(log) {
			return nil
		}
		return log[idx:]
	}
	if err := waitForSourcesClosedWith(delayedSince, notExited, beforeKill, "s1", []string{"src-active"}, time.Second, 5*time.Millisecond); err != nil {
		t.Fatalf("expected matching harness.source.closed to succeed, got %v", err)
	}
}
