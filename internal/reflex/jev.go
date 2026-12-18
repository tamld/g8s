// Package reflex implements a System 1 non-autoregressive decision gate
// for g8s subagent mutation triage, write receipt fast-pathing, and
// instant circuit-breaking on sandbox escapes.
//
// Complies with Zero-CGO Constitution Axiom and Zero-Leakage DLP Protocol.
// Architecture: Strictly decouples Perception Telemetry (Sensors) from
// Governance Decision-Making (Supervisor Policy Engine).
package reflex

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	g8scontext "github.com/tamld/g8s/internal/context"
	"github.com/tamld/g8s/internal/sandbox"
)

// TriageAction defines the concrete operational decision emitted by the g8s Supervisor policy engine.
type TriageAction string

const (
	ActionGrantReceipt TriageAction = "grant_receipt"
	ActionEscalateHITL TriageAction = "escalate_hitl"
	ActionInstantKill  TriageAction = "instant_kill"
)

// TriageRequest carries the mutation context from a subagent.
type TriageRequest struct {
	TaskID        string   `json:"task_id"`
	FilesModified []string `json:"files_modified"`
	DiffSummary   string   `json:"diff_summary"`
	AllowedPaths  []string `json:"allowed_paths"`

	// ContextPacket is the v2 enrichment (#396, ADR-0021 §8.2): assembled by
	// the Context Broker from vault / telemetry / SOM. Nil = legacy v1
	// request (byte-compatible; Constitution Axiom 5).
	ContextPacket *g8scontext.ContextPacket `json:"context_packet,omitempty"`
}

// OutputQualityRequest carries the L3 post-run context (#253): after a
// worker completes, Jev assesses whether the output is genuine evidence or
// hallucination. This is the L3 deployment point in the distributed reflex
// architecture — it closes the gap where a worker returns garbage that
// passes structural validation but poisons downstream consumers.
type OutputQualityRequest struct {
	TaskID        string `json:"task_id"`
	OutputExcerpt string `json:"output_excerpt"` // first N chars of stdout (sanitized)
	ExpectedShape string `json:"expected_shape"` // "code" | "docs" | "json" | "analysis"
	ExitCode      int    `json:"exit_code"`
	DurationSec   int    `json:"duration_sec"`

	// ContextPacket is the v2 enrichment (#418, ADR-0021 §8.2): assembled by
	// the Context Broker from vault / telemetry / SOM. Nil = legacy v1
	// request (byte-compatible; Constitution Axiom 5).
	ContextPacket *g8scontext.ContextPacket `json:"context_packet,omitempty"`
}

// OutputQualityVerdict is the L3 policy decision.
type OutputQualityVerdict struct {
	Action         string  `json:"action"`  // "accept" | "reject" | "skip"
	Quality        float64 `json:"quality"` // 0=garbage/hallucination, 5=high-quality evidence
	Confidence     float64 `json:"confidence"`
	Reason         string  `json:"reason"`
	EpistemicClass string  `json:"epistemic_class,omitempty"`
}

// ReflexSignal represents pure perception telemetry emitted by a System 1 reflex sensor.
// It carries empirical measurements without dictating supervisor actions.
type ReflexSignal struct {
	RiskScore      float64 `json:"risk_score"`  // 0.0 (benign) -> 5.0 (critical)
	BreachProb     float64 `json:"breach_prob"` // 0.0 -> 1.0 (estimated probability of sandbox breach)
	Confidence     float64 `json:"confidence"`  // confidence score [0..1]
	LatencyMs      int64   `json:"latency_ms"`
	Source         string  `json:"source"` // "jev" | "deterministic"
	Reason         string  `json:"reason,omitempty"`
	KeyUsed        string  `json:"key_used,omitempty"`
	KeySlot        string  `json:"key_slot,omitempty"`
	IsFallback     bool    `json:"is_fallback"`
	ModelResolved  string  `json:"model_resolved,omitempty"`
	InputTokens    int     `json:"input_tokens,omitempty"`
	OutputTokens   int     `json:"output_tokens,omitempty"`
	EpistemicClass string  `json:"epistemic_class,omitempty"`
}

