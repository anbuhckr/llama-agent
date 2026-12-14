package main

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
)

const (
	loopMinChars    = 3000
	loopWindowChars = 600
	loopRepeatSpan  = 240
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

type sseLoopDetector struct {
	lineBuf    string
	totalChars int
	tail       string
}

// feed scans newly read SSE bytes and returns the repeated unit if a loop is detected.
func (d *sseLoopDetector) feed(chunk []byte) string {
	d.lineBuf += string(chunk)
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
		delta := extractSSEDelta(payload)
		if delta == "" {
			continue
		}
		d.totalChars += len(delta)
		d.tail += delta
		if len(d.tail) > loopWindowChars {
			d.tail = d.tail[len(d.tail)-loopWindowChars:]
		}
		if d.totalChars >= loopMinChars {
			if unit := detectTailRepetition(d.tail); unit != "" {
				return unit
			}
		}
	}
	return ""
}

func extractSSEDelta(payload string) string {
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
		return ""
	}
	delta := parsed.Choices[0].Delta
	var out strings.Builder
	out.WriteString(delta.ReasoningContent)
	out.WriteString(delta.Content)
	for _, tc := range delta.ToolCalls {
		out.WriteString(tc.Function.Arguments)
	}
	return out.String()
}

// streamWithLoopGuard forwards an SSE response while aborting runaway repetition loops.
func streamWithLoopGuard(w http.ResponseWriter, flusher http.Flusher, body io.ReadCloser) {
	detector := &sseLoopDetector{}
	buf := make([]byte, 4096)
	for {
		n, err := body.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			if unit := detector.feed(chunk); unit != "" {
				log.Printf("[llama-server] >>> Repetition loop detected (unit=%q after %d chars); aborting stream\n", unit, detector.totalChars)
				notice := fmt.Sprintf("\n\n[Loop detected (%q) — aborted repeated generation. Stop repeating and take a different concrete step.]", unit)
				noticeJSON, _ := json.Marshal(map[string]any{
					"choices": []map[string]any{
						{
							"index": 0,
							"delta": map[string]any{"content": notice},
						},
					},
				})
				stopJSON := `{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`
				fmt.Fprintf(w, "data: %s\n\ndata: %s\n\ndata: [DONE]\n\n", noticeJSON, stopJSON)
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
