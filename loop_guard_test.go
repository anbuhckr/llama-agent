package main

import (
	"fmt"
	"strings"
	"testing"
)

func TestDetectTailRepetition(t *testing.T) {
	loop := "some prefix " + strings.Repeat("', '-f", 60)
	if got := detectTailRepetition(loop); got != "', '-f" {
		t.Fatalf("expected \"', '-f\", got %q", got)
	}

	if got := detectTailRepetition(strings.Repeat("-", 300)); got != "" {
		t.Fatalf("expected empty for trivial dashes, got %q", got)
	}

	normal := strings.Repeat("function foo() { return 1 + 2; }\n", 3)
	if got := detectTailRepetition(normal); got != "" {
		t.Fatalf("expected empty for normal code, got %q", got)
	}
}

func TestSSELoopDetector(t *testing.T) {
	d := &sseLoopDetector{}
	// Feed non-looping prefix > loopMinChars
	for i := 0; i < 80; i++ {
		line := fmt.Sprintf("data: {\"choices\":[{\"delta\":{\"content\":\"step %d analyzing codebase carefully. \"}}]}\n\n", i)
		if got := d.feed([]byte(line)); got != "" {
			t.Fatalf("unexpected loop on normal content at %d: %q", i, got)
		}
	}
	// Feed repeating tool arguments
	var found string
	for i := 0; i < 80; i++ {
		line := "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"function\":{\"arguments\":\"', '-f\"}}]}}]}\n\n"
		if got := d.feed([]byte(line)); got != "" {
			found = got
			break
		}
	}
	if found == "" || !strings.Contains(found, "', '-f") {
		t.Fatalf("expected SSE detector to catch \"', '-f\" loop, got %q", found)
	}
}
