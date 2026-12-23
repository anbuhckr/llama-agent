package main

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// WorkspaceManifest holds metadata about a workspace folder
type WorkspaceManifest struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	RootPath  string `json:"rootPath"`
	UpdatedAt int64  `json:"updatedAt"`
}

// ConversationFile represents a single conversation on disk
type ConversationFile struct {
	Conversation map[string]any   `json:"conversation"`
	Messages     []map[string]any `json:"messages"`
}

type WorkspaceStorage struct {
	dataDir string
	mu      sync.RWMutex
}

var safeNameRe = regexp.MustCompile(`[^a-zA-Z0-9_\-\.]`)

func sanitizeWorkspaceName(name string) string {
	s := strings.TrimSpace(name)
	s = safeNameRe.ReplaceAllString(s, "_")
	s = strings.Trim(s, "._-")
	if s == "" {
		return "general"
	}
	return s
}

func NewWorkspaceStorage(dataDir string) *WorkspaceStorage {
	ws := &WorkspaceStorage{dataDir: dataDir}
	SetGlobalStorage(ws)
	_ = os.MkdirAll(filepath.Join(dataDir, "workspaces"), 0755)
	ws.MigrateLegacyIfNeeded()
	return ws
}

// MigrateLegacyIfNeeded checks for data/storage.json and splits it into workspaces
func (ws *WorkspaceStorage) MigrateLegacyIfNeeded() {
	ws.mu.Lock()
	defer ws.mu.Unlock()

	legacyPath := filepath.Join(ws.dataDir, "storage.json")
	data, err := os.ReadFile(legacyPath)
	if err != nil {
		return // No legacy storage.json
	}

	var legacy struct {
		Conversations []map[string]any `json:"conversations"`
		Messages      []map[string]any `json:"messages"`
		Groups        []any            `json:"groups"`
		Settings      any              `json:"settings"`
	}

	if err := json.Unmarshal(data, &legacy); err != nil {
		log.Printf("[Migration] Could not parse legacy storage.json: %v", err)
		return
	}

	log.Printf("[Migration] Starting migration of legacy storage.json (%d convs, %d msgs)...",
		len(legacy.Conversations), len(legacy.Messages))

	// 1. Save settings
	if legacy.Settings != nil {
		_ = ws.saveSettingsLocked(legacy.Settings)
	}

	// 2. Save groups
	if legacy.Groups != nil {
		_ = ws.saveGroupsLocked(legacy.Groups)
	}

	// 3. Map messages by convId
	msgsByConv := make(map[string][]map[string]any)
	for _, msg := range legacy.Messages {
		if convID, ok := msg["convId"].(string); ok && convID != "" {
			msgsByConv[convID] = append(msgsByConv[convID], msg)
		}
	}

	// 4. Save each conversation in its workspace (pruning if > 2MB)
	for _, conv := range legacy.Conversations {
		convID, _ := conv["id"].(string)
		if convID == "" {
			continue
		}
		msgs := msgsByConv[convID]
		if msgs == nil {
			msgs = []map[string]any{}
		}
		_ = ws.saveConversationLocked(conv, msgs)
	}

	// 5. Rename legacy storage.json to storage.json.bak
	bakPath := filepath.Join(ws.dataDir, "storage.json.bak")
	_ = os.Rename(legacyPath, bakPath)
	log.Printf("[Migration] Migration completed successfully! Backed up to %s", bakPath)
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	_ = os.Chmod(tmpName, perm)
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

func (ws *WorkspaceStorage) resolveWorkspaceDir(conv map[string]any) (string, string) {
	var wsName string
	var rootPath string

	if cwd, ok := conv["cwd"].(string); ok && strings.TrimSpace(cwd) != "" {
		cleanCwd := filepath.Clean(strings.TrimSpace(cwd))
		rootPath = cleanCwd
		base := filepath.Base(cleanCwd)
		if base == "." || base == "/" || base == "\\" {
			wsName = "root"
		} else {
			wsName = sanitizeWorkspaceName(base)
		}
	} else if groupName, ok := conv["groupName"].(string); ok && strings.TrimSpace(groupName) != "" {
		wsName = sanitizeWorkspaceName(groupName)
	} else {
		wsName = "general"
	}

	wsDir := filepath.Join(ws.dataDir, "workspaces", wsName)
	_ = os.MkdirAll(filepath.Join(wsDir, "conversations"), 0755)

	manifestPath := filepath.Join(wsDir, "workspace.json")
	if rootPath == "" {
		if existingBytes, err := os.ReadFile(manifestPath); err == nil {
			var existing WorkspaceManifest
			if json.Unmarshal(existingBytes, &existing) == nil && existing.RootPath != "" {
				rootPath = existing.RootPath
			}
		}
	}
	manifest := WorkspaceManifest{
		ID:        wsName,
		Name:      wsName,
		RootPath:  rootPath,
		UpdatedAt: time.Now().UnixMilli(),
	}
	if mData, err := json.MarshalIndent(manifest, "", "  "); err == nil {
		_ = writeFileAtomic(manifestPath, mData, 0644)
	}

	return wsDir, wsName
}

func sanitizeConversationID(convID string) (string, error) {
	id := strings.TrimSpace(convID)
	if id == "" || id == "." || id == ".." || strings.Contains(id, "..") || strings.ContainsAny(id, `/\`) {
		return "", fmt.Errorf("invalid conversation id")
	}
	for _, r := range id {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.') {
			return "", fmt.Errorf("invalid conversation id")
		}
	}
	return id, nil
}

func (ws *WorkspaceStorage) saveConversationLocked(conv map[string]any, messages []map[string]any) error {
	rawID, ok := conv["id"].(string)
	if !ok || rawID == "" {
		return fmt.Errorf("conversation missing id")
	}
	convID, err := sanitizeConversationID(rawID)
	if err != nil {
		return err
	}

	wsDir, wsName := ws.resolveWorkspaceDir(conv)

	// Clean up old file if it moved from a different workspace
	ws.deleteConversationIfExistsLocked(convID, wsDir)

	// Auto-distill any lessons from compaction or messages into the workspace experience library (Harness^2)
	ws.distillLessonsFromMessagesLocked(wsName, messages)

	convFile := ConversationFile{
		Conversation: conv,
		Messages:     messages,
	}

	filePath := filepath.Join(wsDir, "conversations", convID+".json")
	data, err := json.MarshalIndent(convFile, "", "  ")
	if err != nil {
		return err
	}

	return writeFileAtomic(filePath, data, 0644)
}

func (ws *WorkspaceStorage) removeWorkspaceDirIfEmptyLocked(wDir string) {
	workspacesDir := filepath.Clean(filepath.Join(ws.dataDir, "workspaces"))
	cleanDir := filepath.Clean(wDir)
	if cleanDir == workspacesDir || !strings.HasPrefix(strings.ToLower(cleanDir), strings.ToLower(workspacesDir+string(filepath.Separator))) {
		return
	}
	convDir := filepath.Join(cleanDir, "conversations")
	entries, err := os.ReadDir(convDir)
	if err != nil {
		if !os.IsNotExist(err) {
			return
		}
	} else {
		for _, e := range entries {
			if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") {
				return
			}
		}
	}
	_ = os.RemoveAll(cleanDir)
}

func (ws *WorkspaceStorage) deleteConversationIfExistsLocked(convID string, exceptDir string) {
	safeID, err := sanitizeConversationID(convID)
	if err != nil {
		return
	}
	workspacesDir := filepath.Join(ws.dataDir, "workspaces")
	entries, err := os.ReadDir(workspacesDir)
	if err != nil {
		return
	}

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		wDir := filepath.Join(workspacesDir, entry.Name())
		if exceptDir != "" && strings.EqualFold(filepath.Clean(wDir), filepath.Clean(exceptDir)) {
			continue
		}
		candidate := filepath.Join(wDir, "conversations", safeID+".json")
		if _, err := os.Stat(candidate); err == nil {
			if remErr := os.Remove(candidate); remErr == nil {
				ws.removeWorkspaceDirIfEmptyLocked(wDir)
			}
		}
	}
}

func (ws *WorkspaceStorage) SaveConversation(conv map[string]any, messages []map[string]any) error {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	return ws.saveConversationLocked(conv, messages)
}

func (ws *WorkspaceStorage) DeleteConversation(convID string) error {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	ws.deleteConversationIfExistsLocked(convID, "")
	return nil
}

// ExperienceEntry represents a durable transferable lesson modeled after Google's Harness^2 framework
type ExperienceEntry struct {
	ID         string `json:"id"`
	Cue        string `json:"cue"`                  // The situation pattern where this applies
	Lesson     string `json:"lesson"`               // The actionable operation or directive
	Evidence   string `json:"evidence,omitempty"`   // Why this was learned or what contrast proved it
	Confidence string `json:"confidence,omitempty"` // high | medium | low
	Category   string `json:"category,omitempty"`   // environment | tool | codebase | workflow
	CreatedAt  int64  `json:"createdAt"`
}

var (
	globalStorage   *WorkspaceStorage
	globalStorageMu sync.RWMutex
)

func SetGlobalStorage(ws *WorkspaceStorage) {
	globalStorageMu.Lock()
	defer globalStorageMu.Unlock()
	globalStorage = ws
}

func GetGlobalStorage() *WorkspaceStorage {
	globalStorageMu.RLock()
	defer globalStorageMu.RUnlock()
	return globalStorage
}

func (ws *WorkspaceStorage) ResolveWorkspaceNameForCwd(cwd string) string {
	if cwd == "" {
		return "general"
	}
	cleanCwd := filepath.Clean(strings.TrimSpace(cwd))
	base := filepath.Base(cleanCwd)
	if base == "." || base == "/" || base == "\\" {
		return "root"
	}
	return sanitizeWorkspaceName(base)
}

func getDefaultExperiences() []ExperienceEntry {
	return []ExperienceEntry{
		{
			ID:         "default_env_bash",
			Cue:        "When executing shell terminal commands on Windows host",
			Lesson:     "The shell runs Git Bash (bash.exe). Use standard POSIX commands (ls, rm -rf, cp, mv, grep) and forward slashes (/) for all file paths. Do not use Windows CMD builtins like 'del', 'dir', 'cls', or 'type'.",
			Evidence:   "Windows host running in sandboxed Git Bash environment.",
			Confidence: "high",
			Category:   "environment",
			CreatedAt:  time.Now().UnixMilli(),
		},
		{
			ID:         "default_tool_edit",
			Cue:        "When modifying existing source code files",
			Lesson:     "Always inspect lines around the target area first with read_file(start_line, end_line) right before calling edit_file. In edit_file, apply only 1-2 small focused edits per call (avoid 5+ batched edits). NEVER use write_file to overwrite an existing file when modifying code—always use edit_file.",
			Evidence:   "Rewriting whole files wastes thousands of tokens, causes timeout/slowness on local models, and risks wiping unrelated working code.",
			Confidence: "high",
			Category:   "tool",
			CreatedAt:  time.Now().UnixMilli(),
		},
		{
			ID:         "default_debug_reproduce",
			Cue:        "When starting a bug fix or debugging a failure",
			Lesson:     "Reproduce the failure first with a concrete command or failing test before editing code. Never guess a fix without observing the actual error, stack trace, or failing assertion.",
			Evidence:   "Prevents false-confidence passes and premature edits based on assumptions.",
			Confidence: "high",
			Category:   "debugging",
			CreatedAt:  time.Now().UnixMilli(),
		},
		{
			ID:         "default_debug_root_cause",
			Cue:        "When diagnosing why code fails or behaves unexpectedly",
			Lesson:     "Read the relevant caller, callee, and sibling implementations (grep_search + read_file) to find the root cause. Do not patch symptoms, silence errors, or add blind type casts.",
			Evidence:   "Inspecting sibling methods and callers prevents interface panics and incomplete fixes.",
			Confidence: "high",
			Category:   "debugging",
			CreatedAt:  time.Now().UnixMilli(),
		},
		{
			ID:         "default_debug_minimal_fix",
			Cue:        "When applying a fix and checking for side effects",
			Lesson:     "Make the smallest targeted edit via edit_file, check callers, mocks, and boundary/negative cases (nil, empty, missing keys), and re-read edited lines if unsure.",
			Evidence:   "Keeps diffs minimal and prevents mock/caller mismatches and edge-case regressions.",
			Confidence: "high",
			Category:   "debugging",
			CreatedAt:  time.Now().UnixMilli(),
		},
		{
			ID:         "default_debug_verify_clean",
			Cue:        "Before concluding a debugging task",
			Lesson:     "Re-run both your reproduction check and the existing test suite to confirm zero regressions, and remove any temporary debug files you created.",
			Evidence:   "Ensures the reported bug is truly fixed and the repository stays clean.",
			Confidence: "high",
			Category:   "debugging",
			CreatedAt:  time.Now().UnixMilli(),
		},
	}
}

func (ws *WorkspaceStorage) GetExperiences(wsName string) ([]ExperienceEntry, error) {
	ws.mu.RLock()
	defer ws.mu.RUnlock()
	return ws.getExperiencesLocked(wsName)
}

func (ws *WorkspaceStorage) getExperiencesLocked(wsName string) ([]ExperienceEntry, error) {
	wsName = sanitizeWorkspaceName(wsName)
	expPath := filepath.Join(ws.dataDir, "workspaces", wsName, "experience.json")
	data, err := os.ReadFile(expPath)
	if err != nil {
		if os.IsNotExist(err) {
			defaults := getDefaultExperiences()
			return defaults, nil
		}
		return nil, err
	}
	var exps []ExperienceEntry
	if err := json.Unmarshal(data, &exps); err != nil {
		return nil, err
	}
	return exps, nil
}

func parseLessonString(line string) *ExperienceEntry {
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(strings.ToUpper(trimmed), "LESSON:") {
		return nil
	}
	body := strings.TrimSpace(trimmed[7:])
	if body == "" {
		return nil
	}

	// Format A: [cue: ...] -> [lesson: ...] (optional: (evidence: ...))
	if strings.Contains(body, "[cue:") && strings.Contains(body, "[lesson:") {
		cueIdx := strings.Index(body, "[cue:")
		lessonIdx := strings.Index(body, "[lesson:")
		cueEnd := strings.Index(body[cueIdx:], "]")
		if cueEnd != -1 && lessonIdx > cueIdx {
			cue := strings.TrimSpace(body[cueIdx+5 : cueIdx+cueEnd])
			lessonEnd := strings.Index(body[lessonIdx:], "]")
			if lessonEnd != -1 {
				lesson := strings.TrimSpace(body[lessonIdx+8 : lessonIdx+lessonEnd])
				var evidence string
				if evIdx := strings.Index(body, "(evidence:"); evIdx != -1 {
					if evEnd := strings.Index(body[evIdx:], ")"); evEnd != -1 {
						evidence = strings.TrimSpace(body[evIdx+10 : evIdx+evEnd])
					}
				}
				if cue != "" && lesson != "" {
					return &ExperienceEntry{
						Cue:        cue,
						Lesson:     lesson,
						Evidence:   evidence,
						Category:   "distilled",
						Confidence: "medium",
						CreatedAt:  time.Now().UnixMilli(),
					}
				}
			}
		}
	}

	// Format B: <cue> -> <lesson>
	if parts := strings.SplitN(body, "->", 2); len(parts) == 2 {
		c := strings.Trim(strings.TrimSpace(parts[0]), "[]")
		l := strings.Trim(strings.TrimSpace(parts[1]), "[]")
		if c != "" && l != "" {
			return &ExperienceEntry{
				Cue:        c,
				Lesson:     l,
				Category:   "distilled",
				Confidence: "medium",
				CreatedAt:  time.Now().UnixMilli(),
			}
		}
	}

	// Format C: Plain LESSON: <rule>
	return &ExperienceEntry{
		Cue:        "General task execution in this workspace",
		Lesson:     body,
		Category:   "distilled",
		Confidence: "low",
		CreatedAt:  time.Now().UnixMilli(),
	}
}

func (ws *WorkspaceStorage) distillLessonsFromMessagesLocked(wsName string, messages []map[string]any) {
	if wsName == "" {
		wsName = "general"
	}
	for _, m := range messages {
		content, ok := m["content"].(string)
		if !ok || content == "" {
			continue
		}
		lines := strings.Split(content, "\n")
		for _, line := range lines {
			if exp := parseLessonString(line); exp != nil {
				_ = ws.saveExperienceLocked(wsName, *exp)
			}
		}
	}
}

func (ws *WorkspaceStorage) saveExperienceLocked(wsName string, exp ExperienceEntry) error {
	wsName = sanitizeWorkspaceName(wsName)
	wsDir := filepath.Join(ws.dataDir, "workspaces", wsName)
	_ = os.MkdirAll(wsDir, 0755)

	exps, _ := ws.getExperiencesLocked(wsName)
	if exp.ID == "" {
		exp.ID = fmt.Sprintf("exp_%d", time.Now().UnixNano())
	}
	if exp.CreatedAt == 0 {
		exp.CreatedAt = time.Now().UnixMilli()
	}
	if exp.Confidence == "" {
		exp.Confidence = "high"
	}

	found := false
	for i, e := range exps {
		if e.ID == exp.ID || (strings.EqualFold(e.Cue, exp.Cue) && strings.EqualFold(e.Lesson, exp.Lesson)) {
			exps[i] = exp
			found = true
			break
		}
	}
	if !found {
		exps = append(exps, exp)
	}

	data, err := json.MarshalIndent(exps, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(wsDir, "experience.json"), data, 0644)
}

func (ws *WorkspaceStorage) SaveExperience(wsName string, exp ExperienceEntry) error {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	return ws.saveExperienceLocked(wsName, exp)
}

func (ws *WorkspaceStorage) DeleteExperience(wsName string, id string) error {
	ws.mu.Lock()
	defer ws.mu.Unlock()

	wsName = sanitizeWorkspaceName(wsName)
	exps, err := ws.getExperiencesLocked(wsName)
	if err != nil {
		return err
	}

	filtered := make([]ExperienceEntry, 0, len(exps))
	for _, e := range exps {
		if e.ID != id {
			filtered = append(filtered, e)
		}
	}

	wsDir := filepath.Join(ws.dataDir, "workspaces", wsName)
	data, err := json.MarshalIndent(filtered, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(wsDir, "experience.json"), data, 0644)
}

const (
	// Harness Guardrails: Cap injected prompt experience budget (Harness^2 always_on_max)
	MaxHarnessPromptChars   = 1800
	MaxHarnessPromptLessons = 5
)

var pinnedExperienceIDs = map[string]bool{
	"default_env_bash":  true,
	"default_tool_edit": true,
}

var experienceStopwords = map[string]bool{
	"the": true, "and": true, "for": true, "with": true, "when": true,
	"that": true, "this": true, "from": true, "into": true, "your": true,
	"have": true, "does": true, "what": true, "why": true, "how": true,
	"can": true, "not": true, "are": true, "but": true, "all": true,
	"was": true, "were": true, "will": true, "would": true, "could": true,
	"should": true, "about": true, "there": true, "their": true, "then": true,
}

func tokenizeForRelevance(s string) map[string]bool {
	tokens := make(map[string]bool)
	var cur strings.Builder
	flush := func() {
		if cur.Len() >= 3 {
			tok := cur.String()
			if !experienceStopwords[tok] {
				tokens[tok] = true
			}
		}
		cur.Reset()
	}
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' {
			cur.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	return tokens
}

func FormatExperiencesForPrompt(exps []ExperienceEntry) string {
	return FormatExperiencesForPromptWithQuery(exps, "")
}

func FormatExperiencesForPromptWithQuery(exps []ExperienceEntry, query string) string {
	if len(exps) == 0 {
		return ""
	}

	queryTokens := tokenizeForRelevance(query)

	type scoredExp struct {
		exp    ExperienceEntry
		pinned bool
		score  int
	}
	scored := make([]scoredExp, 0, len(exps))
	for _, e := range exps {
		s := 10
		switch strings.ToLower(e.Confidence) {
		case "high":
			s = 30
		case "medium":
			s = 20
		case "low":
			s = 10
		}
		if len(queryTokens) > 0 {
			entryTokens := tokenizeForRelevance(e.Cue + " " + e.Lesson + " " + e.Category)
			hits := 0
			for qt := range queryTokens {
				if entryTokens[qt] {
					hits++
				}
			}
			if hits > 4 {
				hits = 4
			}
			s += hits * 15
		}
		scored = append(scored, scoredExp{
			exp:    e,
			pinned: pinnedExperienceIDs[e.ID],
			score:  s,
		})
	}
	sort.SliceStable(scored, func(i, j int) bool {
		if scored[i].pinned != scored[j].pinned {
			return scored[i].pinned
		}
		if scored[i].score != scored[j].score {
			return scored[i].score > scored[j].score
		}
		return scored[i].exp.CreatedAt > scored[j].exp.CreatedAt
	})

	var sb strings.Builder
	sb.WriteString("\n\n### [Active Workspace Harness & Transferable Lessons]\n")
	sb.WriteString("Apply these durable lessons learned from prior executions in this workspace:\n")

	count := 0
	for _, item := range scored {
		if count >= MaxHarnessPromptLessons {
			break
		}
		entryStr := fmt.Sprintf("%d. **When: %s**\n   - **Rule:** %s\n", count+1, item.exp.Cue, item.exp.Lesson)
		if sb.Len()+len(entryStr) > MaxHarnessPromptChars && count > 0 {
			break
		}
		sb.WriteString(entryStr)
		count++
	}

	return sb.String()
}


func (ws *WorkspaceStorage) GetConversation(convID string) (*ConversationFile, error) {
	safeID, err := sanitizeConversationID(convID)
	if err != nil {
		return nil, err
	}
	convID = safeID
	ws.mu.RLock()
	defer ws.mu.RUnlock()

	workspacesDir := filepath.Join(ws.dataDir, "workspaces")
	entries, err := os.ReadDir(workspacesDir)
	if err != nil {
		return nil, err
	}

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		candidate := filepath.Join(workspacesDir, entry.Name(), "conversations", convID+".json")
		if data, err := os.ReadFile(candidate); err == nil {
			var cf ConversationFile
			if err := json.Unmarshal(data, &cf); err == nil {
				return &cf, nil
			}
		}
	}
	return nil, os.ErrNotExist
}

func (ws *WorkspaceStorage) saveSettingsLocked(settings any) error {
	// Preserve existing apiKey and serverUrl if incoming settings omits them
	if existingData, err := os.ReadFile(filepath.Join(ws.dataDir, "settings.json")); err == nil {
		var existing map[string]any
		if err := json.Unmarshal(existingData, &existing); err == nil {
			if exCfg, ok := existing["config"].(map[string]any); ok {
				if inMap, ok := settings.(map[string]any); ok {
					if inCfg, ok := inMap["config"].(map[string]any); ok {
						for _, field := range []string{"apiKey", "serverUrl"} {
							if exVal, ok := exCfg[field].(string); ok && strings.TrimSpace(exVal) != "" {
								if inVal, ok := inCfg[field].(string); !ok || strings.TrimSpace(inVal) == "" {
									inCfg[field] = exVal
								}
							}
						}
					}
				}
			}
		}
	}
	data, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(ws.dataDir, "settings.json"), data, 0644)
}

func (ws *WorkspaceStorage) getSettingsLocked() (any, error) {
	data, err := os.ReadFile(filepath.Join(ws.dataDir, "settings.json"))
	if err != nil {
		return map[string]any{}, nil
	}
	var s any
	if err := json.Unmarshal(data, &s); err != nil {
		return map[string]any{}, nil
	}
	return s, nil
}

func (ws *WorkspaceStorage) GetSettings() (any, error) {
	ws.mu.RLock()
	defer ws.mu.RUnlock()
	return ws.getSettingsLocked()
}

func (ws *WorkspaceStorage) updateSettingConfigField(key, value string) error {
	ws.mu.Lock()
	defer ws.mu.Unlock()

	st, err := ws.getSettingsLocked()
	if err != nil {
		st = map[string]any{"config": map[string]any{}}
	}
	stMap, ok := st.(map[string]any)
	if !ok {
		stMap = map[string]any{"config": map[string]any{}}
	}
	cfg, ok := stMap["config"].(map[string]any)
	if !ok {
		cfg = map[string]any{}
		stMap["config"] = cfg
	}
	cfg[key] = strings.TrimSpace(value)
	data, err := json.MarshalIndent(stMap, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(ws.dataDir, "settings.json"), data, 0644)
}

func (ws *WorkspaceStorage) UpdateApiKey(apiKey string) error {
	return ws.updateSettingConfigField("apiKey", apiKey)
}

func (ws *WorkspaceStorage) UpdateServerUrl(serverUrl string) error {
	return ws.updateSettingConfigField("serverUrl", serverUrl)
}

func (ws *WorkspaceStorage) SaveSettings(settings any) error {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	return ws.saveSettingsLocked(settings)
}

func (ws *WorkspaceStorage) saveGroupsLocked(groups any) error {
	data, err := json.MarshalIndent(groups, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(ws.dataDir, "groups.json"), data, 0644)
}

func (ws *WorkspaceStorage) SaveGroups(groups any) error {
	ws.mu.Lock()
	defer ws.mu.Unlock()
	return ws.saveGroupsLocked(groups)
}

func (ws *WorkspaceStorage) GetGroups() ([]any, error) {
	ws.mu.RLock()
	defer ws.mu.RUnlock()

	data, err := os.ReadFile(filepath.Join(ws.dataDir, "groups.json"))
	if err != nil {
		return []any{}, nil
	}
	var g []any
	if err := json.Unmarshal(data, &g); err != nil {
		return []any{}, nil
	}
	return g, nil
}

// ExportAll aggregates all workspaces, conversations, messages, groups, and settings into one payload
func (ws *WorkspaceStorage) ExportAll() ([]byte, error) {
	ws.mu.RLock()
	defer ws.mu.RUnlock()

	type ExportPayload struct {
		Conversations []map[string]any `json:"conversations"`
		Messages      []map[string]any `json:"messages"`
		Groups        []any            `json:"groups"`
		Settings      any              `json:"settings"`
	}

	payload := ExportPayload{
		Conversations: make([]map[string]any, 0),
		Messages:      make([]map[string]any, 0),
		Groups:        make([]any, 0),
	}

	// 1. Settings
	if s, err := os.ReadFile(filepath.Join(ws.dataDir, "settings.json")); err == nil {
		var st any
		_ = json.Unmarshal(s, &st)
		payload.Settings = st
	}

	// 2. Groups
	if g, err := os.ReadFile(filepath.Join(ws.dataDir, "groups.json")); err == nil {
		var gr []any
		_ = json.Unmarshal(g, &gr)
		payload.Groups = gr
	}

	// 3. Scan workspaces
	workspacesDir := filepath.Join(ws.dataDir, "workspaces")
	wsEntries, _ := os.ReadDir(workspacesDir)
	for _, wsEntry := range wsEntries {
		if !wsEntry.IsDir() {
			continue
		}
		convDir := filepath.Join(workspacesDir, wsEntry.Name(), "conversations")
		cEntries, _ := os.ReadDir(convDir)
		for _, cEntry := range cEntries {
			if cEntry.IsDir() || !strings.HasSuffix(cEntry.Name(), ".json") {
				continue
			}
			fPath := filepath.Join(convDir, cEntry.Name())
			if data, err := os.ReadFile(fPath); err == nil {
				var cf ConversationFile
				if err := json.Unmarshal(data, &cf); err == nil {
					if cf.Conversation != nil {
						payload.Conversations = append(payload.Conversations, cf.Conversation)
					}
					if len(cf.Messages) > 0 {
						payload.Messages = append(payload.Messages, cf.Messages...)
					}
				}
			}
		}
	}

	return json.Marshal(payload)
}

// SyncAll splits an incoming full export payload and stores it cleanly on disk
func (ws *WorkspaceStorage) SyncAll(r io.Reader) error {
	body, err := io.ReadAll(r)
	if err != nil {
		return err
	}

	var payload struct {
		Conversations []map[string]any `json:"conversations"`
		Messages      []map[string]any `json:"messages"`
		Groups        []any            `json:"groups"`
		Settings      any              `json:"settings"`
	}

	if err := json.Unmarshal(body, &payload); err != nil {
		return fmt.Errorf("invalid json payload: %w", err)
	}

	ws.mu.Lock()
	defer ws.mu.Unlock()

	// 1. Save settings
	if payload.Settings != nil {
		if err := ws.saveSettingsLocked(payload.Settings); err != nil {
			return err
		}
	}

	// 2. Save groups
	if payload.Groups != nil {
		if err := ws.saveGroupsLocked(payload.Groups); err != nil {
			return err
		}
	}

	// 3. Group messages by convId
	msgsByConv := make(map[string][]map[string]any)
	for _, msg := range payload.Messages {
		if convID, ok := msg["convId"].(string); ok && convID != "" {
			msgsByConv[convID] = append(msgsByConv[convID], msg)
		}
	}

	// 4. Save each conversation (pruning if > 2MB)
	seenConvIDs := make(map[string]bool)
	var saveErrs []string
	for _, conv := range payload.Conversations {
		convID, _ := conv["id"].(string)
		if convID == "" {
			continue
		}
		safeID, err := sanitizeConversationID(convID)
		if err != nil {
			saveErrs = append(saveErrs, fmt.Sprintf("%s: %v", convID, err))
			continue
		}
		seenConvIDs[safeID] = true
		msgs := msgsByConv[convID]
		if msgs == nil {
			msgs = []map[string]any{}
		}
		if err := ws.saveConversationLocked(conv, msgs); err != nil {
			saveErrs = append(saveErrs, fmt.Sprintf("%s: %v", safeID, err))
		}
	}
	if len(saveErrs) > 0 {
		return fmt.Errorf("sync aborted before deletions; failed to save conversations: %s", strings.Join(saveErrs, "; "))
	}

	// 5. Delete conversations that were removed from Dexie
	workspacesDir := filepath.Join(ws.dataDir, "workspaces")
	if wsEntries, err := os.ReadDir(workspacesDir); err == nil {
		for _, wsEntry := range wsEntries {
			if !wsEntry.IsDir() {
				continue
			}
			convDir := filepath.Join(workspacesDir, wsEntry.Name(), "conversations")
			if cEntries, err := os.ReadDir(convDir); err == nil {
				for _, cEntry := range cEntries {
					if cEntry.IsDir() || !strings.HasSuffix(cEntry.Name(), ".json") {
						continue
					}
					id := strings.TrimSuffix(cEntry.Name(), ".json")
					if !seenConvIDs[id] {
						_ = os.Remove(filepath.Join(convDir, cEntry.Name()))
					}
				}
			}
			ws.removeWorkspaceDirIfEmptyLocked(filepath.Join(workspacesDir, wsEntry.Name()))
		}
	}

	return nil
}

