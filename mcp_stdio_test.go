package main

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"

	"github.com/gorilla/websocket"
)

func TestMCPStdioBridgeEcho(t *testing.T) {
	var cfg stdioMCPConfig
	if runtime.GOOS == "windows" {
		cfg = stdioMCPConfig{
			Command: "powershell",
			Args:    []string{"-NoProfile", "-Command", `$line = [Console]::In.ReadLine(); [Console]::Out.WriteLine($line)`},
		}
	} else {
		cfg = stdioMCPConfig{
			Command: "sh",
			Args:    []string{"-c", `IFS= read -r line; printf '%s\n' "$line"`},
		}
	}

	rawCfg, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal cfg: %v", err)
	}
	encoded := base64.RawURLEncoding.EncodeToString(rawCfg)

	srv := httptest.NewServer(http.HandlerFunc(handleMCPStdio))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "?cfg=" + encoded
	dialer := websocket.Dialer{Subprotocols: []string{"mcp"}}
	conn, resp, err := dialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial ws: %v (resp=%v)", err, resp)
	}
	defer conn.Close()

	if got := conn.Subprotocol(); got != "mcp" {
		t.Fatalf("expected subprotocol 'mcp', got %q", got)
	}

	msg := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`
	if err := conn.WriteMessage(websocket.TextMessage, []byte(msg)); err != nil {
		t.Fatalf("write ws: %v", err)
	}

	_, gotBytes, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("read ws: %v", err)
	}
	if strings.TrimSpace(string(gotBytes)) != msg {
		t.Fatalf("expected %q, got %q", msg, string(gotBytes))
	}
}
