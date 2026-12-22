// Package config loads the operator-declared provider registry that feeds
// the two-class resource pool (DELTA-10): api_call proxy pools defined by
// hand and platform_dispatch entries resolved from local CLI binaries.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ModelEntry describes one callable model exposed by a provider.
type ModelEntry struct {
	ID            string `json:"id"`
	ContextWindow int    `json:"context_window,omitempty"`

	// Effort fields (issue #550 / DELTA-11)
	EffortStyle      string         `json:"effort_style,omitempty"`
	SupportedEfforts []string       `json:"supported_efforts,omitempty"`
	DefaultEffort    string         `json:"default_effort,omitempty"`
	Mandatory        bool           `json:"mandatory,omitempty"`
	EffortBudgetMap  map[string]int `json:"effort_budget_map,omitempty"`

	// Declarative model metadata (issue #902 / Slice WF1)
	Family   string `json:"family,omitempty"`
	CostTier string `json:"cost_tier,omitempty"`
	Status   string `json:"status,omitempty"`
}

// ProviderEntry is one operator-declared provider in the registry file.
type ProviderEntry struct {
	Class string `json:"class"`
	Name  string `json:"name"`
	// Enforcement declares where task permissions are mechanically enforced.
	// Omitted values default to external-cli; only receipt-aware providers
	// should declare in-process.
	Enforcement         string            `json:"enforcement,omitempty"`
	DefaultModel        string            `json:"default_model,omitempty"`
	Protocol            string            `json:"protocol,omitempty"` // "openai" (default), "anthropic", "9router"
	BaseURL             string            `json:"base_url,omitempty"`
	BaseURLEnv          string            `json:"base_url_env,omitempty"` // optional env var overriding base_url at runtime (e.g. "NINEROUTER_URL")
	AuthEnv             string            `json:"auth_env,omitempty"`
	TLSIssuerAllow      TLSIssuerList     `json:"tls_issuer_allow,omitempty"`
	TLSIssuerDeny       TLSIssuerList     `json:"tls_issuer_deny,omitempty"`
	Headers             map[string]string `json:"headers,omitempty"`               // optional static HTTP headers
	AllowUnlistedModels bool              `json:"allow_unlisted_models,omitempty"` // allow arbitrary upstream model IDs (e.g. nvidia/*, openrouter/*) when provider is explicitly targeted
	DisableQueueExec    bool              `json:"disable_queue_exec,omitempty"`    // opt-out of queue execution for api_call providers
	Models              []ModelEntry      `json:"models"`
	EffortStyle         string            `json:"effort_style,omitempty"`
	Slots               int               `json:"slots,omitempty"`

	// Args optionally declares an operator-defined invocation template for
	// platform_dispatch binaries that do not speak the g8s dispatch
	// contract (DELTA-10 R6). Placeholders {prompt}, {model}, {effort} and {timeout}
	// are substituted verbatim into the exec argv; templates never
	// originate from task payloads.
	Args []string `json:"args,omitempty"`

	WorkerContext *WorkerContext `json:"worker_context,omitempty"`

	// AllowMCP lets attempts start although the CLI would load MCP servers
	// from the operator's or the repository's config. Those servers run with
	// the operator's credentials, outside every g8s permission check.
	AllowMCP bool `json:"allow_mcp,omitempty"`
}

// WorkerContext installs a task-only charter in ephemeral worker worktrees.
// Relative charter paths are resolved against the provider config directory.
type WorkerContext struct {
	Charter string   `json:"charter"`
	Strip   []string `json:"strip"`
}

// StripPaths returns the configured paths, defaulting only when strip is nil.
func (c WorkerContext) StripPaths() []string {
	if c.Strip != nil {
		return c.Strip
	}
	return []string{"AGENTS.md", "CLAUDE.md", "GEMINI.md", ".claude"}
}

func (c WorkerContext) Validate() error {
	if strings.TrimSpace(c.Charter) == "" {
		return errors.New("worker_context.charter is required")
	}
	for _, name := range c.StripPaths() {
		if !filepath.IsLocal(name) || name == "." || name == ".." ||
			strings.ContainsAny(name, "/\\:\x00") || strings.HasSuffix(name, ".") || strings.HasSuffix(name, " ") ||
			strings.EqualFold(name, ".git") {
			return fmt.Errorf("worker_context.strip: %q must name a top-level worktree entry outside Git metadata", name)
		}
	}
	return nil
}

