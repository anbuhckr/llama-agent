package main

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"unicode/utf8"
)

const (
	loopMinChars    = 3000
	loopWindowChars = 600
	loopRepeatSpan  = 240

	phraseMinLen       = 12
	phraseMaxLen       = 160
	phraseRepeatCount  = 4
	phraseWindowChars  = 4000
	phraseMinTotalChars = 1200
)

// detectTailRepetition returns the repeated unit if the tail of buf consists of
// at least loopRepeatSpan consecutive characters of a non-trivial period (3..80).
func detectTailRepetition(buf string) string {
	n := len(buf)
	if n < loopRepeatSpan {
		return ""
	}
	for p := 3; p <= 80; p++ {
		reps := loopRepeatSpan / p
		span := p * reps
		if span > n {
			continue
		}
		unit := buf[n-p:]
		if isTrivialLoopUnit(unit) {
			continue
		}
		matched := true
		for k := 2; k <= reps; k++ {
			if buf[n-k*p:n-(k-1)*p] != unit {
				matched = false
				break
			}
		}
		if matched {
			return unit
		}
	}
	return ""
}

func isTrivialLoopUnit(s string) bool {
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case ' ', '\t', '\r', '\n', '-', '=', '_', '*', '#', '`':
		default:
			return false
		}
	}
	return true
}

func normalizePhrase(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case r >= 0x4e00 && r <= 0x9fff:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func splitPhrases(text string) []string {
	var out []string
	var cur strings.Builder
	for _, r := range text {
		cur.WriteRune(r)
		switch r {
		case '.', '!', '?', '\n', ';', '。', '！', '？', '；':
			out = append(out, cur.String())
			cur.Reset()
		}
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

func detectPhraseRepetition(tail string) string {
	phrases := splitPhrases(tail)
	counts := make(map[string]int, len(phrases))
	var best string
	bestCount := 0
	for _, raw := range phrases {
		norm := normalizePhrase(raw)
		if len(norm) < phraseMinLen || len(norm) > phraseMaxLen {
			continue
		}
		counts[norm]++
		if counts[norm] >= phraseRepeatCount && counts[norm] > bestCount {
			best = strings.TrimSpace(raw)
			bestCount = counts[norm]
		}
	}
	return best
}

type streamLoopDetector struct {
	name      string
	totalChars int
	tail      string
	phraseBuf string
}

func trimTailUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

func (s *streamLoopDetector) feed(text string) string {
	if text == "" {
		return ""
	}
	s.totalChars += len(text)
	s.tail += text
	if len(s.tail) > loopWindowChars {
		s.tail = trimTailUTF8(s.tail, loopWindowChars)
	}
	s.phraseBuf += text
	if len(s.phraseBuf) > phraseWindowChars {
		s.phraseBuf = trimTailUTF8(s.phraseBuf, phraseWindowChars)
	}
	if s.totalChars >= loopMinChars {
		if unit := detectTailRepetition(s.tail); unit != "" {
			return unit
		}
	}
	if s.totalChars >= phraseMinTotalChars {
		if phrase := detectPhraseRepetition(s.phraseBuf); phrase != "" {
			return "phrase:" + phrase
		}
	}
	return ""
}

type sseLoopDetector struct {
	lineBuf  string
	reasoning *streamLoopDetector
	answer    *streamLoopDetector
	tools     *streamLoopDetector
}

func newSSELoopDetector() *sseLoopDetector {
	return &sseLoopDetector{
		reasoning: &streamLoopDetector{name: "reasoning"},
		answer:    &streamLoopDetector{name: "answer"},
		tools:     &streamLoopDetector{name: "tools"},
	}
}

type LoopHit struct {
	Stream string
	Unit   string
	Chars  int
}

func (d *sseLoopDetector) feed(chunk []byte) *LoopHit {
	d.lineBuf += string(chunk)
	if len(d.lineBuf) > 1024*1024 {
		d.lineBuf = trimTailUTF8(d.lineBuf, 256*1024)
	}
	for {
		idx := strings.IndexByte(d.lineBuf, '\n')
		if idx < 0 {
			break
		}
		line := strings.TrimRight(d.lineBuf[:idx], "\r")
		d.lineBuf = d.lineBuf[idx+1:]
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" || payload == "[DONE]" {
			continue
		}
		delta, err := extractSSEDeltas(payload)
		if err != nil {
			continue
		}
		if unit := d.reasoning.feed(delta.reasoning); unit != "" {
			return &LoopHit{Stream: d.reasoning.name, Unit: unit, Chars: d.reasoning.totalChars}
		}
		if unit := d.answer.feed(delta.content); unit != "" {
			return &LoopHit{Stream: d.answer.name, Unit: unit, Chars: d.answer.totalChars}
		}
		if unit := d.tools.feed(delta.toolArgs); unit != "" {
			return &LoopHit{Stream: d.tools.name, Unit: unit, Chars: d.tools.totalChars}
		}
	}
	return nil
}

type sseDeltas struct {
	reasoning string
	content   string
	toolArgs  string
}

func extractSSEDeltas(payload string) (sseDeltas, error) {
	var parsed struct {
		Choices []struct {
			Delta struct {
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
				ToolCalls        []struct {
					Function struct {
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"delta"`
		} `json:"choices"`
	}
	if err := json.Unmarshal([]byte(payload), &parsed); err != nil || len(parsed.Choices) == 0 {
		return sseDeltas{}, err
	}
	delta := parsed.Choices[0].Delta
	var args strings.Builder
	for _, tc := range delta.ToolCalls {
		args.WriteString(tc.Function.Arguments)
	}
	return sseDeltas{reasoning: delta.ReasoningContent, content: delta.Content, toolArgs: args.String()}, nil
}

func streamWithLoopGuard(w http.ResponseWriter, flusher http.Flusher, body io.ReadCloser) {
	detector := newSSELoopDetector()
	buf := make([]byte, 4096)
	for {
		n, err := body.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			if hit := detector.feed(chunk); hit != nil {
				log.Printf("[llama-server] >>> Repetition loop detected in %s (unit=%q after %d chars); aborting stream\n", hit.Stream, hit.Unit, hit.Chars)
				notice := fmt.Sprintf("\n\n[Loop detected in %s (%q) — aborted repeated generation. Stop repeating and take a different concrete step.]", hit.Stream, hit.Unit)
				noticeJSON, _ := json.Marshal(map[string]any{
					"choices": []map[string]any{
						{
							"index": 0,
							"delta": map[string]any{"content": notice},
						},
					},
				})
				stopJSON := `{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`
				prefix := ""
				if detector.lineBuf != "" {
					prefix = "\n\n"
				}
				fmt.Fprintf(w, "%sdata: %s\n\ndata: %s\n\ndata: [DONE]\n\n", prefix, noticeJSON, stopJSON)
				flusher.Flush()
				_ = body.Close()
				return
			}
			w.Write(chunk)
			flusher.Flush()
		}
		if err != nil {
			break
		}
	}
}
