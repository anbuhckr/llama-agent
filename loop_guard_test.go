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

func feedReasoning(t *testing.T, d *sseLoopDetector, text string) *LoopHit {
	payload := fmt.Sprintf("data: {\"choices\":[{\"delta\":{\"reasoning_content\":%q}}]}\n\n", text)
	return d.feed([]byte(payload))
}

func feedAnswer(t *testing.T, d *sseLoopDetector, text string) *LoopHit {
	payload := fmt.Sprintf("data: {\"choices\":[{\"delta\":{\"content\":%q}}]}\n\n", text)
	return d.feed([]byte(payload))
}

func feedToolArgs(t *testing.T, d *sseLoopDetector, text string) *LoopHit {
	payload := fmt.Sprintf("data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"function\":{\"arguments\":%q}}]}}]}\n\n", text)
	return d.feed([]byte(payload))
}

func TestReasoningLoopDetected(t *testing.T) {
	d := newSSELoopDetector()
	for i := 0; i < 300; i++ {
		if hit := feedReasoning(t, d, "repeating thought block "); hit != nil {
			if hit.Stream != "reasoning" {
				t.Fatalf("expected stream=reasoning, got %q", hit.Stream)
			}
			if !strings.Contains(hit.Unit, "repeating thought") {
				t.Fatalf("expected reasoning unit, got %q", hit.Unit)
			}
			return
		}
	}
	t.Fatal("expected reasoning loop to be detected")
}

func TestAnswerLoopDetected(t *testing.T) {
	d := newSSELoopDetector()
	for i := 0; i < 300; i++ {
		if hit := feedAnswer(t, d, "the same sentence over and over "); hit != nil {
			if hit.Stream != "answer" {
				t.Fatalf("expected stream=answer, got %q", hit.Stream)
			}
			return
		}
	}
	t.Fatal("expected answer loop to be detected")
}

func TestToolLoopDetected(t *testing.T) {
	d := newSSELoopDetector()
	for i := 0; i < 700; i++ {
		if hit := feedToolArgs(t, d, "', '-f"); hit != nil {
			if hit.Stream != "tools" {
				t.Fatalf("expected stream=tools, got %q", hit.Stream)
			}
			if !strings.Contains(hit.Unit, "', '-f") {
				t.Fatalf("expected tool unit, got %q", hit.Unit)
			}
			return
		}
	}
	t.Fatal("expected tool-args loop to be detected")
}

func TestNoFalsePositiveAcrossStreams(t *testing.T) {
	d := newSSELoopDetector()
	for i := 0; i < 80; i++ {
		feedReasoning(t, d, fmt.Sprintf("thinking step %d analyzing codebase carefully. ", i))
		feedAnswer(t, d, fmt.Sprintf("answer line %d distinct content. ", i))
		feedToolArgs(t, d, fmt.Sprintf("{\"path\":\"file%d.txt\"}", i))
		if hit := d.feed([]byte(fmt.Sprintf("data: {\"choices\":[{\"delta\":{\"content\":\"unique %d\"}}]}\n\n", i))); hit != nil {
			t.Fatalf("unexpected loop hit: %+v", hit)
		}
	}
}

func TestDetectPhraseRepetition(t *testing.T) {
	text := strings.Repeat("I should check the configuration file again. ", 6)
	got := detectPhraseRepetition(text)
	if got == "" {
		t.Fatalf("expected phrase loop detection, got empty")
	}
	if !strings.Contains(strings.ToLower(got), "configuration") {
		t.Fatalf("expected phrase to mention configuration, got %q", got)
	}
}

func TestPhraseRepetitionNoFalsePositiveOnVariedSentences(t *testing.T) {
	text := "The model reads the source code carefully. " +
		"It identifies the root cause of the failure. " +
		"Then it proposes a minimal targeted fix. " +
		"Finally it verifies the change with a test run. " +
		"Each step is distinct and purposeful in the reasoning. "
	if got := detectPhraseRepetition(text); got != "" {
		t.Fatalf("expected no phrase loop on varied sentences, got %q", got)
	}
}

func TestPhraseLevelLoopDetectedInReasoning(t *testing.T) {
	d := newSSELoopDetector()
	var hit *LoopHit
	for i := 0; i < 200; i++ {
		hit = feedReasoning(t, d, "I need to verify the implementation is correct. ")
		if hit != nil {
			break
		}
	}
	if hit == nil {
		t.Fatal("expected semantic reasoning loop to be detected")
	}
	if hit.Stream != "reasoning" {
		t.Fatalf("expected stream=reasoning, got %q", hit.Stream)
	}
	if !strings.HasPrefix(hit.Unit, "phrase:") {
		t.Fatalf("expected phrase-prefixed unit, got %q", hit.Unit)
	}
}