const (
	EnforcementExternalCLI = "external-cli"
	EnforcementInProcess   = "in-process"
)

// EffectiveEnforcement defaults providers without an explicit declaration to
// external CLI enforcement.
func (p ProviderEntry) EffectiveEnforcement() string {
	if p.Enforcement == "" {
		return EnforcementExternalCLI
	}
	return p.Enforcement
}

// BuiltinPlatformProviders is the built-in platform registry. AGY enforces
// delegated receipts in-process; external coding CLIs do not.
func BuiltinPlatformProviders() []ProviderEntry {
	return []ProviderEntry{
		{Name: "agy", Class: classPlatformDispatch, Enforcement: EnforcementInProcess},
		{Name: "claude", Class: classPlatformDispatch},
		{Name: "codex", Class: classPlatformDispatch},
		{Name: "opencode", Class: classPlatformDispatch},
		{Name: "commandcode", Class: classPlatformDispatch},
		{Name: "qwen", Class: classPlatformDispatch},
		{Name: "cursor", Class: classPlatformDispatch},
	}
}

// SupportsDirectExecution reports whether the provider can be called directly (api_call class).
func (p ProviderEntry) SupportsDirectExecution() bool {
	return p.Class == classAPICall
}

// TLSIssuerList rejects explicit nulls so malformed rules cannot disable checks.
type TLSIssuerList []string

func (list *TLSIssuerList) UnmarshalJSON(data []byte) error {
	var values []string
	if err := json.Unmarshal(data, &values); err != nil || values == nil {
		return errors.New("tls_issuer_allow and tls_issuer_deny must be string lists")
	}
	for i, value := range values {
		values[i] = strings.TrimSpace(value)
		if values[i] == "" {
			return errors.New("tls_issuer_allow and tls_issuer_deny require non-empty strings")
		}
	}
	*list = values
	return nil
}

// EffectiveBaseURL returns the resolved base URL, checking BaseURLEnv first.
func (p ProviderEntry) EffectiveBaseURL() string {
	if envKey := strings.TrimSpace(p.BaseURLEnv); envKey != "" {
		if envVal := strings.TrimSpace(os.Getenv(envKey)); envVal != "" {
			return strings.TrimRight(envVal, "/")
		}
	}
	return strings.TrimRight(strings.TrimSpace(p.BaseURL), "/")
}

// EffectiveProtocol returns the normalized protocol ("openai", "anthropic", "9router").
// Defaults to "openai" if empty.
func (p ProviderEntry) EffectiveProtocol() string {
	proto := strings.ToLower(strings.TrimSpace(p.Protocol))
	if proto == "" {
		return "openai"
	}
	return proto
}

// ServesModel reports whether the provider serves the given model ID.
func (p ProviderEntry) ServesModel(modelID string) bool {
	if p.AllowUnlistedModels {
		return true
	}
	for _, m := range p.Models {
		if strings.EqualFold(m.ID, modelID) {
			return true
		}
		if strings.HasSuffix(m.ID, "/*") || strings.HasSuffix(m.ID, "*") {
			prefix := strings.TrimSuffix(m.ID, "*")
			// ⚡ Bolt Optimization: Use EqualFold on a sliced substring for zero-allocation case-insensitive prefix checking
			// instead of strings.HasPrefix(strings.ToLower()) which allocates a new string on the heap.
			if len(modelID) >= len(prefix) && strings.EqualFold(modelID[:len(prefix)], prefix) {
				return true
			}
		}
	}
	return false
}

// File is the root shape of providers.json.
type File struct {
	Providers []ProviderEntry `json:"providers"`
}

const (
	classAPICall          = "api_call"
	classPlatformDispatch = "platform_dispatch"
)

// Canonical effort styles (issue #550 / DELTA-11).
const (
	EffortStyleNamed     = "named"
	EffortStyleBudget    = "budget"
	EffortStyleBakedName = "baked-name"
	EffortStyleToggle    = "toggle"
	EffortStyleNone      = "none"
)