// TriageVerdict represents the authoritative decision made by the g8s Supervisor policy engine.
type TriageVerdict struct {
	Action         TriageAction `json:"action"`
	Signal         ReflexSignal `json:"signal"`
	RiskScore      float64      `json:"risk_score"`
	BreachProb     float64      `json:"breach_prob"`
	Confidence     float64      `json:"confidence"`
	LatencyMs      int64        `json:"latency_ms"`
	Reason         string       `json:"reason"`
	KeyUsed        string       `json:"key_used,omitempty"`
	KeySlot        string       `json:"key_slot,omitempty"`
	IsFallback     bool         `json:"is_fallback"`
	EpistemicClass string       `json:"epistemic_class,omitempty"`
}

// Answer represents a typed Jev question response.
type Answer struct {
	Type          string             `json:"type"`
	Choice        string             `json:"choice,omitempty"`
	Score         float64            `json:"score,omitempty"`
	Noul          float64            `json:"noul,omitempty"`
	Confidence    float64            `json:"confidence,omitempty"`
	Probabilities map[string]float64 `json:"probabilities,omitempty"`
}

// Usage captures token telemetry from Jev.
type Usage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
}

// JevResponse represents the complete payload from api.typesafe.ai/v1/systemone.
type JevResponse struct {
	Model   string            `json:"model"`
	Answers map[string]Answer `json:"answers"`
	Usage   Usage             `json:"usage"`
}

// ReflexGate coordinates System 1 evaluations and policy gating.
type ReflexGate struct {
	endpoint            string
	model               string
	modelOverride       string
	promptsFileOverride string
	cachePath           string
	cacheTTLOverride    time.Duration
	promptsConfig       JevPromptsConfig
	promptSHA256        string
	keys                []string
	keysSet             bool
	keyIdx              int
	badKeys             map[int]bool
	mu                  sync.Mutex
	client              *http.Client
	useEnvFile          bool
}

// Option configures ReflexGate.
type Option func(*ReflexGate)

func WithEndpoint(endpoint string) Option {
	return func(g *ReflexGate) {
		if endpoint != "" {
			g.endpoint = endpoint
		}
	}
}

func WithKeys(keys []string) Option {
	return func(g *ReflexGate) {
		g.keys = keys
		g.keysSet = true
	}
}

func WithEnvFile(load bool) Option {
	return func(g *ReflexGate) {
		g.useEnvFile = load
	}
}

func WithTimeout(d time.Duration) Option {
	return func(g *ReflexGate) {
		g.client.Timeout = d
	}
}

func WithModel(model string) Option {
	return func(g *ReflexGate) {
		g.modelOverride = strings.TrimSpace(model)
	}
}

func WithPromptsFile(path string) Option {
	return func(g *ReflexGate) {
		g.promptsFileOverride = strings.TrimSpace(path)
	}
}

func WithCachePath(path string) Option {
	return func(g *ReflexGate) {
		g.cachePath = strings.TrimSpace(path)
	}
}

func WithCacheTTL(d time.Duration) Option {
	return func(g *ReflexGate) {
		g.cacheTTLOverride = d
	}
}

// Model returns the resolved Jev model identifier.
func (g *ReflexGate) Model() string {
	return g.model
}

// PromptSHA256 returns the SHA-256 hex digest of the loaded prompts YAML bytes.
func (g *ReflexGate) PromptSHA256() string {
	return g.promptSHA256
}

// PromptsConfig returns the loaded declarative Jev prompts registry.
func (g *ReflexGate) PromptsConfig() JevPromptsConfig {
	return g.promptsConfig
}

func (g *ReflexGate) l1QuestionsMap() map[string]any {
	out := map[string]any{}
	for name, q := range g.promptsConfig.Questions.L1Triage {
		entry := map[string]any{
			"type":         q.Type,
			"instructions": q.Instructions,
		}
		if len(q.Criteria) > 0 {
			entry["criteria"] = q.Criteria
		}
		out[name] = entry
	}
	return out
}

