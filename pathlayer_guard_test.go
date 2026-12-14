package main

import (
	"testing"
)

func TestPathlayerCanonicalizeMasksVolatile(t *testing.T) {
	a := canonicalizeToolCall("read_file", map[string]any{
		"path":       "main.go",
		"request_id": "550e8400-e29b-41d4-a716-446655440000",
		"timestamp":  "2026-11-30T00:00:00Z",
	})
	b := canonicalizeToolCall("read_file", map[string]any{
		"path":       "main.go",
		"request_id": "11111111-2222-3333-4444-555555555555",
		"timestamp":  "2026-11-30T01:02:03Z",
	})
	if a != b {
		t.Fatalf("expected volatile fields to canonicalize identically:\n  a=%s\n  b=%s", a, b)
	}

	c := canonicalizeToolCall("read_file", map[string]any{"path": "tools.go"})
	if a == c {
		t.Fatalf("expected distinct paths to produce distinct canonical tokens")
	}
}

func TestPathlayerLoopDetectorExactAndNgram(t *testing.T) {
	ld := NewDefaultLoopDetector()
	tokA := canonicalizeToolCall("read_file", map[string]any{"path": "a.go"})
	tokB := canonicalizeToolCall("grep_search", map[string]any{"pattern": "foo"})
	tokProbe := canonicalizeToolCall("get_info", nil)

	// Exact 2x repeat of [A, B]
	hist := []GuardToolEvent{
		{Tool: "read_file", Token: tokA},
		{Tool: "grep_search", Token: tokB},
		{Tool: "read_file", Token: tokA},
		{Tool: "grep_search", Token: tokB},
	}
	sig := ld.Evaluate(hist)
	if sig.Confidence < 0.5 {
		t.Fatalf("expected LOOP-1 confidence >= 0.5 for 2x repeat, got %.2f", sig.Confidence)
	}

	// Interrupted cycle (LOOP-2): A, B, probe, A, B, probe2, A, B
	histNgram := []GuardToolEvent{
		{Tool: "read_file", Token: tokA},
		{Tool: "grep_search", Token: tokB},
		{Tool: "get_info", Token: tokProbe},
		{Tool: "read_file", Token: tokA},
		{Tool: "grep_search", Token: tokB},
		{Tool: "get_info", Token: "get_info:2"},
		{Tool: "read_file", Token: tokA},
		{Tool: "grep_search", Token: tokB},
	}
	sig2 := ld.Evaluate(histNgram)
	if sig2.Confidence <= 0.0 || sig2.Confidence > 0.85 {
		t.Fatalf("expected LOOP-2/3 confidence in (0, 0.85], got %.2f (%s)", sig2.Confidence, sig2.Reason)
	}
}

func TestPathlayerRetryDetectorAndAllSuccessSilence(t *testing.T) {
	rd := NewDefaultRetryDetector()
	tok := canonicalizeToolCall("exec_shell_command", map[string]any{"command": "go test ./..."})

	// 5 successful calls of same tool -> must stay silent
	okHist := make([]GuardToolEvent, 6)
	for i := range okHist {
		okHist[i] = GuardToolEvent{Tool: "read_file", Token: canonicalizeToolCall("read_file", map[string]any{"path": string(rune('a' + i))})}
	}
	if sig := rd.Evaluate(okHist); sig.Confidence != 0 {
		t.Fatalf("expected 0 confidence on all-success burst, got %.2f", sig.Confidence)
	}

	// 3 identical failures -> confidence 1.0
	failHist := []GuardToolEvent{
		{Tool: "exec_shell_command", Token: tok, ErrorText: "FAIL: exit code 1"},
		{Tool: "exec_shell_command", Token: tok, ErrorText: "FAIL: exit code 1"},
		{Tool: "exec_shell_command", Token: tok, ErrorText: "FAIL: exit code 1"},
	}
	sig := rd.Evaluate(failHist)
	if sig.Confidence != 1.0 {
		t.Fatalf("expected RET-1 confidence 1.0 on 3 identical failures, got %.2f", sig.Confidence)
	}
}

func TestPathlayerGradedEscalationAndShortCircuit(t *testing.T) {
	mgr := NewPathlayerGuardManager()
	session := "test-ws"
	params := map[string]any{"command": "go test ./..."}

	d1 := mgr.ObserveAndDecide(session, "exec_shell_command", params, "FAIL: TestFoo", "")
	if d1.Action != ActionNone {
		t.Fatalf("1st failure should be NONE, got %s", d1.Action)
	}

	d2 := mgr.ObserveAndDecide(session, "exec_shell_command", params, "FAIL: TestFoo", "")
	if d2.Action < ActionWarn {
		t.Fatalf("2nd identical failure should escalate to at least WARN, got %s (score=%.2f)", d2.Action, d2.FusedScore)
	}

	d3 := mgr.ObserveAndDecide(session, "exec_shell_command", params, "FAIL: TestFoo", "")
	if d3.Action != ActionStop {
		t.Fatalf("3rd identical failure should reach STOP, got %s (score=%.2f)", d3.Action, d3.FusedScore)
	}

	if _, action, blocked := mgr.CheckShortCircuit(session, "exec_shell_command", params); !blocked || action == ActionNone {
		t.Fatalf("expected short-circuit after STOP/FALLBACK, got blocked=%v action=%s", blocked, action)
	}

	mgr.ResetSession(session)
	if _, _, blocked := mgr.CheckShortCircuit(session, "exec_shell_command", params); blocked {
		t.Fatalf("expected ResetSession to clear short-circuit state")
	}
}
