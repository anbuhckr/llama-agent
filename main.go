package main

import (
	"bytes"
	"compress/gzip"
	"embed"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/wailsapp/wails/v2"
	"github.com/wailsapp/wails/v2/pkg/menu"
	"github.com/wailsapp/wails/v2/pkg/options"
	"github.com/wailsapp/wails/v2/pkg/options/assetserver"
	"github.com/wailsapp/wails/v2/pkg/options/mac"
	"github.com/wailsapp/wails/v2/pkg/options/windows"
)

//go:embed all:dist
var embeddedDist embed.FS

var (
	frozenHarnessMu     sync.Mutex
	frozenHarnessByConv map[string]string
)

func loadFrozenHarnessLocked(dataDir string) {
	if frozenHarnessByConv != nil {
		return
	}
	frozenHarnessByConv = make(map[string]string)
	data, err := os.ReadFile(filepath.Join(dataDir, "frozen_harness.json"))
	if err != nil {
		return
	}
	var parsed map[string]string
	if err := json.Unmarshal(data, &parsed); err == nil && parsed != nil {
		frozenHarnessByConv = parsed
	}
}

func saveFrozenHarnessLocked(dataDir string) {
	data, err := json.Marshal(frozenHarnessByConv)
	if err != nil {
		return
	}
	_ = writeFileAtomic(filepath.Join(dataDir, "frozen_harness.json"), data, 0644)
}

func isAllowedLocalOrigin(origin string) bool {
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	if scheme == "wails" && host == "wails.localhost" {
		return true
	}
	if scheme == "http" || scheme == "https" {
		if host == "127.0.0.1" || host == "localhost" || host == "::1" || host == "wails.localhost" {
			return true
		}
	}
	return false
}

func marshalJSString(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		return `""`
	}
	out := string(b)
	out = strings.ReplaceAll(out, "<", `\u003c`)
	out = strings.ReplaceAll(out, ">", `\u003e`)
	out = strings.ReplaceAll(out, "&", `\u0026`)
	return out
}

type ModelEventHub struct {
	mu      sync.Mutex
	clients map[chan []byte]bool
}

var modelHub = &ModelEventHub{
	clients: make(map[chan []byte]bool),
}

func (h *ModelEventHub) broadcast(data []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.clients {
		select {
		case ch <- data:
		default:
		}
	}
}

func decompressGzipIfNeeded(data []byte) ([]byte, error) {
	if len(data) >= 2 && data[0] == 0x1f && data[1] == 0x8b {
		gz, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return data, err
		}
		defer gz.Close()
		return io.ReadAll(gz)
	}
	return data, nil
}

func isNativeLlamaTargetURL(u *url.URL) bool {
	if u == nil {
		return false
	}
	hostName := strings.ToLower(strings.Trim(u.Hostname(), "[]"))
	if hostName == "localhost" {
		return true
	}
	if ip := net.ParseIP(hostName); ip != nil {
		return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast()
	}
	return false
}