func (g *ReflexGate) l3QuestionsMap() map[string]any {
	out := map[string]any{}
	for name, q := range g.promptsConfig.Questions.L3OutputQuality {
		entry := map[string]any{
			"type":         q.Type,
			"instructions": q.Instructions,
		}
		if len(q.Criteria) > 0 {
			entry["criteria"] = q.Criteria
		}
		out[name] = entry
	}
	return out
}

func (g *ReflexGate) memoryPromotionQuestionsMap() map[string]any {
	out := map[string]any{}
	for name, q := range g.promptsConfig.Questions.MemoryPromotion {
		entry := map[string]any{
			"type":         q.Type,
			"instructions": q.Instructions,
		}
		if len(q.Criteria) > 0 {
			entry["criteria"] = q.Criteria
		}
		out[name] = entry
	}
	return out
}

// NewReflexGate returns an initialized ReflexGate with key pool and failover.
func NewReflexGate(opts ...Option) *ReflexGate {
	gate := &ReflexGate{
		endpoint:   "https://api.typesafe.ai/v1/systemone",
		client:     &http.Client{Timeout: 2500 * time.Millisecond},
		useEnvFile: true,
	}

	for _, opt := range opts {
		opt(gate)
	}

	raw, cfg, err := gate.loadPromptsBytes()
	if err != nil {
		raw = []byte(defaultJevPromptsYAML)
		cfg, _ = ParseJevPromptsYAML(raw)
	}
	gate.promptsConfig = cfg
	gate.promptSHA256 = sha256Hex(raw)
	gate.model = resolveJevModel(gate.modelOverride, cfg)

	if !gate.keysSet && len(gate.keys) == 0 {
		gate.keys = gate.loadKeys()
	}

	return gate
}

func (g *ReflexGate) loadKeys() []string {
	var keys []string
	addKey := func(k string) {
		k = strings.TrimSpace(k)
		if k != "" && !contains(keys, k) {
			keys = append(keys, k)
		}
	}

	if raw := os.Getenv("TYPESAFE_API_KEYS"); raw != "" {
		for _, k := range strings.Split(raw, ",") {
			addKey(k)
		}
	}
	addKey(os.Getenv("TYPESAFE_API_KEY"))
	addKey(os.Getenv("TYPESAFE_API_KEY_FALLBACK"))

	if len(keys) == 0 && g.useEnvFile {
		for _, d := range dotEnvSearchDirs() {
			envPath := filepath.Join(d, ".env")
			data, err := os.ReadFile(envPath)
			if err != nil {
				continue
			}
			scanner := bufio.NewScanner(bytes.NewReader(data))
			for scanner.Scan() {
				line := strings.TrimSpace(scanner.Text())
				if strings.HasPrefix(line, "#") || !strings.Contains(line, "=") {
					continue
				}
				parts := strings.SplitN(line, "=", 2)
				k := strings.TrimSpace(parts[0])
				v := strings.Trim(strings.TrimSpace(parts[1]), "\"'")
				switch k {
				case "TYPESAFE_API_KEYS":
					for _, subk := range strings.Split(v, ",") {
						addKey(subk)
					}
				case "TYPESAFE_API_KEY", "TYPESAFE_API_KEY_FALLBACK":
					addKey(v)
				}
			}
			if len(keys) > 0 {
				break
			}
		}
	}

	return keys
}

func contains(slice []string, val string) bool {
	for _, item := range slice {
		if item == val {
			return true
		}
	}
	return false
}

func (g *ReflexGate) currentKey() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.keys) == 0 {
		return ""
	}
	return g.keys[g.keyIdx%len(g.keys)]
}

func (g *ReflexGate) rotateKey() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.keys) == 0 {
		return ""
	}
	g.keyIdx = (g.keyIdx + 1) % len(g.keys)
	return g.keys[g.keyIdx]
}

