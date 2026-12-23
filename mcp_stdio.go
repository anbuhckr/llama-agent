package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/gorilla/websocket"
)

type stdioMCPConfig struct {
	Command string            `json:"command"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
	Cwd     string            `json:"cwd,omitempty"`
}

var mcpWSUpgrader = websocket.Upgrader{
	Subprotocols: []string{"mcp"},
	CheckOrigin: func(r *http.Request) bool {
		return isAllowedLocalOrigin(r.Header.Get("Origin"))
	},
}

func decodeStdioMCPConfig(raw string) (*stdioMCPConfig, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, fmt.Errorf("missing cfg parameter")
	}
	decoded, err := base64.RawURLEncoding.DecodeString(trimmed)
	if err != nil {
		decoded, err = base64.URLEncoding.DecodeString(trimmed)
		if err != nil {
			return nil, fmt.Errorf("invalid base64 cfg: %w", err)
		}
	}
	var cfg stdioMCPConfig
	if err := json.Unmarshal(decoded, &cfg); err != nil {
		return nil, fmt.Errorf("invalid JSON cfg: %w", err)
	}
	cfg.Command = strings.TrimSpace(cfg.Command)
	if cfg.Command == "" {
		return nil, fmt.Errorf("command is required")
	}
	return &cfg, nil
}

type tailBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	max int
}

func (tb *tailBuffer) Write(p []byte) (int, error) {
	tb.mu.Lock()
	defer tb.mu.Unlock()
	tb.buf.Write(p)
	if tb.buf.Len() > tb.max {
		excess := tb.buf.Len() - tb.max
		tb.buf.Next(excess)
	}
	return len(p), nil
}

func (tb *tailBuffer) String() string {
	tb.mu.Lock()
	defer tb.mu.Unlock()
	return strings.TrimSpace(tb.buf.String())
}

// handleMCPStdio bridges a WebSocket connection (MCP subprotocol) to a local
// stdio MCP server process spawned from the base64url-encoded JSON `cfg` query param.
func handleMCPStdio(w http.ResponseWriter, r *http.Request) {
	cfg, err := decodeStdioMCPConfig(r.URL.Query().Get("cfg"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	conn, err := mcpWSUpgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("[MCP stdio] WebSocket upgrade failed for %q: %v", cfg.Command, err)
		return
	}
	defer conn.Close()

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	cmd := exec.CommandContext(ctx, cfg.Command, cfg.Args...)
	hideConsoleWindow(cmd)

	if cfg.Cwd != "" {
		if fi, statErr := os.Stat(cfg.Cwd); statErr == nil && fi.IsDir() {
			cmd.Dir = cfg.Cwd
		}
	}

	if len(cfg.Env) > 0 {
		env := os.Environ()
		for k, v := range cfg.Env {
			k = strings.TrimSpace(k)
			if k != "" {
				env = append(env, k+"="+v)
			}
		}
		cmd.Env = env
	}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		_ = conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseInternalServerErr, "stdin pipe error: "+err.Error()))
		return
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseInternalServerErr, "stdout pipe error: "+err.Error()))
		return
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		_ = conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseInternalServerErr, "stderr pipe error: "+err.Error()))
		return
	}

	if err := cmd.Start(); err != nil {
		msg := fmt.Sprintf("failed to start %q: %v", cfg.Command, err)
		log.Printf("[MCP stdio] %s", msg)
		if len(msg) > 120 {
			end := 120
			for end > 0 && !utf8.RuneStart(msg[end]) {
				end--
			}
			msg = msg[:end]
		}
		_ = conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseInternalServerErr, msg))
		return
	}

	stderrTail := &tailBuffer{max: 4096}
	stderrDone := make(chan struct{})
	go func() {
		defer close(stderrDone)
		_, _ = io.Copy(stderrTail, stderrPipe)
	}()

	var wsWriteMu sync.Mutex
	writeWS := func(msgType int, data []byte) error {
		wsWriteMu.Lock()
		defer wsWriteMu.Unlock()
		return conn.WriteMessage(msgType, data)
	}

	done := make(chan struct{})

	// stdout -> WebSocket
	go func() {
		defer close(done)
		scanner := bufio.NewScanner(stdout)
		// Allow up to 16 MB per JSON-RPC message (e.g. large tool outputs or base64 images)
		scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
		for scanner.Scan() {
			line := bytes.TrimSpace(scanner.Bytes())
			if len(line) == 0 {
				continue
			}
			// Skip non-JSON diagnostic lines some stdio servers accidentally print to stdout
			if line[0] != '{' && line[0] != '[' {
				continue
			}
			if err := writeWS(websocket.TextMessage, line); err != nil {
				cancel()
				return
			}
		}
		if scanErr := scanner.Err(); scanErr != nil && ctx.Err() == nil {
			log.Printf("[MCP stdio] stdout scan error for %q: %v", cfg.Command, scanErr)
		}
		select {
		case <-stderrDone:
		case <-time.After(500 * time.Millisecond):
		}
		waitErr := cmd.Wait()
		if ctx.Err() == nil {
			reason := "MCP process exited"
			if waitErr != nil {
				reason = waitErr.Error()
			}
			if errOut := stderrTail.String(); errOut != "" {
				log.Printf("[MCP stdio] %q exited (%v): %s", cfg.Command, waitErr, errOut)
				reason = errOut
			}
			if len(reason) > 120 {
				end := 120
				for end > 0 && !utf8.RuneStart(reason[end]) {
					end--
				}
				reason = reason[:end]
			}
			_ = writeWS(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseInternalServerErr, reason))
		}
	}()

	// WebSocket -> stdin
	go func() {
		defer func() {
			_ = stdin.Close()
			cancel()
		}()
		for {
			msgType, payload, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if msgType != websocket.TextMessage && msgType != websocket.BinaryMessage {
				continue
			}
			// Strip embedded newlines to preserve JSON-RPC stdio line framing
			cleaned := bytes.ReplaceAll(bytes.TrimSpace(payload), []byte{'\r'}, nil)
			cleaned = bytes.ReplaceAll(cleaned, []byte{'\n'}, []byte{' '})
			if len(cleaned) == 0 {
				continue
			}
			cleaned = append(cleaned, '\n')
			if _, err := stdin.Write(cleaned); err != nil {
				return
			}
		}
	}()

	<-done
	cancel()
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}
