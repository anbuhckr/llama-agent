package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
)

// sseGuardWriter forwards SSE chunks live while buffering terminal {"done":true}
// events so Pathlayer can observe the full streamed output and append a guard
// chunk before closing the stream.
type sseGuardWriter struct {
	w          http.ResponseWriter
	flusher    http.Flusher
	lineBuf    string
	outputText strings.Builder
	doneEvents [][]byte
}

func newSSEGuardWriter(w http.ResponseWriter) *sseGuardWriter {
	f, _ := w.(http.Flusher)
	return &sseGuardWriter{w: w, flusher: f}
}

func (s *sseGuardWriter) Header() http.Header {
	return s.w.Header()
}

func (s *sseGuardWriter) WriteHeader(statusCode int) {
	s.w.WriteHeader(statusCode)
}

func (s *sseGuardWriter) Flush() {
	if s.flusher != nil {
		s.flusher.Flush()
	}
}

func (s *sseGuardWriter) Write(b []byte) (int, error) {
	s.lineBuf += string(b)
	for {
		idx := strings.IndexByte(s.lineBuf, '\n')
		if idx < 0 {
			break
		}
		line := s.lineBuf[:idx+1]
		s.lineBuf = s.lineBuf[idx+1:]
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "data:") {
			payload := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
			var ev struct {
				Chunk *string `json:"chunk"`
				Done  bool    `json:"done"`
			}
			if json.Unmarshal([]byte(payload), &ev) == nil {
				if ev.Chunk != nil {
					s.outputText.WriteString(*ev.Chunk)
				}
				if ev.Done {
					s.doneEvents = append(s.doneEvents, []byte(line))
					continue
				}
			}
		}
		if _, err := s.w.Write([]byte(line)); err != nil {
			return len(b), err
		}
	}
	return len(b), nil
}

func (s *sseGuardWriter) Finalize(directive string) {
	if s.lineBuf != "" {
		_, _ = s.w.Write([]byte(s.lineBuf))
		s.lineBuf = ""
	}
	if directive != "" {
		sendSSEEvent(s.w, s.flusher, map[string]interface{}{"chunk": directive})
	}
	if len(s.doneEvents) > 0 {
		for _, ev := range s.doneEvents {
			_, _ = s.w.Write(ev)
		}
		_, _ = s.w.Write([]byte("\n"))
		s.Flush()
	} else {
		sendSSEEvent(s.w, s.flusher, map[string]interface{}{"done": true})
	}
}

type guardResponseCapture struct {
	header     http.Header
	body       bytes.Buffer
	statusCode int
}

func (g *guardResponseCapture) Header() http.Header {
	return g.header
}

func (g *guardResponseCapture) Write(b []byte) (int, error) {
	return g.body.Write(b)
}

func (g *guardResponseCapture) WriteHeader(statusCode int) {
	g.statusCode = statusCode
}

func extractGuardText(respBody []byte) string {
	var parsed map[string]any
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return string(respBody)
	}
	if pt, ok := parsed["plain_text"].(string); ok {
		return pt
	}
	if errVal, ok := parsed["error"].(string); ok {
		return errVal
	}
	return string(respBody)
}

func injectGuardDirectiveIntoJSON(respBody []byte, directive string) []byte {
	if directive == "" {
		return respBody
	}
	var parsed map[string]any
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return append(respBody, []byte(directive)...)
	}
	if pt, ok := parsed["plain_text"].(string); ok {
		parsed["plain_text"] = pt + directive
	} else if errVal, ok := parsed["error"].(string); ok {
		parsed["error"] = errVal + directive
	} else {
		parsed["pathlayer_guard"] = directive
	}
	out, err := json.Marshal(parsed)
	if err != nil {
		return respBody
	}
	return out
}
