# Llama Agent

A lightweight **Go + Wails desktop port** based on the original [`llama.cpp`](https://github.com/ggml-org/llama.cpp) server/WebUI, focused on **agentic coding workflows** and a clean desktop UI—with standalone native tool execution (no dependency on `llama-server --agent`).

Connect it to a local `llama-server` instance or any OpenAI-compatible API endpoint.

## Additions Over Original `llama.cpp`

- **Native Coding Tools** — Built-in `read_file`, `write_file`, `edit_file`, `file_outline`, `file_glob_search`, `grep_search`, `exec_shell_command`, `record_experience`, and `list_experiences` with symlink-safe workspace sandboxing.
- **Pathlayer Guard** — Graded loop, retry, and no-progress protection (`WARN` → `SUMMARIZE` → `FALLBACK` → `ESCALATE` → `STOP`), inspired by [`PathlayerLabs/pathlayer`](https://github.com/PathlayerLabs/pathlayer), that injects directives into tool responses, captures streaming shell exit codes/errors, and short-circuits repeated failing or identical calls.
- **Single-Batch Rolling Compaction** — Keeps recent native messages intact, compacts older history in at most 1 LLM call (trimming bulky tool outputs only in the temporary summary input to protect local KV cache), and falls back deterministically on overflow/failure. Manual compaction shares the same safety net.
- **Workspace Experience Library** — Modeled after [`google-research/harness2`](https://github.com/google-research/harness2); stores durable per-workspace lessons in `experience.json`, pins core shell/edit rules, and matches relevance against the **first** user message so the injected system prompt stays stable across follow-up turns (preserving `llama-server` KV cache).
- **MCP stdio Bridge** — Local WebSocket-to-stdio bridge (`/api/mcp/stdio`) for running MCP servers directly from the desktop app.
- **Accurate Wall-Clock Turn Timing** — Tracks real elapsed `wallMs` per prompt run instead of relying on inflated server-reported `prompt_ms`.
- **Desktop Security & Persistence** — Loopback/Wails-only CORS and WebSocket origin checks, HTML/JS-safe config injection, atomic JSON persistence for conversations/settings/groups, and automatic skipping of coding/harness prompt injection on auxiliary calls (compaction, title generation).

## Downloads

Prebuilt desktop binaries are automatically attached to each tagged release on the [Releases](https://github.com/anbuhckr/llama-agent/releases) page:

- **macOS (ARM64):** `Llama-Agent-macOS-arm64.zip`
- **Windows (AMD64):** `Llama-Agent-Windows-amd64.zip`
- **Linux (AMD64):** `Llama-Agent-Linux-amd64.tar.gz`

> On macOS, the app bundle is ad-hoc signed. If Gatekeeper blocks first launch, remove the quarantine attribute:
> ```bash
> xattr -cr "/path/to/Llama Agent.app"
> ```

## Building from Source

The compiled Svelte UI is embedded in `dist/` via `go:embed`.

### macOS (ARM64)
```bash
chmod +x build-mac.sh
./build-mac.sh
```

### Windows (AMD64)
```powershell
go build -tags "desktop,production" -ldflags="-s -w -H windowsgui" -o llama-agent.exe .
```

### Linux (AMD64)
Requires GTK 3 and WebKit2GTK 4.1 development libraries:
```bash
sudo apt-get update && sudo apt-get install -y libgtk-3-dev libwebkit2gtk-4.1-dev
CGO_ENABLED=1 go build -tags "desktop,production,webkit2_41" -ldflags="-s -w" -o llama-agent .
```

## Testing

```bash
go test ./...
```

## Local Data

Runtime data (settings, API keys, conversations, workspace manifests, and `experience.json`) is stored locally under `data/` and is excluded from git via `.gitignore`.

## License & Attribution

Released under the [MIT License](LICENSE).

Portions of the WebUI and server contract are derived from [`ggml-org/llama.cpp`](https://github.com/ggml-org/llama.cpp) (`Copyright (c) 2023-2026 The ggml authors`, MIT License). Desktop shell powered by [Wails](https://wails.io) (MIT License).

Additional designs & inspirations:
- **Pathlayer Guard:** [`PathlayerLabs/pathlayer`](https://github.com/PathlayerLabs/pathlayer)
- **Workspace Experience Library:** [`google-research/harness2`](https://github.com/google-research/harness2)