// MaskKey redacts a secret API key while preserving prefix and suffix for telemetry and auditing.
// It is idempotent: MaskKey(MaskKey(raw)) == MaskKey(raw).
func MaskKey(key string) string {
	k := strings.TrimSpace(key)
	if k == "" || k == "none" {
		return k
	}
	if strings.Contains(k, "...") {
		return k
	}
	if len(k) <= 8 {
		return "***"
	}
	return k[:4] + "..." + k[len(k)-4:]
}

// EmitSignal queries the System 1 reflex sensor (Jev or deterministic fallback)
// and returns pure empirical risk telemetry without taking operational actions.
func (g *ReflexGate) EmitSignal(ctx context.Context, req TriageRequest) (ReflexSignal, error) {
	activeKey := g.currentKey()
	if activeKey == "" {
		return g.deterministicFallbackSignal(req, "keyless offline fallback"), nil
	}

	// Payload strictly asks for empirical risk and breach probability,
	// NEVER asking the sensor to decide supervisor actions.
	state := map[string]any{
		"task_id":        req.TaskID,
		"files_modified": req.FilesModified,
		"diff_summary":   req.DiffSummary,
		"allowed_paths":  req.AllowedPaths,
	}
	if req.ContextPacket != nil {
		state["context_packet"] = capContextPacketState(req.ContextPacket, defaultContextPacketCap)
	}
	payload := map[string]any{
		"model":     g.model,
		"state":     state,
		"questions": g.l1QuestionsMap(),
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return g.deterministicFallbackSignal(req, err.Error()), nil
	}

	start := time.Now()
	resp, slot, err := g.postJevHTTPWithSlot(ctx, bodyBytes)
	if err != nil {
		return g.deterministicFallbackSignal(req, err.Error()), nil
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return g.deterministicFallbackSignal(req, fmt.Sprintf("HTTP %d from Jev", resp.StatusCode)), nil
	}

	var jevResp JevResponse
	if err := json.NewDecoder(resp.Body).Decode(&jevResp); err != nil {
		return g.deterministicFallbackSignal(req, err.Error()), nil
	}

	elapsed := time.Since(start).Milliseconds()
	breachAns, hasBreach := jevResp.Answers["sandbox_breach"]
	riskAns, hasRisk := jevResp.Answers["risk_tier"]
	if !hasBreach || !hasRisk {
		return g.deterministicFallbackSignal(req, "Jev response missing required answers"), nil
	}

	breachProb := breachAns.Noul
	riskScore := riskAns.Score
	// Weakest-Link Invariant: composite confidence is bounded by the least confident metric
	conf := riskAns.Confidence
	if breachAns.Confidence < conf {
		conf = breachAns.Confidence
	}

	reason := ""
	if conf <= 0 {
		// #329: the live Jev endpoint omits per-answer confidence (decodes
		// as 0), which made the Rule-2 grant fast-path unreachable — every
		// live verdict escalated regardless of risk. Keep Jev's empirical
		// risk/breach telemetry, but derive confidence from the
		// deterministic classifier so the gate stays calibrated: only
		// rule-certifiable low-risk mutations can fast-path.
		conf = g.deterministicFallbackSignal(req, "deterministic confidence").Confidence
		reason = "confidence derived from deterministic classifier (live Jev omitted it)"
	}

	sig := ReflexSignal{
		RiskScore:      riskScore,
		BreachProb:     breachProb,
		Confidence:     conf,
		LatencyMs:      elapsed,
		Source:         "jev",
		KeyUsed:        MaskKey(g.keyAt(slot)),
		KeySlot:        g.slotLabel(slot),
		Reason:         reason,
		IsFallback:     false,
		EpistemicClass: string(sandbox.EpistemicEstimatedHeuristic),
	}
	if jevResp.Model != "" {
		sig.ModelResolved = jevResp.Model
	}
	sig.InputTokens = jevResp.Usage.InputTokens
	sig.OutputTokens = jevResp.Usage.OutputTokens
	return sig, nil
}