func getAllKnownConversationModels(dataDir string) []string {
	var models []string
	seen := make(map[string]bool)
	wsRoot := filepath.Join(dataDir, "workspaces")
	_ = filepath.Walk(wsRoot, func(p string, info os.FileInfo, err error) error {
		if err != nil || info == nil || info.IsDir() || !strings.HasSuffix(info.Name(), ".json") {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return nil
		}
		var conv struct {
			Messages []struct {
				Model string `json:"model"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(b, &conv); err == nil {
			for _, m := range conv.Messages {
				if m.Model != "" && !seen[m.Model] {
					seen[m.Model] = true
					models = append(models, m.Model)
				}
			}
		}
		return nil
	})
	return models
}

func getLocalIPs() []string {
	var ips []string
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return ips
	}
	for _, addr := range addrs {
		if ipnet, ok := addr.(*net.IPNet); ok && !ipnet.IP.IsLoopback() {
			if ipnet.IP.To4() != nil {
				ips = append(ips, ipnet.IP.String())
			}
		}
	}
	return ips
}

func fetchServerContextLimit(targetURL string) int {
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get(targetURL + "/props")
	if err != nil {
		return 0
	}
	defer resp.Body.Close()
	var props struct {
		DefaultGenerationSettings struct {
			NCtx int `json:"n_ctx"`
		} `json:"default_generation_settings"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&props); err == nil {
		return props.DefaultGenerationSettings.NCtx
	}
	return 0
}

func main() {
	port := flag.Int("port", 8090, "Web server port for llama-ui (e.g. 8090)")
	llamaPort := flag.Int("llama-port", 8080, "llama-server backend port (default: 8080)")
	llamaURLStr := flag.String("llama", "", "llama-server base URL (e.g. http://127.0.0.1:8080 or https://api.openai.com/v1)")
	apiKeyFlag := flag.String("api-key", "", "API key for upstream cloud provider (e.g. OpenAI / OpenRouter / DeepSeek)")
	dataDir := flag.String("data", "data", "Directory to store synced database JSON")
	contextLimitFlag := flag.Int("context", 0, "Agentic context limit in tokens (0 = auto-detect from llama-server /props)")
	flag.Parse()

	// On macOS, launching a .app bundle from Finder/Applications sets CWD to "/",
	// which is read-only. Default relative "data" to ~/Library/Application Support/Llama Agent/data.
	if runtime.GOOS == "darwin" && *dataDir == "data" {
		cwd, _ := os.Getwd()
		exePath, _ := os.Executable()
		if cwd == "/" || strings.Contains(exePath, ".app/Contents/MacOS") {
			if cfgDir, err := os.UserConfigDir(); err == nil && cfgDir != "" {
				*dataDir = filepath.Join(cfgDir, "Llama Agent", "data")
			}
		}
	}

	normalizeTargetURL := func(raw string) string {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return fmt.Sprintf("http://127.0.0.1:%d", *llamaPort)
		}
		if !strings.HasPrefix(trimmed, "http://") && !strings.HasPrefix(trimmed, "https://") {
			var parsedPort int
			if _, err := fmt.Sscanf(trimmed, "%d", &parsedPort); err == nil {
				trimmed = fmt.Sprintf("http://127.0.0.1:%s", trimmed)
			} else {
				trimmed = "http://" + trimmed
			}
		}
		return strings.TrimRight(trimmed, "/")
	}

	cliTargetURL := normalizeTargetURL(*llamaURLStr)
	if _, err := url.Parse(cliTargetURL); err != nil {
		log.Fatalf("Invalid llama URL (%s): %v", cliTargetURL, err)
	}

	distSub, err := fs.Sub(embeddedDist, "dist")
	if err != nil {
		log.Fatalf("Failed to initialize embedded web filesystem: %v", err)
	}

	wsStorage := NewWorkspaceStorage(*dataDir)

	getEffectiveServerUrlRaw := func() string {
		if st, err := wsStorage.GetSettings(); err == nil {
			if stMap, ok := st.(map[string]any); ok {
				if cfg, ok := stMap["config"].(map[string]any); ok {
					if u, ok := cfg["serverUrl"].(string); ok && strings.TrimSpace(u) != "" {
						return strings.TrimSpace(u)
					}
				}
			}
		}
		if strings.TrimSpace(*llamaURLStr) != "" {
			return strings.TrimSpace(*llamaURLStr)
		}
		return ""
	}

	getEffectiveTargetURL := func() (string, *url.URL, bool) {
		raw := getEffectiveServerUrlRaw()
		resolved := cliTargetURL
		if raw != "" {
			resolved = normalizeTargetURL(raw)
		}
		u, err := url.Parse(resolved)
		if err != nil {
			u, _ = url.Parse(cliTargetURL)
			resolved = cliTargetURL
		}
		isCloud := u.Scheme == "https" ||
			strings.Contains(u.Host, "openai.com") ||
			strings.Contains(u.Host, "openrouter.ai") ||
			strings.Contains(u.Host, "deepseek.com") ||
			strings.Contains(u.Host, "groq.com") ||
			strings.Contains(u.Host, "anthropic.com") ||
			strings.Contains(u.Host, "z.ai") ||
			strings.Contains(u.Host, "bigmodel.cn")
		return resolved, u, isCloud
	}

	getEffectiveApiKey := func() string {
		if apiKeyFlag != nil && strings.TrimSpace(*apiKeyFlag) != "" {
			return strings.TrimSpace(*apiKeyFlag)
		}
		if st, err := wsStorage.GetSettings(); err == nil {
			if stMap, ok := st.(map[string]any); ok {
				if cfg, ok := stMap["config"].(map[string]any); ok {
					if k, ok := cfg["apiKey"].(string); ok && strings.TrimSpace(k) != "" {
						return strings.TrimSpace(k)
					}
				}
			}
		}
		return ""
	}

	// getContextLimitSetting reads the UI "Context limit" setting from workspace
	// storage (settings.json -> config.contextLimit). Returns 0 when unset, empty
	// or invalid, meaning "no explicit user choice" so resolution falls through to
	// auto-detect and the default. The UI syncs its whole settings config to
	// /api/storage/settings, so this value reflects the latest saved choice.
	getContextLimitSetting := func() int {
		st, err := wsStorage.GetSettings()
		if err != nil {
			return 0
		}
		stMap, ok := st.(map[string]any)
		if !ok {
			return 0
		}
		cfg, ok := stMap["config"].(map[string]any)
		if !ok {
			return 0
		}
		switch v := cfg["contextLimit"].(type) {
		case float64:
			if v > 0 {
				return int(v)
			}
		case string:
			var n int
			if _, err := fmt.Sscanf(strings.TrimSpace(v), "%d", &n); err == nil && n > 0 {
				return n
			}
		}
		return 0
	}

	loadPathlayerGuardConfig := func() {
		st, err := wsStorage.GetSettings()
		if err != nil {
			return
		}
		stMap, ok := st.(map[string]any)
		if !ok {
			return
		}
		cfg, ok := stMap["config"].(map[string]any)
		if !ok {
			return
		}

		var gc GuardConfig
		if raw, ok := cfg["pathlayerGuard"]; ok {
			data, mErr := json.Marshal(raw)
			if mErr == nil {
				_ = json.Unmarshal(data, &gc)
			}
		}

		boolFrom := func(key string) *bool {
			v, ok := cfg[key]
			if !ok {
				return nil
			}
			switch b := v.(type) {
			case bool:
				return &b
			case string:
				t := strings.TrimSpace(strings.ToLower(b))
				if t == "" {
					return nil
				}
				parsed := t == "true" || t == "1" || t == "on"
				return &parsed
			}
			return nil
		}
		floatFrom := func(key string) *float64 {
			v, ok := cfg[key]
			if !ok {
				return nil
			}
			switch f := v.(type) {
			case float64:
				return &f
			case string:
				var parsed float64
				if _, err := fmt.Sscanf(strings.TrimSpace(f), "%g", &parsed); err == nil {
					return &parsed
				}
			}
			return nil
		}
		intFrom := func(key string) *int {
			v, ok := cfg[key]
			if !ok {
				return nil
			}
			switch f := v.(type) {
			case float64:
				n := int(f)
				return &n
			case string:
				var n int
				if _, err := fmt.Sscanf(strings.TrimSpace(f), "%d", &n); err == nil {
					return &n
				}
			}
			return nil
		}

		if gc.Enabled == nil {
			gc.Enabled = boolFrom("guardEnabled")
		}
		if gc.StopThreshold == nil {
			gc.StopThreshold = floatFrom("guardStopThreshold")
		}
		if gc.WarnThreshold == nil {
			gc.WarnThreshold = floatFrom("guardWarnThreshold")
		}
		if gc.SummarizeThreshold == nil {
			gc.SummarizeThreshold = floatFrom("guardSummarizeThreshold")
		}
		if gc.FallbackThreshold == nil {
			gc.FallbackThreshold = floatFrom("guardFallbackThreshold")
		}
		if gc.LoopRepeatK == nil {
			gc.LoopRepeatK = intFrom("guardLoopRepeatK")
		}
		if gc.LoopWindow == nil {
			gc.LoopWindow = intFrom("guardLoopWindow")
		}
		if gc.LoopMinCoverage == nil {
			gc.LoopMinCoverage = floatFrom("guardLoopMinCoverage")
		}
		if gc.RetryThreshold == nil {
			gc.RetryThreshold = intFrom("guardRetryThreshold")
		}
		if gc.RetryWindow == nil {
			gc.RetryWindow = intFrom("guardRetryWindow")
		}
		if gc.NoProgressPatience == nil {
			gc.NoProgressPatience = intFrom("guardNoProgressPatience")
		}

		globalPathlayerGuard.ApplyConfig(gc)
	}
	loadPathlayerGuardConfig()

	proxy := &httputil.ReverseProxy{
		Director: func(req *http.Request) {
			_, curURL, _ := getEffectiveTargetURL()
			req.URL.Scheme = curURL.Scheme
			req.URL.Host = curURL.Host
			req.Host = curURL.Host

			// Normalize base paths for cloud providers (e.g. /api/coding/paas/v4 or /v1)
			basePath := strings.TrimRight(curURL.Path, "/")
			if basePath != "" {
				if strings.HasPrefix(req.URL.Path, basePath+"/v1/") {
					req.URL.Path = basePath + "/" + strings.TrimPrefix(req.URL.Path, basePath+"/v1/")
				} else if req.URL.Path == basePath+"/v1" {
					req.URL.Path = basePath
				} else if !strings.HasPrefix(req.URL.Path, basePath) {
					if strings.HasSuffix(basePath, "/v1") && strings.HasPrefix(req.URL.Path, "/v1/") {
						req.URL.Path = basePath + strings.TrimPrefix(req.URL.Path, "/v1")
					} else {
						req.URL.Path = basePath + req.URL.Path
					}
				}
			} else if strings.HasPrefix(req.URL.Path, "/v1/v1/") {
				req.URL.Path = strings.TrimPrefix(req.URL.Path, "/v1")
			}

			if _, ok := req.Header["User-Agent"]; !ok {
				req.Header.Set("User-Agent", "")
			}
			// Inject Authorization header if missing and apiKey is available
			if req.Header.Get("Authorization") == "" {
				if key := getEffectiveApiKey(); key != "" {
					req.Header.Set("Authorization", "Bearer "+key)
				}
			}
		},
		ModifyResponse: func(resp *http.Response) error {
			// Prevent duplicate Access-Control-Allow-Origin headers (e.g. "*, *") when
			// upstream llama-server also sets CORS headers alongside corsHandler.
			resp.Header.Del("Access-Control-Allow-Origin")
			resp.Header.Del("Access-Control-Allow-Methods")
			resp.Header.Del("Access-Control-Allow-Headers")
			resp.Header.Del("Access-Control-Allow-Credentials")
			return nil
		},
	}

	mux := http.NewServeMux()

	// Storage API: export & sync (Full compatibility)
	mux.HandleFunc("/api/storage/export", func(w http.ResponseWriter, r *http.Request) {
		data, err := wsStorage.ExportAll()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(data)
	})

	mux.HandleFunc("/api/storage/sync", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if err := wsStorage.SyncAll(r.Body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		loadPathlayerGuardConfig()
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"ok":true}`))
	})

	// Granular Storage API: per-conversation CRUD
	mux.HandleFunc("/api/storage/conversations/", func(w http.ResponseWriter, r *http.Request) {
		convID := strings.TrimPrefix(r.URL.Path, "/api/storage/conversations/")
		if convID == "" {
			http.Error(w, "Missing conversation ID", http.StatusBadRequest)
			return
		}

		switch r.Method {
		case http.MethodGet:
			cf, err := wsStorage.GetConversation(convID)
			if err != nil {
				http.Error(w, "Conversation not found", http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(cf)

		case http.MethodPost:
			var payload struct {
				Conversation map[string]any   `json:"conversation"`
				Messages     []map[string]any `json:"messages"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if payload.Conversation == nil {
				payload.Conversation = map[string]any{"id": convID}
			} else {
				payload.Conversation["id"] = convID
			}
			if err := wsStorage.SaveConversation(payload.Conversation, payload.Messages); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"ok":true}`))

		case http.MethodDelete:
			if err := wsStorage.DeleteConversation(convID); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"ok":true}`))

		default:
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		}
	})

	// Storage API: settings
	mux.HandleFunc("/api/storage/settings", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			st, err := wsStorage.GetSettings()
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(st)

		case http.MethodPost:
			var st any
			if err := json.NewDecoder(r.Body).Decode(&st); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if err := wsStorage.SaveSettings(st); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			loadPathlayerGuardConfig()
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"ok":true}`))

		default:
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		}
	})

	// Storage API: settings/apikey (dedicated endpoint to persist and sync API key from UI)
	mux.HandleFunc("/api/storage/settings/apikey", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{
				"apiKey": getEffectiveApiKey(),
			})

		case http.MethodPost:
			var payload struct {
				APIKey string `json:"apiKey"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if err := wsStorage.UpdateApiKey(payload.APIKey); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"ok":true}`))

		default:
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		}
	})

	// Storage API: settings/serverurl (dedicated endpoint to persist and sync upstream server URL from UI)
	mux.HandleFunc("/api/storage/settings/serverurl", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			curTarget, _, _ := getEffectiveTargetURL()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{
				"serverUrl": getEffectiveServerUrlRaw(),
				"resolved":  curTarget,
			})

		case http.MethodPost:
			var payload struct {
				ServerUrl string `json:"serverUrl"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if err := wsStorage.UpdateServerUrl(payload.ServerUrl); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"ok":true}`))

		default:
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		}
	})

	// Storage API: groups
	mux.HandleFunc("/api/storage/groups", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			gr, err := wsStorage.GetGroups()
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(gr)

		case http.MethodPost:
			var gr []any
			if err := json.NewDecoder(r.Body).Decode(&gr); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if err := wsStorage.SaveGroups(gr); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"ok":true}`))

		default:
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		}
	})

	// Storage API: workspace experiences (Harness^2 experience library)
	mux.HandleFunc("/api/experience", func(w http.ResponseWriter, r *http.Request) {
		wsParam := r.URL.Query().Get("workspace")
		if wsParam == "" {
			wsParam = "general"
		}

		switch r.Method {
		case http.MethodGet:
			exps, err := wsStorage.GetExperiences(wsParam)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"workspace":   wsParam,
				"experiences": exps,
			})

		case http.MethodPost:
			var exp ExperienceEntry
			if err := json.NewDecoder(r.Body).Decode(&exp); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if strings.TrimSpace(exp.Cue) == "" || strings.TrimSpace(exp.Lesson) == "" {
				http.Error(w, "Both 'cue' and 'lesson' are required", http.StatusBadRequest)
				return
			}
			if err := wsStorage.SaveExperience(wsParam, exp); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"ok":true}`))

		case http.MethodDelete:
			id := r.URL.Query().Get("id")
			if id == "" {
				http.Error(w, "Missing 'id' parameter", http.StatusBadRequest)
				return
			}
			if err := wsStorage.DeleteExperience(wsParam, id); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"ok":true}`))

		default:
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		}
	})

	// getEffectiveContext resolves the agentic context limit (tokens) with one,
	// documented precedence — the single source of truth for every server-side
	// consumer (page config injection, synthetic /props, /api/config), so they
	// always agree:
	//
	//  1. CLI -context flag — explicit launch-time override (0 = unset)
	//  2. UI "Context limit" setting (workspace storage) — explicit user choice
	//     (0 / empty / invalid = unset)
	//  3. Auto-detect: probe upstream llama-server /props (works for local/LAN
	//     servers; cloud providers expose no /props and yield 0)
	//  4. Default 65536 — conservative fallback safe for any provider
	getEffectiveContext := func() int {
		ctxVal := *contextLimitFlag
		if ctxVal <= 0 {
			ctxVal = getContextLimitSetting()
		}
		if ctxVal <= 0 {
			curTarget, _, _ := getEffectiveTargetURL()
			ctxVal = fetchServerContextLimit(curTarget)
		}
		if ctxVal <= 0 {
			ctxVal = 65536
		}
		return ctxVal
	}

	getFallbackModelsJSON := func() []byte {
		_, curURL, _ := getEffectiveTargetURL()
		dataList := []map[string]interface{}{}
		if strings.Contains(curURL.Host, "z.ai") || strings.Contains(curURL.Host, "bigmodel") {
			defaultGLM := []string{"glm-5.2", "glm-5.3", "glm-5.3-flash", "glm-5.1", "glm-4.7", "glm-4.5", "glm-4-plus", "glm-4-air", "glm-4-flash"}
			for _, gid := range defaultGLM {
				dataList = append(dataList, map[string]interface{}{
					"id":     gid,
					"model":  gid,
					"object": "model",
					"status": map[string]interface{}{
						"value": "loaded",
					},
				})
			}
		}
		// Also include all known conversation models so existing conversations remain active and selectable
		for _, convModel := range getAllKnownConversationModels(*dataDir) {
			found := false
			for _, item := range dataList {
				if item["id"] == convModel || item["model"] == convModel {
					found = true
					break
				}
			}
			if !found {
				dataList = append(dataList, map[string]interface{}{
					"id":     convModel,
					"model":  convModel,
					"object": "model",
					"status": map[string]interface{}{
						"value": "loaded",
					},
				})
			}
		}
		resp, _ := json.Marshal(map[string]interface{}{
			"object": "list",
			"data":   dataList,
		})
		return resp
	}

	// Ensures all models returned to llama-ui in router mode have status: { value: "loaded" }
	// so that the UI never throws "TypeError: Cannot read properties of undefined (reading 'value')"
	// and serverless cloud models are immediately recognised as loaded without hanging spinners.
	normalizeModelsJSON := func(rawJSON []byte) []byte {
		if decompressed, err := decompressGzipIfNeeded(rawJSON); err == nil {
			rawJSON = decompressed
		}

		var payload map[string]interface{}
		if err := json.Unmarshal(rawJSON, &payload); err != nil {
			log.Printf("[models] Upstream returned non-JSON payload (%d bytes): %v; using fallback models", len(rawJSON), err)
			return getFallbackModelsJSON()
		}

		dataRaw, ok := payload["data"]
		if !ok {
			return getFallbackModelsJSON()
		}

		dataList, ok := dataRaw.([]interface{})
		if !ok {
			return getFallbackModelsJSON()
		}

		hasModel := func(id string) bool {
			for _, item := range dataList {
				if m, isM := item.(map[string]interface{}); isM {
					if m["id"] == id || m["model"] == id {
						return true
					}
				}
			}
			return false
		}

		for _, item := range dataList {
			if m, isM := item.(map[string]interface{}); isM {
				if _, hasStatus := m["status"]; !hasStatus {
					m["status"] = map[string]interface{}{"value": "loaded"}
				} else if stMap, isStMap := m["status"].(map[string]interface{}); isStMap {
					if _, hasVal := stMap["value"]; !hasVal {
						stMap["value"] = "loaded"
					}
				}
				if _, hasModelKey := m["model"]; !hasModelKey {
					m["model"] = m["id"]
				}
			}
		}

		_, curURL, _ := getEffectiveTargetURL()
		if strings.Contains(curURL.Host, "z.ai") || strings.Contains(curURL.Host, "bigmodel") {
			defaultGLM := []string{"glm-5.2", "glm-5.3", "glm-5.3-flash", "glm-5.1", "glm-4.7", "glm-4.5", "glm-4-plus", "glm-4-air", "glm-4-flash"}
			for _, gid := range defaultGLM {
				if !hasModel(gid) {
					dataList = append(dataList, map[string]interface{}{
						"id":     gid,
						"model":  gid,
						"object": "model",
						"status": map[string]interface{}{
							"value": "loaded",
						},
					})
				}
			}
		}

		// Also ensure any models used in existing conversations are present in models list
		// so llama-ui never blocks continuing existing chats with "Selected model is not available"
		for _, convModel := range getAllKnownConversationModels(*dataDir) {
			if !hasModel(convModel) {
				dataList = append(dataList, map[string]interface{}{
					"id":     convModel,
					"model":  convModel,
					"object": "model",
					"status": map[string]interface{}{
						"value": "loaded",
					},
				})
			}
		}

		payload["data"] = dataList
		normalized, err := json.Marshal(payload)
		if err != nil {
			return getFallbackModelsJSON()
		}
		return normalized
	}

	loadModelHandler := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var req struct {
			Model string `json:"model"`
		}
		body, _ := io.ReadAll(r.Body)
		if len(body) > 0 {
			_ = json.Unmarshal(body, &req)
		}

		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"success":true,"status":"loaded"}`))

		if req.Model != "" {
			eventData, _ := json.Marshal(map[string]interface{}{
				"event": "status_change",
				"model": req.Model,
				"data": map[string]interface{}{
					"status": "loaded",
				},
			})
			modelHub.broadcast([]byte("data: " + string(eventData) + "\n\n"))
		}
	}

	unloadModelHandler := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		var req struct {
			Model string `json:"model"`
		}
		body, _ := io.ReadAll(r.Body)
		if len(body) > 0 {
			_ = json.Unmarshal(body, &req)
		}

		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"success":true,"status":"unloaded"}`))

		if req.Model != "" {
			eventData, _ := json.Marshal(map[string]interface{}{
				"event": "status_change",
				"model": req.Model,
				"data": map[string]interface{}{
					"status": "unloaded",
				},
			})
			modelHub.broadcast([]byte("data: " + string(eventData) + "\n\n"))
		}
	}

	sseHandler := func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "Streaming unsupported", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.WriteHeader(http.StatusOK)
		flusher.Flush()

		ch := make(chan []byte, 16)
		modelHub.mu.Lock()
		modelHub.clients[ch] = true
		modelHub.mu.Unlock()

		defer func() {
			modelHub.mu.Lock()
			delete(modelHub.clients, ch)
			modelHub.mu.Unlock()
		}()

		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()

		for {
			select {
			case <-r.Context().Done():
				return
			case <-ticker.C:
				w.Write([]byte(": keepalive\n\n"))
				flusher.Flush()
			case msg := <-ch:
				w.Write(msg)
				flusher.Flush()
			}
		}
	}

	// Graceful models handler (for llama.cpp /models route fallback and cloud multi-model discovery)
	modelsHandler := func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/load") {
			loadModelHandler(w, r)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/unload") {
			unloadModelHandler(w, r)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/sse") {
			sseHandler(w, r)
			return
		}

		if r.Method != http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			w.Write([]byte(`{"success":true}`))
			return
		}

		client := &http.Client{Timeout: 5 * time.Second}
		queryUpstream := func(u string) ([]byte, bool) {
			req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, u, nil)
			if err != nil {
				return nil, false
			}
			for k, v := range r.Header {
				lowerK := strings.ToLower(k)
				if lowerK != "accept-encoding" && lowerK != "host" {
					req.Header[k] = v
				}
			}
			_, curURL, _ := getEffectiveTargetURL()
			req.Host = curURL.Host
			if req.Header.Get("Authorization") == "" {
				if key := getEffectiveApiKey(); key != "" {
					req.Header.Set("Authorization", "Bearer "+key)
				}
			}
			resp, err := client.Do(req)
			if err != nil {
				return nil, false
			}
			defer resp.Body.Close()
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				b, err := io.ReadAll(resp.Body)
				if err == nil && len(b) > 0 {
					if decompressed, dErr := decompressGzipIfNeeded(b); dErr == nil {
						return decompressed, true
					}
					return b, true
				}
			}
			return nil, false
		}

		curTarget, _, _ := getEffectiveTargetURL()
		candidates := []string{
			strings.TrimRight(curTarget, "/") + r.URL.RequestURI(),
			strings.TrimRight(curTarget, "/") + "/models",
			strings.TrimRight(curTarget, "/") + "/v1/models",
		}
		for _, cand := range candidates {
			if b, ok := queryUpstream(cand); ok {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				w.Write(normalizeModelsJSON(b))
				return
			}
		}

		// Fallback for cloud providers when upstream cannot be reached directly
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.Write(getFallbackModelsJSON())
	}

	// Chat completions proxy handler that logs and dynamically augments system prompts with the Harness^2 experience library
	v1Handler := func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" || r.URL.Path == "/v1/models/" {
			modelsHandler(w, r)
			return
		}
		if r.URL.Path == "/v1/streams/lookup" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			w.Write([]byte("[]"))
			return
		}
		if r.Method == http.MethodPost && (strings.HasSuffix(r.URL.Path, "/chat/completions") || strings.HasSuffix(r.URL.Path, "/completions")) {
			bodyBytes, err := io.ReadAll(r.Body)
			if err == nil {
				// Augment system prompt with active workspace experiences (Harness^2 paradigm)
				var rawReq map[string]interface{}
				if jsonErr := json.Unmarshal(bodyBytes, &rawReq); jsonErr == nil {
					if msgs, ok := rawReq["messages"].([]interface{}); ok && len(msgs) > 0 {
						needsReMarshal := false
						_, curURL, curIsCloud := getEffectiveTargetURL()
						isZaiTarget := strings.Contains(curURL.Host, "z.ai") || strings.Contains(curURL.Host, "bigmodel")

						// Normalize messages only for Z.ai / GLM cloud APIs that require pure string content
						// and reject array content parts with 'messages.content.type 参数非法，取值范围 [text]'.
						// Preserve multimodal content arrays (e.g. image_url) for llama-server and other vision APIs.
						if isZaiTarget {
							for i, m := range msgs {
								if msgMap, isMap := m.(map[string]interface{}); isMap {
									if contentList, isList := msgMap["content"].([]interface{}); isList {
										var sb strings.Builder
										for _, part := range contentList {
											if partMap, isPartMap := part.(map[string]interface{}); isPartMap {
												if pType, ok := partMap["type"].(string); ok {
													switch pType {
													case "text":
														if txt, hasTxt := partMap["text"].(string); hasTxt {
															sb.WriteString(txt)
														}
													case "image_url":
														if imgMap, hasImg := partMap["image_url"].(map[string]interface{}); hasImg {
															if u, hasU := imgMap["url"].(string); hasU && len(u) < 200 {
																sb.WriteString("\n[Image: ")
																sb.WriteString(u)
																sb.WriteString("]\n")
															}
														}
													}
												}
											} else if partStr, isPartStr := part.(string); isPartStr {
												sb.WriteString(partStr)
											}
										}
										msgMap["content"] = sb.String()
										msgs[i] = msgMap
										needsReMarshal = true
									}
								}
							}
						}

						// Only skip coding/harness injection on title generation.
						// Compaction appends its instruction to the live conversation prefix
						// so token 0..N MUST stay byte-for-byte identical for prefix caching.
						isAuxiliaryReq := false
						for _, m := range msgs {
							if msgMap, isMap := m.(map[string]interface{}); isMap {
								role, _ := msgMap["role"].(string)
								if role != "system" && role != "user" {
									continue
								}
								s, _ := msgMap["content"].(string)
								if strings.Contains(s, "generate a short, concise title") {
									isAuxiliaryReq = true
									break
								}
							}
						}

						if !isAuxiliaryReq {
							// Use the first user message so the injected system prompt stays
							// byte-for-byte identical across follow-up turns (preserving KV cache).
							firstUserQuery := ""
							for i := 0; i < len(msgs); i++ {
								if msgMap, isMap := msgs[i].(map[string]interface{}); isMap {
									if role, _ := msgMap["role"].(string); role == "user" {
										if s, ok := msgMap["content"].(string); ok {
											firstUserQuery = s
										} else if parts, ok := msgMap["content"].([]interface{}); ok {
											var qb strings.Builder
											for _, p := range parts {
												if pm, ok := p.(map[string]interface{}); ok {
													if txt, ok := pm["text"].(string); ok {
														qb.WriteString(txt)
														qb.WriteByte(' ')
													}
												}
											}
											firstUserQuery = qb.String()
										}
										break
									}
								}
							}

							cwd := r.Header.Get("x-tool-cwd")
							wsName := wsStorage.ResolveWorkspaceNameForCwd(cwd)
							convCacheKey := r.Header.Get("x-conversation-id")
							if convCacheKey == "" {
								convCacheKey = wsName + ":" + firstUserQuery
							}
							frozenHarnessMu.Lock()
							loadFrozenHarnessLocked(wsStorage.dataDir)
							harnessText, hasFrozen := frozenHarnessByConv[convCacheKey]
							if !hasFrozen {
								exps, _ := wsStorage.GetExperiences(wsName)
								harnessText = FormatExperiencesForPromptWithQuery(exps, firstUserQuery)
								frozenHarnessByConv[convCacheKey] = harnessText
								if len(frozenHarnessByConv) > 256 {
									frozenHarnessByConv = map[string]string{convCacheKey: harnessText}
								}
								saveFrozenHarnessLocked(wsStorage.dataDir)
							}
							frozenHarnessMu.Unlock()

							const defaultCodingSystemPrompt = "You are a coding agent operating in a local workspace. Your goal is to complete the user's task accurately, directly, and with minimal wasted steps.\n\nExecution discipline:\n- Keep internal reasoning brief and focused on the immediate next action.\n- Batch independent read/search/edit tool calls in the same turn or combine shell commands instead of one-by-one probes.\n- Make minimal, targeted edits to only the files required, verify once with the existing build or test command, and conclude immediately."
							const progressUpdatesPolicy = "\n\n## Progress updates\nBefore your first tool call, state in one sentence what you are about to do. While working, give short updates at key moments: when you find something, change direction, or hit a blocker. Brief is good; silent is not. One sentence per update is almost always enough. Use the user's language.\nShare useful findings, decisions, and next steps, not your internal deliberation. Group related operations into one update rather than narrating each tool call. Do not invent progress or repeat an update when nothing has changed.\nBefore a lengthy operation, briefly say what you are doing and why. If work remains, include your update with the next tool call in the same response: a reply without a tool call ends your turn. Finish with the result, not a promise to keep working."
							const taskExecutionPolicy = "\n\n## Task execution\nDo not comment on task size, complexity, or effort. For multi-step tasks, immediately write a short checklist to `.agent_todo.md` in the workspace root using `write_file`, then execute one step at a time and update it with `edit_file` as each step finishes. For simple 1-2 step tasks, skip the file and act directly. Remove `.agent_todo.md` once all steps are done and verified."
							const noCommentsPolicy = "\n\n[Strict No-Comments Code Policy]\nRULE 1: Output ONLY executable source code.\nRULE 2: Strip all human-readable annotations. Zero inline comments, zero block comments, zero docstrings, zero JSDoc/Javadoc, zero TODOs, and zero explanatory text.\nRULE 3: Express intent strictly through descriptive symbol names, clear control flow, and type signatures."

							hasSystem := false
							for i, m := range msgs {
								if msgMap, isMap := m.(map[string]interface{}); isMap {
									if role, hasRole := msgMap["role"].(string); hasRole && role == "system" {
										hasSystem = true
										if existingContent, isStr := msgMap["content"].(string); isStr {
											updated := existingContent
											if !strings.Contains(updated, "## Progress updates") {
												updated += progressUpdatesPolicy
											}
											if !strings.Contains(updated, "## Task execution") {
												updated += taskExecutionPolicy
											}
											if !strings.Contains(updated, "[Strict No-Comments Code Policy]") {
												updated += noCommentsPolicy
											}
											if harnessText != "" && !strings.Contains(updated, "[Active Workspace Harness") {
												updated += harnessText
											}
											if updated != existingContent {
												msgMap["content"] = updated
												msgs[i] = msgMap
												needsReMarshal = true
											}
										}
										break
									}
								}
							}
							if !hasSystem {
								sysMsg := map[string]interface{}{
									"role":    "system",
									"content": defaultCodingSystemPrompt + progressUpdatesPolicy + taskExecutionPolicy + noCommentsPolicy + harnessText,
								}
								rawReq["messages"] = append([]interface{}{sysMsg}, msgs...)
								needsReMarshal = true
							}
						}

						// Route legacy or unknown conversation models to active cloud model (e.g. glm-5.2)
						if isZaiTarget {
							reqModel, _ := rawReq["model"].(string)
							if !strings.HasPrefix(strings.ToLower(reqModel), "glm") {
								rawReq["model"] = "glm-5.2"
								needsReMarshal = true
							}
						}

						// Detect whether the effective target is a local/LAN native llama-server,
						// which accepts OpenAI-style -1 as "unlimited". Any other target
						// (cloud providers, external OpenAI-compatible gateways) rejects it.
						isNativeLlamaTarget := isNativeLlamaTargetURL(curURL)

						// Clamp and sanitize max_tokens for anything that is not a native
						// llama-server: cloud providers (e.g. Z.ai requires [1, 131072]) and
						// OpenAI-compatible gateways (LiteLLM etc.) reject -1 / 0 values.
						if curIsCloud || !isNativeLlamaTarget {
							if mt, hasMt := rawReq["max_tokens"]; hasMt {
								if mtVal, ok := mt.(float64); ok {
									if mtVal <= 0 {
										rawReq["max_tokens"] = 8192
										needsReMarshal = true
									} else if mtVal > 131072 {
										rawReq["max_tokens"] = 131072
										needsReMarshal = true
									}
								}
							} else if curIsCloud {
								rawReq["max_tokens"] = 8192
								needsReMarshal = true
							}
						}

						// Remove llama.cpp proprietary sampler parameters that cloud APIs reject
						if curIsCloud {
							proprietaryKeys := []string{
								"n_predict", "dynatemp_range", "dynatemp_exponent",
								"min_p", "typ_p", "xtc_probability", "xtc_threshold",
								"dry_multiplier", "dry_base", "dry_allowed_length", "dry_penalty_last_n",
								"samplers", "return_progress", "sse_ping_interval", "reasoning_format",
								"custom", "chat_template_kwargs",
							}
							for _, pk := range proprietaryKeys {
								if _, exists := rawReq[pk]; exists {
									delete(rawReq, pk)
									needsReMarshal = true
								}
							}
						}

						if needsReMarshal {
							if newBytes, mErr := json.Marshal(rawReq); mErr == nil {
								bodyBytes = newBytes
							}
						}
					}
				}

				if len(bodyBytes) <= 16*1024*1024 {
					var req struct {
						NPredict *int `json:"n_predict"`
						Messages []struct {
							Role    string          `json:"role"`
							Content json.RawMessage `json:"content"`
						} `json:"messages"`
					}
					if jsonErr := json.Unmarshal(bodyBytes, &req); jsonErr == nil {
						isPreEncode := req.NPredict != nil && *req.NPredict == 0
						n := len(req.Messages)
						// Only log on the initial user prompt submission (last message is from user),
						// skipping intermediate tool loops (role: "tool"), pre-encode, title generation, and compaction.
						if !isPreEncode && n > 0 && req.Messages[n-1].Role == "user" {
							contentStr := string(req.Messages[n-1].Content)
							if len(contentStr) > 2000 {
								contentStr = contentStr[:2000] + "..."
							}
							isTitleGen := strings.Contains(contentStr, "generate a short, concise title")
							isCompaction := strings.Contains(contentStr, "Summarize this conversation so it can seamlessly continue") ||
								strings.Contains(contentStr, "You are compressing conversation history") ||
								strings.Contains(contentStr, "Harness^2 structured state")
							if !isTitleGen && !isCompaction {
								globalPathlayerGuard.ResetAllSessions()
								log.Printf("\n[llama-server] >>> User prompt (%d bytes payload):\n%s\n", len(bodyBytes), contentStr)
							} else if isCompaction {
								log.Printf("\n[llama-server] >>> Compacting conversation using Harness^2 structured state (%d bytes)...\n", len(bodyBytes))
							}
						}
					}
				}
				r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
				r.ContentLength = int64(len(bodyBytes))
				r.Header.Set("Content-Length", strconv.Itoa(len(bodyBytes)))
			}
		}
		proxy.ServeHTTP(w, r)
	}

	// Native tools handler: completely standalone tool execution (zero dependency on llama-server --agent)
	toolsHandler := func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			writeToolJSON(w, GetToolsCatalog())
			return
		}

		if r.Method == http.MethodPost {
			bodyBytes, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, "Failed to read request body", http.StatusBadRequest)
				return
			}
			var req struct {
				Tool   string                 `json:"tool"`
				Params map[string]interface{} `json:"params"`
				Stream bool                   `json:"stream"`
			}
			if err := json.Unmarshal(bodyBytes, &req); err != nil {
				http.Error(w, fmt.Sprintf("Invalid JSON: %v", err), http.StatusBadRequest)
				return
			}

			isStream := req.Stream || r.URL.Query().Get("stream") == "true"
			if req.Params == nil {
				req.Params = make(map[string]interface{})
			}

			if req.Tool == "revert_file_delete" || req.Tool == "revert_file_restore" {
				ExecuteTool(w, r, req.Tool, req.Params, isStream)
				return
			}

			sessionKey := r.Header.Get("x-tool-cwd")
			if sessionKey == "" {
				sessionKey = "default"
			}
			if shortMsg, action, blocked := globalPathlayerGuard.CheckShortCircuit(sessionKey, req.Tool, req.Params); blocked {
				w.Header().Set("X-Pathlayer-Action", action.String())
				if isStream {
					flusher, _ := w.(http.Flusher)
					w.Header().Set("Content-Type", "text/event-stream")
					w.Header().Set("Cache-Control", "no-cache")
					w.Header().Set("Connection", "keep-alive")
					sendSSEEvent(w, flusher, map[string]interface{}{"chunk": shortMsg})
					sendSSEEvent(w, flusher, map[string]interface{}{"done": true})
				} else {
					writeToolError(w, shortMsg)
				}
				return
			}

			if isStream && req.Tool == "exec_shell_command" {
				sseW := newSSEGuardWriter(w)
				ExecuteTool(sseW, r, req.Tool, req.Params, true)
				fullOut := sseW.outputText.String()
				errText := sseW.ErrorText()
				if errText == "" {
					errText = extractToolErrorFromOutput(req.Tool, fullOut)
				}
				decision := globalPathlayerGuard.ObserveAndDecide(sessionKey, req.Tool, req.Params, errText, fullOut)
				sseW.Finalize(formatGuardDirective(decision))
				return
			}

			capW := &guardResponseCapture{header: make(http.Header)}
			ExecuteTool(capW, r, req.Tool, req.Params, false)
			respBody := capW.body.Bytes()
			rawText := extractGuardText(respBody)
			errText := extractToolErrorFromResponse(req.Tool, respBody, rawText)
			decision := globalPathlayerGuard.ObserveAndDecide(sessionKey, req.Tool, req.Params, errText, rawText)
			if decision.Action != ActionNone {
				w.Header().Set("X-Pathlayer-Action", decision.Action.String())
				respBody = injectGuardDirectiveIntoJSON(respBody, formatGuardDirective(decision))
			}
			for k, vals := range capW.header {
				for _, v := range vals {
					w.Header().Add(k, v)
				}
			}
			if capW.statusCode != 0 {
				w.WriteHeader(capW.statusCode)
			}
			_, _ = w.Write(respBody)
			return
		}

		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}

	// Graceful props handler (tries upstream; falls back to standard config if cloud API returns 404/502)
	propsHandler := func(w http.ResponseWriter, r *http.Request) {
		client := &http.Client{Timeout: 3 * time.Second}
		curTarget, curURL, curIsCloud := getEffectiveTargetURL()
		reqURL := strings.TrimRight(curTarget, "/") + r.URL.RequestURI()
		req, err := http.NewRequestWithContext(r.Context(), r.Method, reqURL, r.Body)
		if err == nil {
			for k, v := range r.Header {
				req.Header[k] = v
			}
			req.Host = curURL.Host
			if req.Header.Get("Authorization") == "" {
				if key := getEffectiveApiKey(); key != "" {
					req.Header.Set("Authorization", "Bearer "+key)
				}
			}
			resp, err := client.Do(req)
			if err == nil && resp.StatusCode >= 200 && resp.StatusCode < 300 {
				defer resp.Body.Close()
				for k, v := range resp.Header {
					if strings.HasPrefix(strings.ToLower(k), "access-control-allow-") {
						continue
					}
					w.Header()[k] = v
				}
				w.WriteHeader(resp.StatusCode)
				io.Copy(w, resp.Body)
				return
			}
			if resp != nil {
				resp.Body.Close()
			}
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		hasVision := true
		if strings.Contains(curURL.Host, "z.ai") || strings.Contains(curURL.Host, "bigmodel") {
			hasVision = false
		}

		respPayload := map[string]interface{}{
			"default_generation_settings": map[string]interface{}{
				"n_ctx": getEffectiveContext(),
				"params": map[string]interface{}{
					"temperature": 0.7,
					"top_p":       0.95,
				},
			},
			"total_slots": 1,
			"modalities": map[string]interface{}{
				"text":   true,
				"vision": hasVision,
			},
		}
		if curIsCloud {
			respPayload["role"] = "router"
		}
		json.NewEncoder(w).Encode(respPayload)
	}

	// Graceful slots handler (reports idle slot for cloud APIs to avoid 404 polling errors in UI)
	slotsHandler := func(w http.ResponseWriter, r *http.Request) {
		client := &http.Client{Timeout: 2 * time.Second}
		curTarget, _, _ := getEffectiveTargetURL()
		reqURL := strings.TrimRight(curTarget, "/") + r.URL.RequestURI()
		req, err := http.NewRequestWithContext(r.Context(), r.Method, reqURL, r.Body)
		if err == nil {
			for k, v := range r.Header {
				req.Header[k] = v
			}
			_, curURL, _ := getEffectiveTargetURL()
			req.Host = curURL.Host
			if req.Header.Get("Authorization") == "" {
				if key := getEffectiveApiKey(); key != "" {
					req.Header.Set("Authorization", "Bearer "+key)
				}
			}
			resp, err := client.Do(req)
			if err == nil && resp.StatusCode >= 200 && resp.StatusCode < 300 {
				defer resp.Body.Close()
				for k, v := range resp.Header {
					if strings.HasPrefix(strings.ToLower(k), "access-control-allow-") {
						continue
					}
					w.Header()[k] = v
				}
				w.WriteHeader(resp.StatusCode)
				io.Copy(w, resp.Body)
				return
			}
			if resp != nil {
				resp.Body.Close()
			}
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode([]map[string]interface{}{
			{
				"id":            0,
				"id_task":       0,
				"is_processing": false,
			},
		})
	}

	// Standalone CORS proxy handler for MCP servers (independent of llama-server)
	corsProxyHandler := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS, PUT, DELETE, PATCH")
		w.Header().Set("Access-Control-Allow-Headers", "*")

		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusOK)
			return
		}

		targetParam := r.URL.Query().Get("url")
		if targetParam == "" {
			http.Error(w, "Missing 'url' query parameter", http.StatusBadRequest)
			return
		}
		targetParsed, err := url.Parse(targetParam)
		if err != nil {
			http.Error(w, "Invalid target URL", http.StatusBadRequest)
			return
		}

		outReq, err := http.NewRequestWithContext(r.Context(), r.Method, targetParam, r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		// Forward headers (stripping the x-llama-server-proxy-header- prefix)
		const prefix = "x-llama-server-proxy-header-"
		for k, values := range r.Header {
			lowerK := strings.ToLower(k)
			if strings.HasPrefix(lowerK, prefix) {
				actualHeader := strings.TrimPrefix(lowerK, prefix)
				for _, v := range values {
					outReq.Header.Add(actualHeader, v)
				}
			} else if lowerK != "host" && lowerK != "connection" {
				for _, v := range values {
					outReq.Header.Add(k, v)
				}
			}
		}
		outReq.Host = targetParsed.Host

		transport := http.DefaultTransport
		resp, err := transport.RoundTrip(outReq)
		if err != nil {
			http.Error(w, fmt.Sprintf("Proxy fetch failed: %v", err), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()

		for k, values := range resp.Header {
			if strings.HasPrefix(strings.ToLower(k), "access-control-allow-") {
				continue
			}
			for _, v := range values {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)

		if flusher, ok := w.(http.Flusher); ok {
			isSSE := strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream")
			if isSSE && strings.HasSuffix(outReq.URL.Path, "/chat/completions") {
				streamWithLoopGuard(w, flusher, resp.Body)
			} else {
				buf := make([]byte, 4096)
				for {
					n, err := resp.Body.Read(buf)
					if n > 0 {
						w.Write(buf[:n])
						flusher.Flush()
					}
					if err != nil {
						break
					}
				}
			}
		} else {
			io.Copy(w, resp.Body)
		}
	}

	mux.HandleFunc("/v1/", v1Handler)
	mux.HandleFunc("/v1/models", modelsHandler)
	mux.HandleFunc("/v1/models/", modelsHandler)
	mux.HandleFunc("/v1/streams/lookup", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("[]"))
	})
	mux.HandleFunc("/tools", toolsHandler)
	mux.HandleFunc("/slots", slotsHandler)
	mux.HandleFunc("/props", propsHandler)
	mux.HandleFunc("/models", modelsHandler)
	mux.HandleFunc("/models/", modelsHandler)
	mux.HandleFunc("/models/load", loadModelHandler)
	mux.HandleFunc("/models/unload", unloadModelHandler)
	mux.HandleFunc("/models/sse", sseHandler)
	mux.HandleFunc("/cors-proxy", corsProxyHandler)
	mux.HandleFunc("/api/mcp/stdio", handleMCPStdio)

	mux.HandleFunc("/api/config", func(w http.ResponseWriter, r *http.Request) {
		ctxVal := getEffectiveContext()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"contextLimit":    ctxVal,
			"compactionRatio": 0.8,
			"guardEnabled":    globalPathlayerGuard.Enabled(),
		})
	})

	// Log bridge endpoint to output client compaction & events directly to terminal shell
	mux.HandleFunc("/api/log", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			body, _ := io.ReadAll(http.MaxBytesReader(w, r.Body, 1*1024*1024))
			log.Printf("\n%s\n", string(body))
			w.WriteHeader(http.StatusOK)
			return
		}
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	})

	// Start local HTTP/SSE server for unbuffered streaming (Chat/Models/Tools)
	corsHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin != "" {
			if !isAllowedLocalOrigin(origin) {
				http.Error(w, "Origin not allowed", http.StatusForbidden)
				return
			}
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Vary", "Origin")
		}
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, PATCH, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "*")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		mux.ServeHTTP(w, r)
	})

	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", *port))
	if err != nil {
		ln, err = net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			log.Fatalf("Failed to bind local API server: %v", err)
		}
	}
	actualPort := ln.Addr().(*net.TCPAddr).Port
	apiBaseURL := fmt.Sprintf("http://127.0.0.1:%d", actualPort)

	// Static Web Handler (serves embedded llama-ui with SPA fallback and dynamic config injection)
	fileServer := http.FileServer(http.FS(distSub))

	serveIndex := func(w http.ResponseWriter) {
		indexData, err := fs.ReadFile(distSub, "index.html")
		if err != nil {
			http.Error(w, "index.html not found in embedded assets", http.StatusNotFound)
			return
		}
		ctxVal := getEffectiveContext()
		effectiveKey := getEffectiveApiKey()
		effectiveServerUrl := getEffectiveServerUrlRaw()
		configScript := fmt.Sprintf(`<script>
window.LLAMA_AGENT_API_BASE = %s;
window.LLAMA_AGENT_CONFIG = { contextLimit: %d, compactionRatio: 0.8, apiKey: %s };
(function() {
  var apiBase = window.LLAMA_AGENT_API_BASE;
  var apiPrefixes = ["/v1/", "/tools", "/slots", "/props", "/models", "/api/", "/cors-proxy"];
  function rewriteApiUrl(url) {
    if (typeof url !== "string") return url;
    var path = url;
    if (path.indexOf("./") === 0) {
      path = path.slice(1);
    } else if (path.indexOf("http://wails.localhost/") === 0) {
      path = path.slice("http://wails.localhost".length);
    } else if (path.indexOf("https://wails.localhost/") === 0) {
      path = path.slice("https://wails.localhost".length);
    }
    if (path.charAt(0) === "/") {
      for (var i = 0; i < apiPrefixes.length; i++) {
        if (path === apiPrefixes[i] || path.indexOf(apiPrefixes[i]) === 0) {
          return apiBase + path;
        }
      }
    }
    return url;
  }
  var origFetch = window.fetch;
  if (typeof origFetch === "function") {
    window.fetch = function(input, init) {
      if (typeof input === "string") {
        input = rewriteApiUrl(input);
      } else if (input && typeof input.url === "string") {
        var rewritten = rewriteApiUrl(input.url);
        if (rewritten !== input.url) {
          input = new Request(rewritten, input);
        }
      }
      return origFetch.call(this, input, init);
    };
  }
  var OrigEventSource = window.EventSource;
  if (typeof OrigEventSource === "function") {
    window.EventSource = function(url, eventSourceInitDict) {
      return new OrigEventSource(rewriteApiUrl(url), eventSourceInitDict);
    };
    window.EventSource.prototype = OrigEventSource.prototype;
  }

  var sKey = %s;
  var sUrl = %s;
  var lastSyncedUrl = sUrl;
  var uiConfigKey = "LlamaUi.config";

  function postSetting(path, body) {
    return fetch(path, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(body)
    }).catch(function(){});
  }

  function extractConfig(k, raw) {
    if (typeof raw !== "string") return null;
    if (k === uiConfigKey || k === "LlamaCppWebui.config") {
      var c = JSON.parse(raw);
      return c && typeof c === "object" ? c : null;
    }
    if (k === "settings") {
      var p = JSON.parse(raw);
      return p && p.config && typeof p.config === "object" ? p.config : null;
    }
    return null;
  }

  try {
    var raw = localStorage.getItem(uiConfigKey);
    var cfg = raw ? extractConfig(uiConfigKey, raw) : null;
    if (!cfg) {
      var legacyRaw = localStorage.getItem("settings");
      cfg = legacyRaw ? extractConfig("settings", legacyRaw) : null;
    }
    if (cfg) {
      var changed = false;
      if (!cfg.theme || (cfg.theme === "system" && !localStorage.getItem("llama_agent_theme_init"))) {
        cfg.theme = "dark";
        changed = true;
      }
      localStorage.setItem("llama_agent_theme_init", "1");
      if (sKey && (!cfg.apiKey || cfg.apiKey.trim() === "")) {
        cfg.apiKey = sKey;
        changed = true;
      } else if (cfg.apiKey && cfg.apiKey.trim() !== "" && !sKey) {
        postSetting("/api/storage/settings/apikey", { apiKey: cfg.apiKey.trim() });
      }
      if (sUrl && (!cfg.serverUrl || cfg.serverUrl.trim() === "")) {
        cfg.serverUrl = sUrl;
        changed = true;
      } else if (cfg.serverUrl && cfg.serverUrl.trim() !== "" && !sUrl) {
        lastSyncedUrl = cfg.serverUrl.trim();
        postSetting("/api/storage/settings/serverurl", { serverUrl: lastSyncedUrl }).then(function() {
          window.location.reload();
        });
      }
      if (changed) {
        localStorage.setItem(uiConfigKey, JSON.stringify(cfg));
      }
    } else {
      var initCfg = { theme: "dark" };
      if (sKey) initCfg.apiKey = sKey;
      if (sUrl) initCfg.serverUrl = sUrl;
      localStorage.setItem(uiConfigKey, JSON.stringify(initCfg));
    }
    if (!localStorage.getItem("mode-watcher-mode") || localStorage.getItem("mode-watcher-mode") === "system") {
      if (!cfg || cfg.theme === "dark") {
        localStorage.setItem("mode-watcher-mode", "dark");
        document.documentElement.classList.add("dark");
      }
    }
  } catch(e) {}

  var origSet = localStorage.setItem;
  localStorage.setItem = function(k, v) {
    origSet.apply(this, arguments);
    try {
      var cfg = extractConfig(k, v);
      if (cfg) {
        if (typeof cfg.apiKey === "string") {
          postSetting("/api/storage/settings/apikey", { apiKey: cfg.apiKey.trim() });
        }
        if (typeof cfg.serverUrl === "string") {
          var nextUrl = cfg.serverUrl.trim();
          if (nextUrl !== lastSyncedUrl) {
            lastSyncedUrl = nextUrl;
            postSetting("/api/storage/settings/serverurl", { serverUrl: nextUrl }).then(function() {
              window.location.reload();
            });
          }
        }
      }
    } catch(err) {}
  };
})();
</script></head>`, marshalJSString(apiBaseURL), ctxVal, marshalJSString(effectiveKey), marshalJSString(effectiveKey), marshalJSString(effectiveServerUrl))
		modifiedIndex := strings.Replace(string(indexData), "</head>", configScript, 1)

		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
		w.Write([]byte(modifiedIndex))
	}

	// Disable PWA service worker caching inside the Wails desktop WebView
	mux.HandleFunc("/sw.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/javascript")
		w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
		w.Write([]byte("self.addEventListener('install', function(){ self.skipWaiting(); }); self.addEventListener('activate', function(){ self.registration.unregister(); });"))
	})

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		cleanPath := strings.TrimPrefix(filepath.ToSlash(filepath.Clean(r.URL.Path)), "/")
		if cleanPath == "." || cleanPath == "" || cleanPath == "index.html" {
			serveIndex(w)
			return
		}

		f, err := distSub.Open(cleanPath)
		if err == nil {
			stat, statErr := f.Stat()
			f.Close()
			if statErr == nil && !stat.IsDir() {
				fileServer.ServeHTTP(w, r)
				return
			}
		}

		// Fallback to embedded index.html
		serveIndex(w)
	})

	fmt.Println("==================================================================")
	fmt.Println("⚡ Llama Agent Desktop (Wails + Embedded Svelte UI)")
	fmt.Printf("🔌 Local API:     %s\n", apiBaseURL)
	initTargetURL, _, _ := getEffectiveTargetURL()
	fmt.Printf("🔗 Proxied to:    %s\n", initTargetURL)
	fmt.Printf("💾 Workspace DB:  %s\n", filepath.Join(*dataDir, "workspaces"))
	fmt.Println("==================================================================")

	go func() {
		if err := http.Serve(ln, corsHandler); err != nil && err != http.ErrServerClosed {
			log.Printf("Local API server error: %v", err)
		}
	}()

	webviewBrowserPath := strings.TrimSpace(os.Getenv("WEBVIEW2_BROWSER_EXECUTABLE_FOLDER"))
	if webviewBrowserPath == "" {
		if entries, err := os.ReadDir(`C:\WebView2`); err == nil {
			for _, e := range entries {
				if e.IsDir() && len(e.Name()) > 0 && e.Name()[0] >= '0' && e.Name()[0] <= '9' {
					webviewBrowserPath = filepath.Join(`C:\WebView2`, e.Name())
					break
				}
			}
		}
	}
	webviewUserDataPath := strings.TrimSpace(os.Getenv("WEBVIEW2_USER_DATA_FOLDER"))
	if webviewUserDataPath == "" {
		if fi, err := os.Stat(`C:\workspacedir`); err == nil && fi.IsDir() {
			webviewUserDataPath = `C:\workspacedir\.cache\webview2`
		}
	}

	var appMenu *menu.Menu
	if runtime.GOOS == "darwin" {
		appMenu = menu.NewMenu()
		appMenu.Append(menu.AppMenu())
		appMenu.Append(menu.EditMenu())
		appMenu.Append(menu.WindowMenu())
	}

	app := NewApp()
	if err := wails.Run(&options.App{
		Title:                    "Llama Agent",
		Width:                    1400,
		Height:                   900,
		MinWidth:                 900,
		MinHeight:                600,
		EnableDefaultContextMenu: true,
		Menu:                     appMenu,
		AssetServer: &assetserver.Options{
			Handler: corsHandler,
		},
		BackgroundColour: &options.RGBA{R: 15, G: 23, B: 42, A: 1},
		OnStartup:        app.startup,
		Bind: []interface{}{
			app,
		},
		Mac: &mac.Options{
			TitleBar:             mac.TitleBarDefault(),
			Appearance:           mac.NSAppearanceNameDarkAqua,
			WebviewIsTransparent: false,
			WindowIsTranslucent:  false,
			About: &mac.AboutInfo{
				Title:   "Llama Agent",
				Message: "Llama Agent Desktop",
			},
		},
		Windows: &windows.Options{
			WebviewIsTransparent: false,
			WindowIsTranslucent:  false,
			Theme:                windows.Dark,
			WebviewBrowserPath:   webviewBrowserPath,
			WebviewUserDataPath:  webviewUserDataPath,
		},
	}); err != nil {
		log.Fatalf("Wails error: %v", err)
	}
}