// Canonical effort ladder levels (7-level enum: none<minimal<low<medium<high<xhigh<max).
const (
	EffortNone    = "none"
	EffortMinimal = "minimal"
	EffortLow     = "low"
	EffortMedium  = "medium"
	EffortHigh    = "high"
	EffortXHigh   = "xhigh"
	EffortMax     = "max"
)

// Special provider-level or adaptive default effort postures.
const (
	EffortAdaptive = "adaptive"
	EffortDynamic  = "dynamic"
)

// EffortLadder is the ordered 7-level canonical scale.
var EffortLadder = []string{
	EffortNone,
	EffortMinimal,
	EffortLow,
	EffortMedium,
	EffortHigh,
	EffortXHigh,
	EffortMax,
}

// IsValidEffortLevel reports whether s is one of the 7 levels in the canonical ladder.
func IsValidEffortLevel(s string) bool {
	switch s {
	case EffortNone, EffortMinimal, EffortLow, EffortMedium, EffortHigh, EffortXHigh, EffortMax:
		return true
	default:
		return false
	}
}

// IsValidEffortStyle reports whether s is one of the recognized effort styles.
func IsValidEffortStyle(s string) bool {
	switch s {
	case EffortStyleNamed, EffortStyleBudget, EffortStyleBakedName, EffortStyleToggle, EffortStyleNone:
		return true
	default:
		return false
	}
}

// Cost tier constants (issue #902 / Slice WF1).
const (
	CostTierFree     = "free"
	CostTierEconomy  = "economy"
	CostTierStandard = "standard"
	CostTierFrontier = "frontier"
)

// IsValidCostTier reports whether s is a recognized cost tier.
func IsValidCostTier(s string) bool {
	switch s {
	case CostTierFree, CostTierEconomy, CostTierStandard, CostTierFrontier:
		return true
	default:
		return false
	}
}

// Model status constants (issue #902 / Slice WF1).
const (
	ModelStatusActive       = "active"
	ModelStatusTransitional = "transitional"
	ModelStatusDeprecated   = "deprecated"
)

// IsValidModelStatus reports whether s is a recognized model status.
func IsValidModelStatus(s string) bool {
	switch s {
	case ModelStatusActive, ModelStatusTransitional, ModelStatusDeprecated:
		return true
	default:
		return false
	}
}

// IsValidModelFamily reports whether s is a valid model family slug.
// Must be non-empty lowercase slug matching ^[a-z0-9][a-z0-9_-]*$.
func IsValidModelFamily(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		alnum := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
		if i == 0 {
			if !alnum {
				return false
			}
		} else if !alnum && r != '_' && r != '-' {
			return false
		}
	}
	return true
}

// ValidateModelEffort validates the effort dimension metadata on a ModelEntry.
// Validation enforces fail-closed semantics:
//   - unknown effort style
//   - supported effort level outside the ladder
//   - default effort not in supported set (unless "adaptive" or "dynamic")
//   - effort budget map present for non-budget style
//   - budget map level outside the ladder or tokens <= 0
//   - invalid family, cost_tier, status
//   - EffortStyleNone with non-empty default_effort (unless EffortNone)
func ValidateModelEffort(m *ModelEntry) error {
	name := m.ID
	if name == "" {
		name = "<unnamed>"
	}

	if m.EffortStyle != "" && !IsValidEffortStyle(m.EffortStyle) {
		return fmt.Errorf("model %q: field %q: unknown style %q", name, "effort_style", m.EffortStyle)
	}

	for _, lvl := range m.SupportedEfforts {
		if !IsValidEffortLevel(lvl) {
			return fmt.Errorf("model %q: field %q: level %q outside ladder", name, "supported_efforts", lvl)
		}
	}

	if m.EffortStyle == EffortStyleNone {
		if m.DefaultEffort != "" && m.DefaultEffort != EffortNone {
			return fmt.Errorf("model %q: field %q: default_effort %q not allowed with effort_style %s", name, "default_effort", m.DefaultEffort, EffortStyleNone)
		}
	} else if m.DefaultEffort != "" {
		if m.DefaultEffort != EffortAdaptive && m.DefaultEffort != EffortDynamic {
			found := false
			for _, lvl := range m.SupportedEfforts {
				if lvl == m.DefaultEffort {
					found = true
					break
				}
			}
			if !found {
				return fmt.Errorf("model %q: field %q: default %q not in supported set", name, "default_effort", m.DefaultEffort)
			}
		}
	}

	if len(m.EffortBudgetMap) > 0 {
		if m.EffortStyle != EffortStyleBudget {
			return fmt.Errorf("model %q: field %q: budget map not allowed for non-budget style %q", name, "effort_budget_map", m.EffortStyle)
		}
		for lvl, tokens := range m.EffortBudgetMap {
			if !IsValidEffortLevel(lvl) {
				return fmt.Errorf("model %q: field %q: level %q outside ladder", name, "effort_budget_map", lvl)
			}
			if tokens <= 0 {
				return fmt.Errorf("model %q: field %q: token budget for level %q must be > 0", name, "effort_budget_map", lvl)
			}
		}
	}

	if m.Family != "" && !IsValidModelFamily(m.Family) {
		return fmt.Errorf("model %q: field %q: invalid family %q", name, "family", m.Family)
	}
	if m.CostTier != "" && !IsValidCostTier(m.CostTier) {
		return fmt.Errorf("model %q: field %q: invalid cost_tier %q", name, "cost_tier", m.CostTier)
	}
	if m.Status != "" && !IsValidModelStatus(m.Status) {
		return fmt.Errorf("model %q: field %q: invalid status %q", name, "status", m.Status)
	}

	return nil
}