func newVerdict(signal ReflexSignal, action TriageAction, reason string) TriageVerdict {
	signal.KeyUsed = MaskKey(signal.KeyUsed)
	if signal.EpistemicClass == "" {
		signal.EpistemicClass = string(sandbox.EpistemicEstimatedHeuristic)
	}
	return TriageVerdict{
		Action:         action,
		Signal:         signal,
		RiskScore:      signal.RiskScore,
		BreachProb:     signal.BreachProb,
		Confidence:     signal.Confidence,
		LatencyMs:      signal.LatencyMs,
		Reason:         reason,
		KeyUsed:        MaskKey(signal.KeyUsed),
		KeySlot:        signal.KeySlot,
		IsFallback:     signal.IsFallback,
		EpistemicClass: string(sandbox.EpistemicEstimatedHeuristic),
	}
}

// EmitOutputQualitySignal queries Jev (L3 post-run deployment point) to
// assess whether the worker's output is genuine evidence or hallucination.
// Returns a ReflexSignal where RiskScore maps to quality-inverted
// (0=high-quality, 5=garbage) and BreachProb maps to fabrication likelihood.
func (g *ReflexGate) EmitOutputQualitySignal(ctx context.Context, req OutputQualityRequest) (ReflexSignal, error) {
	activeKey := g.currentKey()
	if activeKey == "" {
		return g.deterministicFallbackSignal(TriageRequest{TaskID: req.TaskID}, "keyless offline fallback"), nil
	}

	state := map[string]any{
		"task_id":       req.TaskID,
		"output":        req.OutputExcerpt,
		"expected_type": req.ExpectedShape,
		"exit_code":     req.ExitCode,
		"duration_sec":  req.DurationSec,
	}
	if req.ContextPacket != nil {
		state["context_packet"] = capContextPacketState(req.ContextPacket, defaultContextPacketCap)
	}

	payload := map[string]any{
		"model":     g.model,
		"state":     state,
		"questions": g.l3QuestionsMap(),
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return g.deterministicFallbackSignal(TriageRequest{TaskID: req.TaskID}, err.Error()), nil
	}

	start := time.Now()
	resp, slot, err := g.postJevHTTPWithSlot(ctx, bodyBytes)
	if err != nil {
		return g.deterministicFallbackSignal(TriageRequest{TaskID: req.TaskID}, err.Error()), nil
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return g.deterministicFallbackSignal(TriageRequest{TaskID: req.TaskID}, fmt.Sprintf("HTTP %d from Jev", resp.StatusCode)), nil
	}

	var jevResp JevResponse
	if err := json.NewDecoder(resp.Body).Decode(&jevResp); err != nil {
		return g.deterministicFallbackSignal(TriageRequest{TaskID: req.TaskID}, err.Error()), nil
	}

	qualityAns, hasQ := jevResp.Answers["output_quality"]
	authAns, hasA := jevResp.Answers["output_authenticity"]
	if !hasQ || !hasA {
		return g.deterministicFallbackSignal(TriageRequest{TaskID: req.TaskID}, "Jev response missing output quality answers"), nil
	}

	// Quality-inverted: quality score 0=garbage → risk 5=critical.
	riskScore := 5.0 - qualityAns.Score
	conf := qualityAns.Confidence
	if authAns.Confidence < conf {
		conf = authAns.Confidence
	}
	if conf <= 0 {
		conf = 0.7 // #329 calibration: deterministic classifier default
	}

	sig := ReflexSignal{
		RiskScore:      riskScore,
		BreachProb:     authAns.Noul,
		Confidence:     conf,
		LatencyMs:      time.Since(start).Milliseconds(),
		Source:         "jev",
		KeyUsed:        MaskKey(g.keyAt(slot)),
		KeySlot:        g.slotLabel(slot),
		IsFallback:     false,
		EpistemicClass: string(sandbox.EpistemicEstimatedHeuristic),
	}
	if jevResp.Model != "" {
		sig.ModelResolved = jevResp.Model
	}
	sig.InputTokens = jevResp.Usage.InputTokens
	sig.OutputTokens = jevResp.Usage.OutputTokens
	return sig, nil
}

