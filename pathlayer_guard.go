package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// GuardAction represents Pathlayer's graded intervention tiers from least to most disruptive.
type GuardAction int

const (
	ActionNone GuardAction = iota
	ActionWarn
	ActionSummarize
	ActionFallback
	ActionEscalate
	ActionStop
)

func (a GuardAction) String() string {
	switch a {
	case ActionWarn:
		return "WARN"
	case ActionSummarize:
		return "SUMMARIZE"
	case ActionFallback:
		return "FALLBACK"
	case ActionEscalate:
		return "ESCALATE"
	case ActionStop:
		return "STOP"
	default:
		return "NONE"
	}
}

// GuardSignal is the output of a single detector on the current event history.
type GuardSignal struct {
	Name       string
	Confidence float64
	Reason     string
}

// GuardToolEvent captures one observed tool execution in a session.
type GuardToolEvent struct {
	Tool      string
	Token     string
	ErrorText string
	Progress  bool
}

// GuardDecision is the final graded arbitration result for a tool call.
type GuardDecision struct {
	Action      GuardAction
	FusedScore  float64
	Dominant    string
	Reason      string
	Signals     []GuardSignal
	ShortCircuit bool
}

var (
	volatileKeys = map[string]bool{
		"ts": true, "timestamp": true, "time": true, "datetime": true,
		"created_at": true, "updated_at": true, "uuid": true, "id": true,
		"request_id": true, "trace_id": true, "span_id": true, "correlation_id": true,
		"session_id": true, "pid": true, "process_id": true, "cursor": true,
		"next_cursor": true, "prev_cursor": true, "page_token": true,
		"next_page_token": true, "continuation_token": true, "etag": true, "nonce": true,
	}
	volatileSuffixes = []string{"_at", "_uuid", "_ts", "_cursor", "_token"}
	uuidRegex        = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	isoDatetimeRegex = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(\.\d+)?(Z|[+-]\d{2}:?\d{2})?$`)
)

const volatileMask = "<volatile>"

func isVolatileKey(key string) bool {
	lower := strings.ToLower(key)
	if volatileKeys[lower] {
		return true
	}
	for _, sfx := range volatileSuffixes {
		if strings.HasSuffix(lower, sfx) {
			return true
		}
	}
	return false
}

func scrubVolatileValue(v any) any {
	switch val := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(val))
		for k, item := range val {
			if isVolatileKey(k) {
				out[k] = volatileMask
			} else {
				out[k] = scrubVolatileValue(item)
			}
		}
		return out
	case []any:
		out := make([]any, len(val))
		for i, item := range val {
			out[i] = scrubVolatileValue(item)
		}
		return out
	case string:
		trimmed := strings.TrimSpace(val)
		if uuidRegex.MatchString(trimmed) || isoDatetimeRegex.MatchString(trimmed) {
			return volatileMask
		}
		return trimmed
	default:
		return v
	}
}

// canonicalizeToolCall turns (toolName, params) into a deterministic action token,
// masking volatile keys/values so identical retries match reliably.
func canonicalizeToolCall(toolName string, params map[string]any) string {
	if len(params) == 0 {
		return toolName + ":{}"
	}
	scrubbed := scrubVolatileValue(params).(map[string]any)
	// json.Marshal sorts map keys deterministically in Go's encoding/json.
	encoded, err := json.Marshal(scrubbed)
	if err != nil {
		keys := make([]string, 0, len(scrubbed))
		for k := range scrubbed {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		return fmt.Sprintf("%s:%v", toolName, keys)
	}
	return toolName + ":" + string(encoded)
}

func clamp01(v float64) float64 {
	if math.IsNaN(v) {
		return 0.0
	}
	if v < 0.0 {
		return 0.0
	}
	if v > 1.0 {
		return 1.0
	}
	return v
}

func sigmoid(x, steepness float64) float64 {
	exp := -steepness * x
	if exp > 700.0 {
		exp = 700.0
	} else if exp < -700.0 {
		exp = -700.0
	}
	return 1.0 / (1.0 + math.Exp(exp))
}

// LoopDetector implements Pathlayer's LOOP-1 (exact trailing block repetition)
// and LOOP-2/LOOP-3 (overlapping n-gram coverage with sigmoid damping).
type LoopDetector struct {
	K                  int
	Window             int
	NgramSizes         []int
	NgramMinHits       int
	NgramMinCoverage   float64
	NgramMaxConfidence float64
	NgramSteepness     float64
}

func NewDefaultLoopDetector() *LoopDetector {
	return &LoopDetector{
		K:                  2,
		Window:             64,
		NgramSizes:         []int{2, 3, 4, 5},
		NgramMinHits:       3,
		NgramMinCoverage:   0.30,
		NgramMaxConfidence: 0.85,
		NgramSteepness:     3.0,
	}
}

func (d *LoopDetector) Evaluate(history []GuardToolEvent) GuardSignal {
	if len(history) == 0 {
		return GuardSignal{Name: "loop"}
	}
	start := 0
	if len(history) > d.Window {
		start = len(history) - d.Window
	}
	tokens := make([]string, len(history)-start)
	for i, ev := range history[start:] {
		tokens[i] = ev.Token
	}

	conf, reason := d.exactRepeatConfidence(tokens)
	if conf == 0.0 {
		conf, reason = d.ngramCoverageConfidence(tokens)
	}
	return GuardSignal{Name: "loop", Confidence: conf, Reason: reason}
}

func (d *LoopDetector) exactRepeatConfidence(tokens []string) (float64, string) {
	n := len(tokens)
	bestReps, bestPeriod := 1, 0
	for period := 1; period <= n/2; period++ {
		block := tokens[n-period:]
		reps := 1
		idx := n - period
		for idx-period >= 0 && slicesEqual(tokens[idx-period:idx], block) {
			reps++
			idx -= period
		}
		if reps > bestReps {
			bestReps = reps
			bestPeriod = period
		}
	}
	if bestReps < d.K {
		return 0.0, ""
	}
	conf := 1.0 - math.Pow(0.5, float64(bestReps-d.K+1))
	return conf, fmt.Sprintf("%dx repeat of %d-action block", bestReps, bestPeriod)
}

func (d *LoopDetector) ngramCoverageConfidence(tokens []string) (float64, string) {
	const ngramHitsFloor = 2
	n := len(tokens)
	bestCoverage := 0.0
	bestHits, bestSize, bestTotal := 0, 0, 0

	for _, size := range d.NgramSizes {
		if size > n || size < 2 {
			continue
		}
		counts := make(map[string]int)
		total := n - size + 1
		topHits := 0
		for i := 0; i < total; i++ {
			key := strings.Join(tokens[i:i+size], "\x00")
			counts[key]++
			if counts[key] > topHits {
				topHits = counts[key]
			}
		}
		if topHits < ngramHitsFloor {
			continue
		}
		coverage := float64(topHits) / float64(total)
		if coverage > bestCoverage {
			bestCoverage = coverage
			bestHits = topHits
			bestSize = size
			bestTotal = total
		}
	}

	if bestSize == 0 || bestCoverage < d.NgramMinCoverage {
		return 0.0, ""
	}
	hitsFactor := sigmoid(float64(bestHits-d.NgramMinHits), d.NgramSteepness)
	conf := math.Min(d.NgramMaxConfidence, bestCoverage*hitsFactor)
	reason := fmt.Sprintf("%d/%d overlapping %d-action windows are the same recurring pattern (%.0f%%)",
		bestHits, bestTotal, bestSize, bestCoverage*100)
	return conf, reason
}

func slicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// RetryDetector implements Pathlayer's RET-1 (identical failing retry streak)
// and RET-2 (trailing single-tool dominance with failures).
type RetryDetector struct {
	Threshold               int
	Window                  int
	DominanceMinCalls       int
	DominanceRatio          float64
	DominanceMaxConfidence  float64
	MinFailures             int
}

func NewDefaultRetryDetector() *RetryDetector {
	return &RetryDetector{
		Threshold:              3,
		Window:                 16,
		DominanceMinCalls:      5,
		DominanceRatio:         0.75,
		DominanceMaxConfidence: 0.85,
		MinFailures:            2,
	}
}

func (d *RetryDetector) Evaluate(history []GuardToolEvent) GuardSignal {
	if len(history) == 0 {
		return GuardSignal{Name: "retry"}
	}
	streakConf, streakReason := d.consecutiveFailureConfidence(history)
	domConf, domReason := d.toolDominanceConfidence(history)
	if streakConf >= domConf {
		return GuardSignal{Name: "retry", Confidence: streakConf, Reason: streakReason}
	}
	return GuardSignal{Name: "retry", Confidence: domConf, Reason: domReason}
}

func (d *RetryDetector) consecutiveFailureConfidence(history []GuardToolEvent) (float64, string) {
	last := history[len(history)-1]
	if last.ErrorText == "" {
		return 0.0, ""
	}
	reps := 1
	for i := len(history) - 2; i >= 0; i-- {
		ev := history[i]
		if ev.Token == last.Token && ev.ErrorText == last.ErrorText {
			reps++
		} else {
			break
		}
	}
	if reps < 2 {
		return 0.0, ""
	}
	conf := math.Min(1.0, float64(reps-1)/float64(d.Threshold-1))
	return conf, fmt.Sprintf("%dx identical failure of %q (%s)", reps, last.Tool, truncateForGuard(last.ErrorText, 80))
}

func (d *RetryDetector) toolDominanceConfidence(history []GuardToolEvent) (float64, string) {
	start := 0
	if len(history) > d.Window {
		start = len(history) - d.Window
	}
	win := history[start:]
	if len(win) < d.DominanceMinCalls {
		return 0.0, ""
	}

	tool := win[len(win)-1].Tool
	count := 0
	for i := len(win) - 1; i >= 0; i-- {
		if win[i].Tool != tool {
			break
		}
		count++
	}
	if count < d.DominanceMinCalls || float64(count)/float64(len(win)) < d.DominanceRatio {
		return 0.0, ""
	}

	failures := 0
	for _, ev := range win[len(win)-count:] {
		if ev.ErrorText != "" {
			failures++
		}
	}
	if failures < d.MinFailures {
		return 0.0, ""
	}

	return d.DominanceMaxConfidence, fmt.Sprintf("%q dominates the last %d calls (%d failed)", tool, count, failures)
}

// NoProgressDetector tracks consecutive non-progressing steps (CUSUM-style patience)
// and resets whenever a state-advancing action (edit, write, todo, passing test/build) occurs.
type NoProgressDetector struct {
	Patience int
}

func NewDefaultNoProgressDetector() *NoProgressDetector {
	return &NoProgressDetector{Patience: 10}
}

func (d *NoProgressDetector) Evaluate(history []GuardToolEvent) GuardSignal {
	if len(history) == 0 {
		return GuardSignal{Name: "no_progress"}
	}
	stall := 0
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].Progress {
			break
		}
		stall++
	}
	if stall < d.Patience/2 {
		return GuardSignal{Name: "no_progress"}
	}
	conf := math.Min(1.0, float64(stall-d.Patience/2+1)/float64(d.Patience-d.Patience/2+1))
	return GuardSignal{
		Name:       "no_progress",
		Confidence: conf,
		Reason:     fmt.Sprintf("%d consecutive steps without file edits or passing verification", stall),
	}
}

// GuardPolicy implements Pathlayer's ARB-1 (weighted noisy-OR fusion),
// ARB-3 (graded ladder + hysteresis), and LOOP-2 suppression.
type GuardPolicy struct {
	StopThreshold   float64
	TierThresholds  map[GuardAction]float64
	Weights         map[string]float64
	EscalateTicks   int
	DeescalateTicks int
}

func NewDefaultGuardPolicy() *GuardPolicy {
	return &GuardPolicy{
		StopThreshold: 0.92,
		TierThresholds: map[GuardAction]float64{
			ActionWarn:      0.45,
			ActionSummarize: 0.65,
			ActionFallback:  0.80,
		},
		Weights: map[string]float64{
			"loop":        1.0,
			"retry":       1.0,
			"no_progress": 0.9,
		},
		EscalateTicks:   1,
		DeescalateTicks: 2,
	}
}

// HysteresisState tracks consecutive ticks for anti-flapping tier transitions.
type HysteresisState struct {
	CommittedAction GuardAction
	PendingAction   GuardAction
	PendingTicks    int
}

func (p *GuardPolicy) Fuse(signals []GuardSignal, suppressLoop bool) (float64, string, string) {
	survival := 1.0
	bestContrib := 0.0
	dominant := ""
	reason := ""

	for _, sig := range signals {
		if suppressLoop && sig.Name == "loop" {
			continue
		}
		w := 1.0
		if customW, ok := p.Weights[sig.Name]; ok {
			w = customW
		}
		c := clamp01(sig.Confidence)
		contrib := clamp01(w * c)
		survival *= (1.0 - contrib)
		if contrib > bestContrib {
			bestContrib = contrib
			dominant = sig.Name
			reason = sig.Reason
		}
	}
	return clamp01(1.0 - survival), dominant, reason
}

func (p *GuardPolicy) TargetTier(fused float64) GuardAction {
	if fused >= p.StopThreshold {
		return ActionStop
	}
	order := []GuardAction{ActionEscalate, ActionFallback, ActionSummarize, ActionWarn}
	for _, tier := range order {
		if thresh, ok := p.TierThresholds[tier]; ok && fused >= thresh {
			return tier
		}
	}
	return ActionNone
}

func (p *GuardPolicy) Step(state *HysteresisState, signals []GuardSignal, suppressLoop bool) GuardDecision {
	fused, dominant, reason := p.Fuse(signals, suppressLoop)
	target := p.TargetTier(fused)

	if target == state.CommittedAction {
		state.PendingAction = ActionNone
		state.PendingTicks = 0
	} else {
		needed := p.DeescalateTicks
		if target > state.CommittedAction {
			needed = p.EscalateTicks
		}
		if needed < 1 {
			needed = 1
		}
		if target == state.PendingAction {
			state.PendingTicks++
		} else {
			state.PendingAction = target
			state.PendingTicks = 1
		}
		if state.PendingTicks >= needed {
			state.CommittedAction = target
			state.PendingAction = ActionNone
			state.PendingTicks = 0
		}
	}

	return GuardDecision{
		Action:     state.CommittedAction,
		FusedScore: fused,
		Dominant:   dominant,
		Reason:     reason,
		Signals:    signals,
	}
}

type guardSession struct {
	history        []GuardToolEvent
	hysteresis     HysteresisState
	cachedFailures map[string]string
	blockedTokens  map[string]int
	blockedAt      map[string]int64
	loopBlocked    map[string]bool
}

type PathlayerGuardManager struct {
	mu         sync.Mutex
	sessions   map[string]*guardSession
	loop       *LoopDetector
	retry      *RetryDetector
	noProgress *NoProgressDetector
	policy     *GuardPolicy
	enabled    bool
}

type GuardConfig struct {
	Enabled            *bool    `json:"enabled"`
	StopThreshold      *float64 `json:"stopThreshold"`
	WarnThreshold      *float64 `json:"warnThreshold"`
	SummarizeThreshold *float64 `json:"summarizeThreshold"`
	FallbackThreshold  *float64 `json:"fallbackThreshold"`
	LoopRepeatK        *int     `json:"loopRepeatK"`
	LoopWindow         *int     `json:"loopWindow"`
	LoopMinCoverage    *float64 `json:"loopMinCoverage"`
	RetryThreshold     *int     `json:"retryThreshold"`
	RetryWindow        *int     `json:"retryWindow"`
	NoProgressPatience *int     `json:"noProgressPatience"`
}

func (c GuardConfig) EnabledActive() bool {
	if c.Enabled == nil {
		return true
	}
	return *c.Enabled
}

var globalPathlayerGuard = NewPathlayerGuardManager()

func NewPathlayerGuardManager() *PathlayerGuardManager {
	return &PathlayerGuardManager{
		sessions:   make(map[string]*guardSession),
		loop:       NewDefaultLoopDetector(),
		retry:      NewDefaultRetryDetector(),
		noProgress: NewDefaultNoProgressDetector(),
		policy:     NewDefaultGuardPolicy(),
		enabled:    true,
	}
}

func (m *PathlayerGuardManager) ApplyConfig(cfg GuardConfig) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if cfg.Enabled != nil {
		m.enabled = *cfg.Enabled
	}
	if cfg.LoopRepeatK != nil && *cfg.LoopRepeatK >= 1 {
		m.loop.K = *cfg.LoopRepeatK
	}
	if cfg.LoopWindow != nil && *cfg.LoopWindow >= 1 {
		m.loop.Window = *cfg.LoopWindow
	}
	if cfg.LoopMinCoverage != nil && *cfg.LoopMinCoverage > 0 && *cfg.LoopMinCoverage <= 1 {
		m.loop.NgramMinCoverage = *cfg.LoopMinCoverage
	}
	if cfg.RetryThreshold != nil && *cfg.RetryThreshold >= 2 {
		m.retry.Threshold = *cfg.RetryThreshold
	}
	if cfg.RetryWindow != nil && *cfg.RetryWindow >= 1 {
		m.retry.Window = *cfg.RetryWindow
	}
	if cfg.NoProgressPatience != nil && *cfg.NoProgressPatience >= 2 {
		m.noProgress.Patience = *cfg.NoProgressPatience
	}
	if cfg.StopThreshold != nil && *cfg.StopThreshold > 0 && *cfg.StopThreshold <= 1 {
		m.policy.StopThreshold = *cfg.StopThreshold
	}
	if cfg.WarnThreshold != nil && *cfg.WarnThreshold > 0 && *cfg.WarnThreshold <= 1 {
		m.policy.TierThresholds[ActionWarn] = *cfg.WarnThreshold
	}
	if cfg.SummarizeThreshold != nil && *cfg.SummarizeThreshold > 0 && *cfg.SummarizeThreshold <= 1 {
		m.policy.TierThresholds[ActionSummarize] = *cfg.SummarizeThreshold
	}
	if cfg.FallbackThreshold != nil && *cfg.FallbackThreshold > 0 && *cfg.FallbackThreshold <= 1 {
		m.policy.TierThresholds[ActionFallback] = *cfg.FallbackThreshold
	}
}

func (m *PathlayerGuardManager) Enabled() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.enabled
}

func (m *PathlayerGuardManager) getOrCreateLocked(sessionKey string) *guardSession {
	if sessionKey == "" {
		sessionKey = "default"
	}
	sess, ok := m.sessions[sessionKey]
	if !ok {
		sess = &guardSession{
			cachedFailures: make(map[string]string),
			blockedTokens:  make(map[string]int),
			blockedAt:      make(map[string]int64),
			loopBlocked:    make(map[string]bool),
		}
		m.sessions[sessionKey] = sess
	}
	return sess
}

// ResetSession clears accumulated loop/retry state for one session key.
func (m *PathlayerGuardManager) ResetSession(sessionKey string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if sessionKey == "" {
		sessionKey = "default"
	}
	delete(m.sessions, sessionKey)
}

// ResetAllSessions clears every session's detector state and short-circuit blacklist.
// Called when a new user prompt starts, so stale loop/retry state and blacklisted
// calls never leak across tasks (tool sessions are keyed by workspace cwd, not "default").
func (m *PathlayerGuardManager) ResetAllSessions() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sessions = make(map[string]*guardSession)
}

// guardBlocklistTTL bounds how long a short-circuit blacklist entry stays in effect.
// After expiry the call may execute again (the underlying issue may have been fixed by
// other tool calls in between); a fresh failure re-blocks it with a new timestamp.
const guardBlocklistTTL = 2 * time.Minute

// CheckShortCircuit returns a cached failure + guard notice if this exact failing call
// already reached FALLBACK or STOP and should not be re-executed.
func (m *PathlayerGuardManager) CheckShortCircuit(sessionKey, toolName string, params map[string]any) (string, GuardAction, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.enabled {
		return "", ActionNone, false
	}
	sess := m.getOrCreateLocked(sessionKey)
	token := canonicalizeToolCall(toolName, params)
	count := sess.blockedTokens[token]
	if count == 0 {
		return "", ActionNone, false
	}
	if time.Now().Unix()-sess.blockedAt[token] > int64(guardBlocklistTTL.Seconds()) {
		delete(sess.blockedTokens, token)
		delete(sess.blockedAt, token)
		delete(sess.cachedFailures, token)
		delete(sess.loopBlocked, token)
		return "", ActionNone, false
	}
	cachedErr := sess.cachedFailures[token]
	kind := "failing"
	if sess.loopBlocked[token] {
		kind = "identical"
	}
	if count >= 2 {
		return fmt.Sprintf("%s\n\n[Pathlayer Guard: STOP] Blocked repeated %s call (%s). Stop retrying this action and summarize what succeeded, what failed, and what needs user input.", cachedErr, kind, truncateForGuard(token, 80)), ActionStop, true
	}
	sess.blockedTokens[token] = count + 1
	return fmt.Sprintf("%s\n\n[Pathlayer Guard: FALLBACK] Short-circuited repeated %s call (%s) without re-executing. Inspect the error or files and choose a different approach.", cachedErr, kind, truncateForGuard(token, 80)), ActionFallback, true
}

// ObserveAndDecide records the completed tool call and returns Pathlayer's graded decision.
func (m *PathlayerGuardManager) ObserveAndDecide(sessionKey, toolName string, params map[string]any, errorText, outputText string) GuardDecision {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.enabled {
		return GuardDecision{Action: ActionNone}
	}
	sess := m.getOrCreateLocked(sessionKey)
	token := canonicalizeToolCall(toolName, params)

	isProgress := classifyToolProgress(toolName, errorText, outputText)
	ev := GuardToolEvent{
		Tool:      toolName,
		Token:     token,
		ErrorText: strings.TrimSpace(errorText),
		Progress:  isProgress,
	}
	sess.history = append(sess.history, ev)
	if len(sess.history) > 128 {
		sess.history = sess.history[len(sess.history)-128:]
	}

	signals := []GuardSignal{
		m.loop.Evaluate(sess.history),
		m.retry.Evaluate(sess.history),
		m.noProgress.Evaluate(sess.history),
	}

	decision := m.policy.Step(&sess.hysteresis, signals, isProgress)
	if isProgress {
		for tok := range sess.loopBlocked {
			delete(sess.cachedFailures, tok)
			delete(sess.blockedTokens, tok)
			delete(sess.blockedAt, tok)
		}
		sess.loopBlocked = make(map[string]bool)
	}
	if ev.ErrorText != "" && (decision.Action == ActionFallback || decision.Action == ActionStop) {
		sess.cachedFailures[token] = ev.ErrorText
		sess.blockedTokens[token] = 1
		sess.blockedAt[token] = time.Now().Unix()
		delete(sess.loopBlocked, token)
	} else if ev.ErrorText == "" && decision.Dominant == "loop" && (decision.Action == ActionFallback || decision.Action == ActionStop) {
		sess.cachedFailures[token] = fmt.Sprintf("Repeated identical call (%s) already returned the same content.", truncateForGuard(token, 80))
		sess.blockedTokens[token] = 1
		sess.blockedAt[token] = time.Now().Unix()
		sess.loopBlocked[token] = true
	} else if ev.ErrorText == "" && !sess.loopBlocked[token] {
		delete(sess.cachedFailures, token)
		delete(sess.blockedTokens, token)
		delete(sess.blockedAt, token)
	}
	return decision
}

var (
	goTestPassLineRe = regexp.MustCompile(`(?m)^(PASS|---\s*PASS:|ok\s+\S+)`)
)

func classifyToolProgress(toolName, errorText, outputText string) bool {
	if errorText != "" {
		return false
	}
	switch toolName {
	case "edit_file", "write_file":
		return true
	case "exec_shell_command":
		if goTestPassLineRe.MatchString(outputText) {
			return true
		}
	}
	return false
}

func extractToolErrorFromResponse(toolName string, respBody []byte, rawText string) string {
	trimmedJSON := bytes.TrimSpace(respBody)
	if len(trimmedJSON) > 0 && trimmedJSON[0] == '{' {
		var parsed map[string]any
		if err := json.Unmarshal(trimmedJSON, &parsed); err == nil {
			if errVal, ok := parsed["error"].(string); ok && strings.TrimSpace(errVal) != "" {
				return strings.TrimSpace(errVal)
			}
			return extractToolErrorFromOutput(toolName, rawText)
		}
	}
	return extractToolErrorFromOutput(toolName, rawText)
}

func extractToolErrorFromOutput(toolName, outputText string) string {
	trimmed := strings.TrimSpace(outputText)
	if trimmed == "" {
		return ""
	}
	// Check JSON {"error": "..."}
	if strings.HasPrefix(trimmed, "{") {
		var parsed map[string]any
		if err := json.Unmarshal([]byte(trimmed), &parsed); err == nil {
			if errVal, ok := parsed["error"].(string); ok && strings.TrimSpace(errVal) != "" {
				return strings.TrimSpace(errVal)
			}
		}
	}
	// Check shell [exit code: N] where N != 0 (only for exec_shell_command, near end of output)
	if toolName == "exec_shell_command" {
		if idx := strings.LastIndex(trimmed, "[exit code:"); idx >= 0 {
			rest := trimmed[idx:]
			if !strings.HasPrefix(rest, "[exit code: 0]") && len(rest) <= 256 {
				lines := strings.Split(trimmed, "\n")
				for _, l := range lines {
					lTrim := strings.TrimSpace(l)
					if strings.Contains(lTrim, "FAIL") || strings.Contains(lTrim, "error:") || strings.Contains(lTrim, "Error:") || strings.Contains(lTrim, "panic:") {
						return lTrim
					}
				}
				return strings.TrimSpace(lines[0])
			}
		}
	}
	if toolName == "edit_file" && !strings.HasPrefix(trimmed, "Successfully") && !strings.HasPrefix(trimmed, "Edited") && strings.Contains(trimmed, "not found") {
		return trimmed
	}
	return ""
}

func formatGuardDirective(decision GuardDecision) string {
	switch decision.Action {
	case ActionWarn:
		return fmt.Sprintf("\n\n[Pathlayer Guard: WARN | score=%.2f] %s. Avoid repeating this exact step; adjust your parameters or inspect a different area.", decision.FusedScore, decision.Reason)
	case ActionSummarize:
		return fmt.Sprintf("\n\n[Pathlayer Guard: SUMMARIZE | score=%.2f] %s. Pause, summarize what has been verified vs. what failed, and switch strategy.", decision.FusedScore, decision.Reason)
	case ActionFallback:
		return fmt.Sprintf("\n\n[Pathlayer Guard: FALLBACK | score=%.2f] %s. Further identical retries of this failing call will be blocked — read the relevant lines or try an alternative approach.", decision.FusedScore, decision.Reason)
	case ActionEscalate:
		return fmt.Sprintf("\n\n[Pathlayer Guard: ESCALATE | score=%.2f] %s. Explain the blocker clearly to the user or ask for clarification.", decision.FusedScore, decision.Reason)
	case ActionStop:
		return fmt.Sprintf("\n\n[Pathlayer Guard: STOP | score=%.2f] %s. Halt tool calls now and report your findings and remaining blockers to the user.", decision.FusedScore, decision.Reason)
	default:
		return ""
	}
}

func truncateForGuard(s string, max int) string {
	if len(s) <= max {
		return s
	}
	end := max
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end] + "..."
}