// Load reads and validates a provider registry file. Validation enforces
// the class taxonomy and per-class required fields; auth_env emptiness is
// intentionally NOT rejected here — it degrades the entry to UNAVAILABLE
// at probe time without issuing any HTTP request (spec R2).
func Load(path string) (*File, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read provider config: %w", err)
	}
	var f File
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("parse provider config: %w", err)
	}
	for i, p := range f.Providers {
		if p.Class != classAPICall && (p.TLSIssuerAllow != nil || p.TLSIssuerDeny != nil) {
			return nil, fmt.Errorf("provider %d (%s): tls_issuer_allow and tls_issuer_deny require an api_call provider", i, p.Name)
		}
		if c := p.WorkerContext; c != nil {
			if err := c.Validate(); err != nil {
				return nil, fmt.Errorf("provider %d (%s): %w", i, p.Name, err)
			}
			c.Strip = c.StripPaths()
			if !filepath.IsAbs(c.Charter) {
				charter, err := filepath.Abs(filepath.Join(filepath.Dir(path), c.Charter))
				if err != nil {
					return nil, fmt.Errorf("provider %d (%s): resolve worker_context.charter: %w", i, p.Name, err)
				}
				c.Charter = charter
			}
		}
		if p.EffectiveEnforcement() != EnforcementExternalCLI && p.EffectiveEnforcement() != EnforcementInProcess {
			return nil, fmt.Errorf("provider %d (%s): unknown enforcement %q (want external-cli or in-process)", i, p.Name, p.Enforcement)
		}
		if p.Protocol != "" {
			proto := strings.ToLower(strings.TrimSpace(p.Protocol))
			if proto != "openai" && proto != "anthropic" && proto != "9router" {
				return nil, fmt.Errorf("provider %d (%s): unknown protocol %q (want openai, anthropic, or 9router)", i, p.Name, p.Protocol)
			}
		}

		switch p.Class {
		case classAPICall:
			if strings.TrimSpace(p.Name) == "" {
				return nil, fmt.Errorf("provider %d: name is required for api_call entries", i)
			}
			if strings.TrimSpace(p.BaseURL) == "" && strings.TrimSpace(p.BaseURLEnv) == "" {
				return nil, fmt.Errorf("provider %d (%s): base_url is required for api_call entries", i, p.Name)
			}
			if len(p.Models) == 0 && !p.AllowUnlistedModels {
				return nil, fmt.Errorf("provider %d (%s): at least one model is required", i, p.Name)
			}
			if p.Slots < 1 {
				return nil, fmt.Errorf("provider %d (%s): slots must be >= 1 for api_call entries", i, p.Name)
			}
		case classPlatformDispatch:
			if p.EffortStyle != "" && !IsValidEffortStyle(p.EffortStyle) {
				return nil, fmt.Errorf("provider %d (%s): unknown effort_style %q", i, p.Name, p.EffortStyle)
			}
			if strings.TrimSpace(p.Name) == "" {
				return nil, fmt.Errorf("provider %d: name is required for platform_dispatch entries", i)
			}
			if len(p.Models) == 0 && !p.AllowUnlistedModels {
				return nil, fmt.Errorf("provider %d (%s): at least one model is required", i, p.Name)
			}
		default:
			return nil, fmt.Errorf("provider %d: unknown provider class %q (want api_call or platform_dispatch)", i, p.Class)
		}

		for j := range p.Models {
			if p.Class == classPlatformDispatch && p.Models[j].EffortStyle == "" {
				p.Models[j].EffortStyle = p.EffortStyle
			}
			if strings.TrimSpace(p.Models[j].ID) == "" {
				return nil, fmt.Errorf("provider %d (%s): model %d: id is required", i, p.Name, j)
			}
			if err := ValidateModelEffort(&p.Models[j]); err != nil {
				return nil, fmt.Errorf("provider %d (%s): %w", i, p.Name, err)
			}
		}
		if f.Providers[i].DefaultModel == "" && len(f.Providers[i].Models) > 0 {
			f.Providers[i].DefaultModel = f.Providers[i].Models[0].ID
		}
	}
	return &f, nil
}