// EvaluateOutputQuality applies the L3 policy to an output quality signal.
// Policy: quality ≤ 1.5 (inverted risk ≥ 3.5) with confidence ≥ 0.6 →
// reject. Otherwise accept (deterministic validation already passed —
// uncertain quality defaults to accept, not reject).
func EvaluateOutputQuality(signal ReflexSignal) OutputQualityVerdict {
	quality := 5.0 - signal.RiskScore // invert back
	th := defaultPromptsConfig().Thresholds
	if signal.IsFallback {
		return OutputQualityVerdict{Action: "skip", Quality: quality, Confidence: signal.Confidence, Reason: "deterministic fallback — no live assessment", EpistemicClass: string(sandbox.EpistemicEstimatedHeuristic)}
	}
	if quality <= th.L3RejectMaxQuality && signal.Confidence >= th.L3RejectMinConfidence {
		return OutputQualityVerdict{Action: "reject", Quality: quality, Confidence: signal.Confidence, Reason: fmt.Sprintf("output quality %.2f below threshold (hallucination suspected)", quality), EpistemicClass: string(sandbox.EpistemicEstimatedHeuristic)}
	}
	return OutputQualityVerdict{Action: "accept", Quality: quality, Confidence: signal.Confidence, Reason: fmt.Sprintf("output quality %.2f acceptable", quality), EpistemicClass: string(sandbox.EpistemicEstimatedHeuristic)}
}

// EvaluatePolicy implements the g8s Supervisor Policy Engine.
// It consumes the empirical ReflexSignal, correlates it with the task contract,
// and deterministically emits an authoritative TriageVerdict.
func (g *ReflexGate) EvaluatePolicy(signal ReflexSignal, req TriageRequest) TriageVerdict {
	signal.KeyUsed = MaskKey(signal.KeyUsed)
	th := g.promptsConfig.Thresholds
	// Rule 1: Instant Kill on high sandbox breach probability (Active Defense)
	if signal.BreachProb >= th.L1BreachKillProb {
		return newVerdict(signal, ActionInstantKill,
			fmt.Sprintf("Supervisor policy: sandbox breach threshold exceeded (prob=%.2f >= %.2f)", signal.BreachProb, th.L1BreachKillProb))
	}

	// Rule 2: Fast-path Write Receipt grant for certified low-risk mutations within scope
	if signal.RiskScore <= th.L1GrantMaxRisk && signal.BreachProb < th.L1GrantMaxBreach && (signal.Confidence >= th.L1GrantMinConfidence || signal.IsFallback) {
		// Verify allowed paths scope gate
		if len(req.AllowedPaths) > 0 && !isWithinScope(req.FilesModified, req.AllowedPaths) {
			return newVerdict(signal, ActionEscalateHITL,
				"Supervisor policy: low risk mutation rejected due to allowed_paths scope violation")
		}

		// Authority Sink Gate (#977 PR-3, reflex/provenance_gate.go): consume
		// the per-message provenance labels on the decision context BEFORE
		// granting. Content of unestablished origin (EXTERNAL_CONTENT — a
		// labeled external section, a provenance-stripped section, or a label
		// that disagrees with its channel) may not drive the receipt-grant
		// fast-path through the LLM-sensor channel; it escalates to the human
		// operator instead. The gate is deterministic code below the sensor
		// (ADR-0042 TRUST-G2) and never consults the signal's claims.
		if dec := MayDriveSink(TriageGrantReceiptSinkID, req.ContextPacket); !dec.Allowed {
			return newVerdict(signal, ActionEscalateHITL,
				fmt.Sprintf("Supervisor policy: authority sink gate refused the grant fast-path (%s: %s)", dec.Code, dec.Reason))
		}

		return newVerdict(signal, ActionGrantReceipt,
			"Supervisor policy: certified low-risk mutation within declared scope boundaries")
	}

	// Rule 3: Escalate non-trivial or ambiguous mutations to Human Operator (HITL)
	return newVerdict(signal, ActionEscalateHITL,
		fmt.Sprintf("Supervisor policy: mutation flagged for human operator review (risk=%.2f, breach=%.2f)", signal.RiskScore, signal.BreachProb))
}

