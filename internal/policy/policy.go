// Package policy holds a supervisor's dispatch rules as data and checks them
// before any work starts. The control plane and every direct-call command use
// Admit, so choosing another entrypoint does not skip a rule.
package policy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/tamld/g8s/internal/quota"
	"github.com/tamld/g8s/internal/settings"
)

// Rule names appear in refusals and are part of the interface.
const (
	RulePolicyFile     = "policy-file"
	RuleProvider       = "unknown-provider"
	RuleForbiddenModel = "forbidden-model"
	RuleModel          = "unapproved-model"
	RuleRole           = "role"
	RuleEffort         = "effort"
	RuleReadOnlyRole   = "read-only-role"
	RuleReviewer       = "reviewer"
	RuleQuota          = "quota"
	RulePreSubmit      = "pre-submit"
)

// RoleDirectCall is the role of a plain model call, which has no worker role.
const RoleDirectCall = "llm-call"

// Code is the error code of every refusal.
const Code = "E_POLICY_REFUSED"

// Refusal is the error returned when a rule blocks a request.
type Refusal struct {
	Rule   string `json:"rule"`
	Detail string `json:"detail"`
}

func (r *Refusal) Error() string { return Code + ": " + r.Rule + ": " + r.Detail }

// Data is the structured form used in CLI envelopes and MCP errors.
func (r *Refusal) Data() map[string]any { return map[string]any{"refused": r} }

func refuse(rule, format string, args ...any) *Refusal {
	return &Refusal{Rule: rule, Detail: fmt.Sprintf(format, args...)}
}

// Request is what the rules see. It is also the JSON a pre_submit hook reads
// from standard input.
type Request struct {
	Entrypoint   string   `json:"entrypoint"`
	Provider     string   `json:"provider"`
	Model        string   `json:"model"`
	Role         string   `json:"role"`
	Permission   string   `json:"permission"`
	Effort       string   `json:"effort,omitempty"`
	AuthorModel  string   `json:"author_model,omitempty"`
	AuthorFamily string   `json:"author_family,omitempty"`
	AddDirs      []string `json:"add_dirs,omitempty"`
	Prompt       string   `json:"prompt"`
}

// Provider holds the rules for one provider. An empty list allows everything.
type Provider struct {
	Family          string             `json:"family,omitempty"`
	Models          []string           `json:"models,omitempty"`
	ForbiddenModels []string           `json:"forbidden_models,omitempty"`
	Roles           []string           `json:"roles,omitempty"`
	Efforts         []string           `json:"efforts,omitempty"`
	Gates           []string           `json:"gates,omitempty"`
	Need            map[string]float64 `json:"need,omitempty"` // role -> points of the first gate's window
}

// Policy is a policy file. A provider that is not listed is refused.
type Policy struct {
	Version       int                 `json:"version"`
	Providers     map[string]Provider `json:"providers"`
	ReadOnlyRoles []string            `json:"read_only_roles,omitempty"`
	ReviewerRoles []string            `json:"reviewer_roles,omitempty"`
	PreSubmit     *Hook               `json:"pre_submit,omitempty"`
}

// Hook is an exec hook for site rules. It is started without a shell.
type Hook struct {
	Command        []string `json:"command"`
	TimeoutSeconds int      `json:"timeout_seconds,omitempty"`
}

