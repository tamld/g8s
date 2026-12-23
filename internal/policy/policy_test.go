package policy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tamld/g8s/internal/testenv"

	"github.com/tamld/g8s/internal/pathutil"
	"github.com/tamld/g8s/internal/quota"
)

// The test binary is its own pre_submit hook, so no shell is needed.
func TestMain(m *testing.M) {
	switch os.Getenv("POLICY_TEST_HOOK") {
	case "allow", "deny":
		var req Request
		data, err := io.ReadAll(os.Stdin)
		if err != nil || json.Unmarshal(data, &req) != nil {
			os.Exit(3)
		}
		if os.Getenv("POLICY_TEST_HOOK") == "deny" {
			fmt.Fprintf(os.Stderr, "no %s on Fridays", req.Model)
			os.Exit(1)
		}
		os.Exit(0)
	case "hang":
		time.Sleep(time.Minute)
	}
	testenv.Main(m)
}

const testPolicy = `{"version":1,
 "providers":{
  "codex":{"family":"openai","models":["big"],"forbidden_models":["tiny"],"roles":["implementer"],"efforts":["high"],
           "gates":["codex:5h:95","codex:weekly:90"],"need":{"implementer":20}},
  "opencode":{"family":"multi","models":["opencode-go/flash"]}},
 "read_only_roles":["verifier"],"reviewer_roles":["verifier"]}`

func writePolicy(t *testing.T, text string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func ruleOf(err error) string {
	var r *Refusal
	if errors.As(err, &r) {
		return r.Rule
	}
	if err != nil {
		return "other: " + err.Error()
	}
	return ""
}

func TestCheck(t *testing.T) {
	p, err := Load(writePolicy(t, testPolicy))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	used := map[string]float64{quota.Window5h: 75, quota.WindowWeekly: 80}
	c := Checker{Policy: p, Now: func() time.Time { return now }, Quota: func(context.Context, string) (quota.Snapshot, error) {
		s := quota.Snapshot{Source: quota.SourceExact}
		for name, pct := range used {
			s.Windows = append(s.Windows, quota.Window{Name: name, UsedPct: pct, SampledAt: now})
		}
		return s, nil
	}}
	code := Request{Provider: "Codex", Model: "big", Role: "implementer", Permission: "workspace_write", Effort: "high"}
	review := Request{Provider: "opencode", Model: "opencode-go/flash#high", Role: "verifier", Permission: "read_only", AuthorModel: "big", AuthorFamily: "openai"}
	for name, tc := range map[string]struct {
		base   Request
		change func(*Request)
		want   string
	}{
		"approved code":            {code, func(*Request) {}, ""},
		"approved review":          {review, func(*Request) {}, ""},
		"unknown provider":         {code, func(r *Request) { r.Provider = "other" }, RuleProvider},
		"no provider":              {code, func(r *Request) { r.Provider = "" }, RuleProvider},
		"forbidden model":          {code, func(r *Request) { r.Model = "openai/TINY#low" }, RuleForbiddenModel},
		"unapproved model":         {code, func(r *Request) { r.Model = "medium" }, RuleModel},
		"no model":                 {code, func(r *Request) { r.Model = "" }, RuleModel},
		"role":                     {code, func(r *Request) { r.Role = "scout" }, RuleRole},
		"effort":                   {code, func(r *Request) { r.Effort = "" }, RuleEffort},
		"reviewer writes":          {review, func(r *Request) { r.Permission = "workspace_write" }, RuleReadOnlyRole},
		"author missing":           {review, func(r *Request) { r.AuthorModel = "" }, RuleReviewer},
		"reviews itself":           {review, func(r *Request) { r.AuthorModel = "flash" }, RuleReviewer},
		"reviews its own family":   {review, func(r *Request) { r.AuthorFamily = "MULTI" }, RuleReviewer},
		"provider without a gate":  {review, func(*Request) { used[quota.Window5h] = 100 }, ""},
		"no headroom for the need": {code, func(*Request) { used[quota.Window5h] = 76 }, RuleQuota},
		"second gate":              {code, func(*Request) { used[quota.WindowWeekly] = 90 }, RuleQuota},
	} {
		t.Run(name, func(t *testing.T) {
			used[quota.Window5h], used[quota.WindowWeekly] = 75, 80
			req := tc.base
			tc.change(&req)
			if got := ruleOf(c.Check(context.Background(), req)); got != tc.want {
				t.Fatalf("rule = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestLoadRefusesBrokenPolicies(t *testing.T) {
	for name, text := range map[string]string{
		"not json":       `{`,
		"misspelled key": strings.Replace(testPolicy, "forbidden_models", "forbiden_models", 1),
		"version":        strings.Replace(testPolicy, `"version":1`, `"version":2`, 1),
		"no provider":    `{"version":1}`,
		"bad gate":       strings.Replace(testPolicy, "codex:5h:95", "codex:5h", 1),
		"need of zero":   strings.Replace(testPolicy, `"implementer":20`, `"implementer":0`, 1),
		"empty hook":     strings.Replace(testPolicy, `"version":1`, `"version":1,"pre_submit":{"command":[]}`, 1),
		"trailing data":  testPolicy + `{}`,
	} {
		if _, err := Load(writePolicy(t, text)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestAdmitUsesEveryConfiguredPolicy(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("APPDATA", t.TempDir())
	config := pathutil.DefaultConfigDir()
	if err := os.MkdirAll(config, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("G8S_POLICY", "")
	req := Request{Provider: "opencode", Model: "flash", Role: "scout", Permission: "read_only"}
	if err := Admit(context.Background(), Request{}); err != nil {
		t.Fatalf("no policy: %v", err)
	}
	loose := writePolicy(t, `{"version":1,"providers":{"opencode":{}}}`)
	strict := writePolicy(t, `{"version":1,"providers":{"opencode":{"models":["other"]}}}`)
	t.Setenv("G8S_POLICY", loose)
	if err := Admit(context.Background(), req); err != nil {
		t.Fatalf("loose policy: %v", err)
	}
	if got := ruleOf(Admit(WithFile(context.Background(), strict), req)); got != RuleModel {
		t.Fatalf("extra policy: %q", got)
	}
	setting, err := json.Marshal(map[string]string{"policy_file": strict})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(config, "config.json"), setting, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := ruleOf(Admit(context.Background(), req)); got != RuleModel {
		t.Fatalf("the environment replaced the configured policy: %q", got)
	}
	t.Setenv("G8S_POLICY", filepath.Join(config, "missing.json"))
	if got := ruleOf(Admit(context.Background(), req)); got != RulePolicyFile {
		t.Fatalf("missing policy: %q", got)
	}
}

func TestPreSubmitHook(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ mode, command, rule, detail string }{
		{"allow", self, "", ""},
		{"deny", self, RulePreSubmit, "no flash on Fridays"},
		{"hang", self, RulePreSubmit, "did not finish"},
		{"", filepath.Join(t.TempDir(), "missing"), RulePreSubmit, "hook failed"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			t.Setenv("POLICY_TEST_HOOK", tc.mode)
			p := &Policy{Providers: map[string]Provider{"opencode": {}}, PreSubmit: &Hook{Command: []string{tc.command}, TimeoutSeconds: 2}}
			err := Checker{Policy: p}.Check(context.Background(), Request{Provider: "opencode", Model: "flash"})
			if ruleOf(err) != tc.rule || (err != nil && !strings.Contains(err.Error(), tc.detail)) {
				t.Fatalf("got %v", err)
			}
		})
	}
}