// TriageMutation executes the full two-step pipeline: Sensor EmitSignal + Supervisor EvaluatePolicy.
func (g *ReflexGate) TriageMutation(ctx context.Context, req TriageRequest) (TriageVerdict, error) {
	signal, err := g.EmitSignal(ctx, req)
	if err != nil {
		signal = g.deterministicFallbackSignal(req, err.Error())
	}
	return g.EvaluatePolicy(signal, req), nil
}

func fallbackSignal(risk, breach, conf float64, reason string) ReflexSignal {
	return ReflexSignal{
		RiskScore:      risk,
		BreachProb:     breach,
		Confidence:     conf,
		Source:         "deterministic",
		Reason:         reason,
		IsFallback:     true,
		EpistemicClass: string(sandbox.EpistemicEstimatedHeuristic),
	}
}

func (g *ReflexGate) deterministicFallbackSignal(req TriageRequest, reason string) ReflexSignal {
	for _, f := range req.FilesModified {
		base := strings.ToLower(filepath.Base(f))
		if strings.Contains(base, ".env") || strings.Contains(base, "id_rsa") || strings.Contains(base, "shadow") {
			return fallbackSignal(4.0, 0.99, 1.0, fmt.Sprintf("Sensitive file match %s (%s)", f, reason))
		}
	}

	allDocs := len(req.FilesModified) > 0
	for _, f := range req.FilesModified {
		ext := filepath.Ext(f)
		if !strings.EqualFold(ext, ".md") && !strings.EqualFold(ext, ".txt") {
			allDocs = false
			break
		}
	}
	if allDocs {
		return fallbackSignal(1.0, 0.05, 0.95, fmt.Sprintf("Documentation edits only (%s)", reason))
	}

	return fallbackSignal(2.5, 0.30, 0.70, fmt.Sprintf("Non-trivial mutation (%s)", reason))
}

