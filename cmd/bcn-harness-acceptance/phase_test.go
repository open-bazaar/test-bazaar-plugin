package main

import (
	"testing"

	"github.com/open-bazaar/test-bazaar-plugin/pkg/bcnacceptance"
)

func TestRefreshFinishOptions(t *testing.T) {
	single := refreshFinishOptions(0, 1, "msg-1")
	if single.inputMessageID != "msg-1" || !single.stopAtStarted {
		t.Fatalf("single-file refresh options = %+v, want inputMessageID=msg-1 stopAtStarted=true", single)
	}

	first := refreshFinishOptions(0, 2, "msg-1")
	if first.inputMessageID != "msg-1" || first.stopAtStarted {
		t.Fatalf("intermediate refresh options = %+v, want inputMessageID=msg-1 stopAtStarted=false", first)
	}

	last := refreshFinishOptions(1, 2, "msg-2")
	if last.inputMessageID != "msg-2" || !last.stopAtStarted {
		t.Fatalf("final refresh options = %+v, want inputMessageID=msg-2 stopAtStarted=true", last)
	}
}

func TestTurnTrackerIsolatesPreviousTurnAndMatchesEarlyStart(t *testing.T) {
	tr := newTurnTracker("f32670d6-c09c-46e0-832a-afa88e7de7fa")
	if tr.matchesTurn("turn-3f932ccd-29b8-4040-bcd4-b34d1efcb7c5") {
		t.Fatal("previous turn should not match before input enters a turn")
	}
	// Turn started event arrives before harness.turn.requested is read from stdout.
	if !tr.matchesTurn("turn-f32670d6-c09c-46e0-832a-afa88e7de7fa") {
		t.Fatal("exact turn-<inputMessageID> should match immediately")
	}
	if !tr.entered {
		t.Fatal("tracker should mark input as entered")
	}
	if tr.matchesTurn("turn-3f932ccd-29b8-4040-bcd4-b34d1efcb7c5") {
		t.Fatal("late event from previous turn must not match bound turn")
	}
}

func TestTurnTrackerMatchesBatchedAndSteeredTurns(t *testing.T) {
	batched := newTurnTracker("abcd1234-0000-4000-8000-000000000000")
	batched.observeAudit(bcnacceptance.AuditEvent{
		Name: "harness.turn.requested",
		Payload: map[string]any{
			"id":         "turn-combined",
			"input_text": "pending msg=abcd1234",
		},
	})
	if batched.matchesTurn("turn-other") {
		t.Fatal("unrelated turn must not match batched turn")
	}
	if !batched.matchesTurn("turn-combined") {
		t.Fatal("batched turn id should match")
	}

	steered := newTurnTracker("msg-steer-1234")
	steered.observeAudit(bcnacceptance.AuditEvent{
		Name:    "channel.received",
		Payload: map[string]any{"provider_message_id": "msg-steer-1234"},
	})
	if !steered.observeAudit(bcnacceptance.AuditEvent{Name: "harness.turn.steer.accepted"}) {
		t.Fatal("expected steered=true for harness.turn.steer.accepted")
	}
	if !steered.matchesTurn("turn-active") {
		t.Fatal("steered input should match the active turn")
	}
}