// ProvidersPathOverride returns the operator's explicit providers file from the
// environment, or "" when none is set. G8S_PROVIDERS_CONFIG wins over
// G8S_PROVIDERS. Every command must resolve the file through this helper or
// ProvidersPath: when submit and worker read different variables, a run
// isolated with one of them silently used the operator's real config (#1075).
func ProvidersPathOverride() string {
	if path := os.Getenv("G8S_PROVIDERS_CONFIG"); path != "" {
		return path
	}
	return os.Getenv("G8S_PROVIDERS")
}

// ProvidersPath resolves the provider configuration file:
//  1. G8S_PROVIDERS_CONFIG
//  2. G8S_PROVIDERS
//  3. ~/.config/g8s/providers.json
//
// It returns "" only when no variable is set and there is no home directory.
// The file may not exist.
func ProvidersPath() string {
	if path := ProvidersPathOverride(); path != "" {
		return path
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".config", "g8s", "providers.json")
}

// LoadProvidersConfig loads the provider configuration from ProvidersPath.
func LoadProvidersConfig() (*File, error) {
	path := ProvidersPath()
	if path == "" {
		return nil, errors.New("no provider config path configured")
	}
	return Load(path)
}

// FindProvider finds a provider by name (case-insensitive) in the given File.
func FindProvider(f *File, name string) (*ProviderEntry, bool) {
	if f == nil {
		return nil, false
	}
	trimmed := strings.TrimSpace(name)
	for i := range f.Providers {
		if strings.EqualFold(f.Providers[i].Name, trimmed) {
			return &f.Providers[i], true
		}
	}
	return nil, false
}

// FindProvider finds a provider by name (case-insensitive) on *File.
func (f *File) FindProvider(name string) (*ProviderEntry, bool) {
	return FindProvider(f, name)
}

// ResolveProviderForModel resolves a provider for the given model ID on *File.
func (f *File) ResolveProviderForModel(modelID string) (*ProviderEntry, error) {
	return ResolveProviderForModel(f, "", modelID)
}

// ResolveProviderForModel resolves a provider entry from f by explicit providerName
// (if non-empty) or by checking which provider ServesModel(modelID).
func ResolveProviderForModel(f *File, providerName, modelID string) (*ProviderEntry, error) {
	if f == nil {
		return nil, errors.New("provider config is nil")
	}
	if providerName != "" {
		p, ok := FindProvider(f, providerName)
		if !ok {
			return nil, fmt.Errorf("provider %q not found", providerName)
		}
		if modelID != "" && !p.ServesModel(modelID) {
			return nil, fmt.Errorf("provider %q does not serve model %q", providerName, modelID)
		}
		return p, nil
	}
	if modelID != "" {
		for i := range f.Providers {
			if f.Providers[i].ServesModel(modelID) {
				return &f.Providers[i], nil
			}
		}
		return nil, fmt.Errorf("no provider found serving model %q", modelID)
	}
	return nil, errors.New("either provider name or model ID must be specified")
}