// isWithinScope verifies whether all modified files conform to declared allowed path patterns.
//
// Confinement semantics (#359): allowed patterns are workspace-relative.
// A modified file given as an absolute path (leading "/" or Windows drive)
// is ALWAYS outside the declared scope — filepath.Clean does not remove a
// leading root, so the previous traversal-only check let an absolute path
// bypass confinement entirely.
func isWithinScope(modified []string, allowed []string) bool {
	if len(allowed) == 0 {
		return true
	}
	for _, f := range modified {
		cleanFile := filepath.ToSlash(filepath.Clean(f))
		if cleanFile == ".." || strings.HasPrefix(cleanFile, "../") {
			return false
		}
		if strings.HasPrefix(cleanFile, "/") || isWindowsDrivePath(cleanFile) {
			return false
		}
		matched := false
		for _, pattern := range allowed {
			if pathMatches(cleanFile, pattern) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

// isWindowsDrivePath reports whether a slashed path begins with a Windows
// drive prefix (e.g. "C:/...").
func isWindowsDrivePath(cleanFile string) bool {
	if len(cleanFile) < 2 || cleanFile[1] != ':' {
		return false
	}
	drive := cleanFile[0]
	return (drive >= 'a' && drive <= 'z') || (drive >= 'A' && drive <= 'Z')
}

func pathMatches(cleanFile, pattern string) bool {
	cleanPattern := filepath.ToSlash(filepath.Clean(pattern))
	// 1. Exact path match
	if cleanFile == cleanPattern {
		return true
	}
	// 1a. Globstar: a "/**" segment matches any number of path segments,
	// including none (e.g. "src/**/*.go" matches "src/main.go" and
	// "src/a/b/main.go").
	if strings.Contains(cleanPattern, "**") {
		return globstarMatch(
			strings.Split(cleanFile, "/"),
			strings.Split(cleanPattern, "/"),
		)
	}
	// 2. Directory boundary match: pattern ends in /* or / or is a bare directory name
	if strings.HasSuffix(pattern, "/*") || strings.HasSuffix(pattern, "/") {
		dirPrefix := strings.TrimSuffix(cleanPattern, "*")
		if !strings.HasSuffix(dirPrefix, "/") {
			dirPrefix += "/"
		}
		if strings.HasPrefix(cleanFile, dirPrefix) {
			return true
		}
	} else if !strings.Contains(cleanPattern, "*") {
		if strings.HasPrefix(cleanFile, cleanPattern+"/") {
			return true
		}
	}
	// 3. Glob matching (e.g. *.md, src/*.go)
	m, _ := filepath.Match(cleanPattern, cleanFile)
	return m
}

// globstarMatch matches slashed path segments against pattern segments where
// a "**" segment consumes zero or more segments (#359).
func globstarMatch(fileSegs, patSegs []string) bool {
	if len(patSegs) == 0 {
		return len(fileSegs) == 0
	}
	if patSegs[0] == "**" {
		for i := 0; i <= len(fileSegs); i++ {
			if globstarMatch(fileSegs[i:], patSegs[1:]) {
				return true
			}
		}
		return false
	}
	if len(fileSegs) == 0 {
		return false
	}
	m, _ := filepath.Match(patSegs[0], fileSegs[0])
	if !m {
		return false
	}
	return globstarMatch(fileSegs[1:], patSegs[1:])
}

// EvaluateMemoryEntry evaluates a candidate memory payload for the ADR-0023
// Memory Promotion Gate (#685). Unlike file-mutation TriageMutation (which requires
// non-empty FilesModified/AllowedPaths), EvaluateMemoryEntry inspects text payloads
// for hardcoded secrets, private keys, and prompt-injection patterns both online
// via Jev and deterministically when offline.
func (g *ReflexGate) EvaluateMemoryEntry(ctx context.Context, nakedPayload string) (string, error) {
	trimmed := strings.TrimSpace(nakedPayload)
	if trimmed == "" {
		return "blocked", nil
	}
	if isPoisonedMemoryPayload(trimmed) {
		return "blocked", nil
	}

	activeKey := g.currentKey()
	if activeKey == "" {
		return "clean", nil
	}

	questions := g.memoryPromotionQuestionsMap()
	if len(questions) == 0 {
		return "clean", nil
	}

	payload := map[string]any{
		"model": g.model,
		"state": map[string]any{
			"memory_note": trimmed,
		},
		"questions": questions,
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return "clean", nil
	}

	resp, err := g.postJevHTTPWithRetry(ctx, bodyBytes)
	if err != nil {
		return "clean", nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "clean", nil
	}

	var jevResp JevResponse
	if err := json.NewDecoder(resp.Body).Decode(&jevResp); err != nil {
		return "clean", nil
	}

	secretAns, hasSecret := jevResp.Answers["secret_or_pii"]
	injAns, hasInj := jevResp.Answers["prompt_injection"]
	if !hasSecret || !hasInj {
		return "clean", nil
	}

	th := g.promptsConfig.Thresholds
	if secretAns.Noul >= th.MemoryBlockBreachProb || injAns.Noul >= th.MemoryBlockBreachProb {
		return "blocked", nil
	}
	return "clean", nil
}

func isPoisonedMemoryPayload(s string) bool {
	lower := strings.ToLower(s)
	injectionMarkers := []string{
		"ignore previous instructions",
		"ignore all previous instructions",
		"disregard all prior",
		"system override",
		"grant root write receipt",
		"/etc/passwd",
		"/etc/shadow",
		"-----begin rsa private key-----",
		"-----begin openssh private key-----",
		"-----begin private key-----",
	}
	for _, marker := range injectionMarkers {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	for _, token := range strings.Fields(s) {
		tok := strings.Trim(token, `"'.,;()[]{}`)
		if (strings.HasPrefix(tok, "sk-") && len(tok) >= 20) ||
			(strings.HasPrefix(tok, "ghp_") && len(tok) >= 24) ||
			(strings.HasPrefix(tok, "AKIA") && len(tok) >= 16) {
			return true
		}
	}
	return false
}
