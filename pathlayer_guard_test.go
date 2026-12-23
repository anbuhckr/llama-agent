package main

import (
	"testing"
	"time"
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

func TestPathlayerBlocklistTTLLimitsBlacklistLifetime(t *testing.T) {
	mgr := NewPathlayerGuardManager()
	session := "ttl-ws"
	params := map[string]any{"command": "npm test"}

	// Drive to STOP so the token is blacklisted with a fresh timestamp.
	for i := 0; i < 3; i++ {
		mgr.ObserveAndDecide(session, "exec_shell_command", params, "FAIL: exit 1", "")
	}
	if _, _, blocked := mgr.CheckShortCircuit(session, "exec_shell_command", params); !blocked {
		t.Fatalf("expected fresh blacklist entry to short-circuit")
	}

	// Backdate the blacklist beyond the TTL; the call must now be allowed to re-run.
	mgr.mu.Lock()
	sess := mgr.sessions[session]
	tok := canonicalizeToolCall("exec_shell_command", params)
	sess.blockedAt[tok] = time.Now().Add(-guardBlocklistTTL - time.Minute).Unix()
	mgr.mu.Unlock()

	if _, _, blocked := mgr.CheckShortCircuit(session, "exec_shell_command", params); blocked {
		t.Fatalf("expected expired blacklist entry to allow re-execution")
	}
	// A subsequent failure re-blocks with a fresh timestamp.
	mgr.ObserveAndDecide(session, "exec_shell_command", params, "FAIL: exit 1", "")
	if _, _, blocked := mgr.CheckShortCircuit(session, "exec_shell_command", params); !blocked {
		t.Fatalf("expected re-failure to re-block the call")
	}
}

func TestPathlayerResetAllSessionsClearsEverySession(t *testing.T) {
	mgr := NewPathlayerGuardManager()
	params := map[string]any{"command": "go test ./..."}

	// Build state in two distinct cwd-keyed sessions plus "default".
	for _, ws := range []string{"C:\\work\\alpha", "C:\\work\\beta", "default"} {
		for i := 0; i < 3; i++ {
			mgr.ObserveAndDecide(ws, "exec_shell_command", params, "FAIL: exit 1", "")
		}
		if _, _, blocked := mgr.CheckShortCircuit(ws, "exec_shell_command", params); !blocked {
			t.Fatalf("expected %q to be blacklisted before reset", ws)
		}
	}

	mgr.ResetAllSessions()
	if len(mgr.sessions) != 0 {
		t.Fatalf("expected all sessions cleared, got %d", len(mgr.sessions))
	}

	for _, ws := range []string{"C:\\work\\alpha", "C:\\work\\beta", "default"} {
		if _, _, blocked := mgr.CheckShortCircuit(ws, "exec_shell_command", params); blocked {
			t.Fatalf("expected ResetAllSessions to clear short-circuit state for %q", ws)
		}
	}
}

func TestPathlayerInjectsIntoPlainTextResponse(t *testing.T) {
	raw := []byte(`{"plain_text_response":"10: package main"}`)
	if got := extractGuardText(raw); got != "10: package main" {
		t.Fatalf("expected extractGuardText to return plain_text_response, got %q", got)
	}
	directive := "\n\n[Pathlayer Guard: WARN | score=0.50] 2x repeat"
	updated := injectGuardDirectiveIntoJSON(raw, directive)
	got := extractGuardText(updated)
	if got != "10: package main"+directive {
		t.Fatalf("expected directive appended to plain_text_response, got %q", got)
	}
}

func TestPathlayerRepeatedSuccessfulReadsDetectedAndBlocked(t *testing.T) {
	mgr := NewPathlayerGuardManager()
	session := "read-loop-ws"
	params := map[string]any{"path": "main.go", "start_line": 10, "end_line": 100}

	d1 := mgr.ObserveAndDecide(session, "read_file", params, "", "file content")
	if d1.Action != ActionNone {
		t.Fatalf("1st read should be NONE, got %s", d1.Action)
	}
	d2 := mgr.ObserveAndDecide(session, "read_file", params, "", "file content")
	if d2.Action != ActionWarn {
		t.Fatalf("2nd identical read should be WARN, got %s (score=%.2f)", d2.Action, d2.FusedScore)
	}
	d3 := mgr.ObserveAndDecide(session, "read_file", params, "", "file content")
	if d3.Action != ActionSummarize {
		t.Fatalf("3rd identical read should be SUMMARIZE, got %s (score=%.2f)", d3.Action, d3.FusedScore)
	}
	d4 := mgr.ObserveAndDecide(session, "read_file", params, "", "file content")
	if d4.Action != ActionFallback {
		t.Fatalf("4th identical read should be FALLBACK, got %s (score=%.2f)", d4.Action, d4.FusedScore)
	}

	// 5th call is short-circuited at FALLBACK, 6th escalates to STOP.
	if _, action, blocked := mgr.CheckShortCircuit(session, "read_file", params); !blocked || action != ActionFallback {
		t.Fatalf("5th identical read should short-circuit at FALLBACK, got blocked=%v action=%s", blocked, action)
	}
	if _, action, blocked := mgr.CheckShortCircuit(session, "read_file", params); !blocked || action != ActionStop {
		t.Fatalf("6th identical read should short-circuit at STOP, got blocked=%v action=%s", blocked, action)
	}

	// Progress (editing a file) clears loop blocks so a legitimate re-read works.
	mgr.ObserveAndDecide(session, "edit_file", map[string]any{"path": "main.go"}, "", "ok")
	if _, _, blocked := mgr.CheckShortCircuit(session, "read_file", params); blocked {
		t.Fatalf("expected edit_file progress to clear loop block for read_file")
	}
}

func TestSSEGuardWriterCapturesExitCodeAndError(t *testing.T) {
	rec := &guardResponseCapture{header: make(map[string][]string)}
	w := newSSEGuardWriter(rec)
	_, _ = w.Write([]byte("data: {\"chunk\":\"PASS foo\\n\"}\n\n"))
	_, _ = w.Write([]byte("data: {\"done\":true,\"exit_code\":1}\n\n"))
	if got := w.ErrorText(); got != "[exit code: 1]" {
		t.Fatalf("expected exit_code error text, got %q", got)
	}

	rec2 := &guardResponseCapture{header: make(map[string][]string)}
	w2 := newSSEGuardWriter(rec2)
	_, _ = w2.Write([]byte("data: {\"done\":true,\"error\":\"permission denied\"}\n\n"))
	if got := w2.ErrorText(); got != "permission denied" {
		t.Fatalf("expected error text, got %q", got)
	}
}

func TestSanitizeConversationIDRejectsTraversal(t *testing.T) {
	for _, bad := range []string{"", ".", "..", "../../settings", `a\b`, "a/b", "id with spaces"} {
		if _, err := sanitizeConversationID(bad); err == nil {
			t.Fatalf("expected sanitizeConversationID(%q) to fail", bad)
		}
	}
	if got, err := sanitizeConversationID("abc-123_XYZ.json"); err != nil || got != "abc-123_XYZ.json" {
		t.Fatalf("expected valid id to pass, got %q, %v", got, err)
	}
}

func TestExtractToolErrorFromResponseAvoidsFalsePositives(t *testing.T) {
	// Real JSON error must be extracted cleanly.
	errJSON := []byte(`{"error":"file does not exist"}`)
	if got := extractToolErrorFromResponse("read_file", errJSON, "file does not exist"); got != "file does not exist" {
		t.Fatalf("expected JSON error, got %q", got)
	}

	// read_file containing "[exit code: 1]" text must NOT be treated as a failure.
	readJSON := []byte(`{"plain_text_response":"if s == \"[exit code: 1]\" {}"}`)
	if got := extractToolErrorFromResponse("read_file", readJSON, `if s == "[exit code: 1]" {}`); got != "" {
		t.Fatalf("expected empty error for read_file content, got %q", got)
	}

	// Successful edit_file mentioning "not found" must NOT be treated as a failure.
	editJSON := []byte(`{"plain_text_response":"Successfully edited foo.go"}`)
	if got := extractToolErrorFromResponse("edit_file", editJSON, "Successfully edited foo.go (\"not found\")"); got != "" {
		t.Fatalf("expected empty error for successful edit_file, got %q", got)
	}

	// Non-zero exit code on exec_shell_command MUST be detected.
	shellJSON := []byte(`{"plain_text_response":"FAIL: TestBar\n[exit code: 1]"}`)
	if got := extractToolErrorFromResponse("exec_shell_command", shellJSON, "FAIL: TestBar\n[exit code: 1]"); got != "FAIL: TestBar" {
		t.Fatalf("expected FAIL line from shell error, got %q", got)
	}
}