// Load reads a policy file. Unknown fields are errors: a misspelled rule must
// not turn into no rule.
func Load(path string) (*Policy, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var p Policy
	if err := dec.Decode(&p); err != nil {
		return nil, fmt.Errorf("parse policy %s: %w", path, err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("parse policy %s: trailing data", path)
	}
	if err := p.validate(); err != nil {
		return nil, fmt.Errorf("policy %s: %w", path, err)
	}
	return &p, nil
}

func (p *Policy) validate() error {
	if p.Version != 1 {
		return fmt.Errorf("version is %d, want 1", p.Version)
	}
	if len(p.Providers) == 0 {
		return errors.New("providers is empty")
	}
	for name, rules := range p.Providers {
		for _, spec := range rules.Gates {
			if _, err := quota.ParseGate(spec); err != nil {
				return fmt.Errorf("provider %s: %w", name, err)
			}
		}
		if len(rules.Need) > 0 && len(rules.Gates) == 0 {
			return fmt.Errorf("provider %s: need has no gate", name)
		}
		for role, need := range rules.Need {
			if !(need > 0 && need <= 100) {
				return fmt.Errorf("provider %s: need for %s must be above 0 and at most 100", name, role)
			}
		}
	}
	if p.PreSubmit != nil && (len(p.PreSubmit.Command) == 0 || p.PreSubmit.TimeoutSeconds < 0) {
		return errors.New("pre_submit needs a command and a timeout that is not negative")
	}
	return nil
}

// Checker evaluates one policy. Quota is replaceable in tests.
type Checker struct {
	Policy *Policy
	Quota  func(ctx context.Context, provider string) (quota.Snapshot, error)
	Now    func() time.Time
}

// Check returns a *Refusal for the first rule that blocks the request. Cheap
// rules run first; the hook runs last and sees only acceptable requests.
func (c Checker) Check(ctx context.Context, req Request) error {
	name, rules, ok := c.Policy.provider(req.Provider)
	if !ok {
		return refuse(RuleProvider, "provider %q is not in the policy", req.Provider)
	}
	for _, check := range []func(Request, Provider) *Refusal{checkModel, checkLists, c.Policy.checkRoles} {
		if r := check(req, rules); r != nil {
			return r
		}
	}
	if err := c.checkQuota(ctx, name, req, rules); err != nil {
		return err
	}
	if c.Policy.PreSubmit != nil {
		return c.Policy.PreSubmit.run(ctx, req)
	}
	return nil
}

func (p *Policy) provider(name string) (string, Provider, bool) {
	for key, rules := range p.Providers {
		if strings.EqualFold(key, strings.TrimSpace(name)) {
			return key, rules, true
		}
	}
	return "", Provider{}, false
}

func containsFold(list []string, value string) bool {
	return slices.ContainsFunc(list, func(item string) bool { return strings.EqualFold(item, value) })
}

// bareModel removes the parts that CLIs add to a model id: "provider/" before
// it and "#variant" after it.
func bareModel(id string) string {
	id, _, _ = strings.Cut(strings.ToLower(strings.TrimSpace(id)), "#")
	return id[strings.LastIndex(id, "/")+1:]
}

func containsModel(list []string, model string) bool {
	return slices.ContainsFunc(list, func(item string) bool { return bareModel(item) == bareModel(model) })
}

func checkModel(req Request, rules Provider) *Refusal {
	if containsModel(rules.ForbiddenModels, req.Model) {
		return refuse(RuleForbiddenModel, "model %q is forbidden for %s", req.Model, req.Provider)
	}
	if len(rules.Models) > 0 && !containsModel(rules.Models, req.Model) {
		return refuse(RuleModel, "model %q is not approved for %s (approved: %s)", req.Model, req.Provider, strings.Join(rules.Models, ", "))
	}
	return nil
}

func checkLists(req Request, rules Provider) *Refusal {
	if len(rules.Roles) > 0 && !containsFold(rules.Roles, req.Role) {
		return refuse(RuleRole, "%s may not take role %q (allowed: %s)", req.Provider, req.Role, strings.Join(rules.Roles, ", "))
	}
	if len(rules.Efforts) > 0 && !containsFold(rules.Efforts, req.Effort) {
		return refuse(RuleEffort, "effort %q is not allowed for %s (allowed: %s)", req.Effort, req.Provider, strings.Join(rules.Efforts, ", "))
	}
	return nil
}

func (p *Policy) checkRoles(req Request, rules Provider) *Refusal {
	if containsFold(p.ReadOnlyRoles, req.Role) && req.Permission == "workspace_write" {
		return refuse(RuleReadOnlyRole, "role %q is read-only and cannot use workspace_write", req.Role)
	}
	if !containsFold(p.ReviewerRoles, req.Role) {
		return nil
	}
	switch {
	case req.AuthorModel == "" || req.AuthorFamily == "":
		return refuse(RuleReviewer, "role %q must name the author of the work (author_model and author_family)", req.Role)
	case bareModel(req.AuthorModel) == bareModel(req.Model):
		return refuse(RuleReviewer, "model %q would review its own work", req.Model)
	case strings.EqualFold(req.AuthorFamily, rules.Family):
		return refuse(RuleReviewer, "reviewer and author are both from family %q", rules.Family)
	}
	return nil
}

func (c Checker) checkQuota(ctx context.Context, name string, req Request, rules Provider) error {
	for i, spec := range rules.Gates {
		gate, err := quota.ParseGate(spec)
		if err != nil {
			return refuse(RulePolicyFile, "%v", err)
		}
		if i == 0 {
			gate.Need = rules.Need[strings.ToLower(req.Role)]
		}
		snap, err := c.Quota(ctx, gate.Provider)
		if err != nil {
			return refuse(RuleQuota, "%s: %v", name, err)
		}
		if d := gate.Check(snap, c.Now()); !d.Go {
			return refuse(RuleQuota, "%s", d.Reason)
		}
	}
	return nil
}

// Files lists the policies that apply to this process: G8S_POLICY and the
// setting policy_file. Both apply when both are set, so an environment variable
// can add rules but cannot replace the configured ones.
func Files() ([]string, error) {
	var files []string
	if path := strings.TrimSpace(os.Getenv("G8S_POLICY")); path != "" {
		files = append(files, path)
	}
	mgr, err := settings.NewManager("")
	if err != nil {
		return nil, fmt.Errorf("read settings: %w", err)
	}
	value, ok := mgr.Get("policy_file")
	if !ok || value == nil {
		return files, nil
	}
	path, ok := value.(string)
	if !ok || strings.TrimSpace(path) == "" {
		return nil, errors.New("setting policy_file must be a path")
	}
	return append(files, path), nil
}

type extraFileKey struct{}

// WithFile adds a policy file for the calls that use the returned context. The
// path travels in the context because requests are decoded from HTTP bodies: a
// remote caller must not be able to name a file on this machine.
func WithFile(ctx context.Context, path string) context.Context {
	if strings.TrimSpace(path) == "" {
		return ctx
	}
	return context.WithValue(ctx, extraFileKey{}, path)
}

// Admit checks a request against every policy of this process and the one added
// with WithFile. Without a policy everything is admitted. A policy that cannot
// be read refuses everything.
func Admit(ctx context.Context, req Request) error {
	files, err := Files()
	if err != nil {
		return refuse(RulePolicyFile, "%v", err)
	}
	if path, ok := ctx.Value(extraFileKey{}).(string); ok {
		files = append(files, path)
	}
	slices.Sort(files)
	for _, file := range slices.Compact(files) {
		p, err := Load(file)
		if err != nil {
			return refuse(RulePolicyFile, "%v", err)
		}
		env := quota.HostEnv()
		check := Checker{Policy: p, Now: env.Now, Quota: func(ctx context.Context, provider string) (quota.Snapshot, error) {
			return quota.Read(ctx, env, provider)
		}}
		if err := check.Check(ctx, req); err != nil {
			return err
		}
	}
	return nil
}
