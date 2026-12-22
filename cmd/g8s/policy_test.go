package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestPolicyCLI(t *testing.T) {
	bin := buildG8sBinary(t)
	dir := t.TempDir()
	file := func(name, text string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	policyPath := file("policy.json", `{"version":1,"providers":{"codex":{"forbidden_models":["tiny"]},"api":{"forbidden_models":["tiny"]},"opencode":{"family":"other"}},"reviewer_roles":["verifier"]}`)
	open := file("open.json", `{"version":1,"providers":{"codex":{},"opencode":{}}}`)
	env := append(os.Environ(), "G8S_STATE_DIR="+filepath.Join(dir, "state"), "G8S_DB="+filepath.Join(dir, "cp.db"),
		"G8S_PROVIDERS="+file("providers.json", `{"providers":[{"class":"api_call","name":"api","slots":1,"base_url":"http://127.0.0.1:1/v1","models":[{"id":"tiny"}]}]}`))
	submit := []string{"submit", "--idempotency-key", "k", "--prompt", "p", "--json", "--provider"}
	for _, tc := range []struct {
		name, envPolicy string
		args            []string
		rule            string
	}{
		{"flag", "", append(submit, "codex", "--model", "tiny", "--policy", policyPath), "forbidden-model"},
		{"environment", policyPath, append(submit, "codex", "--model", "tiny"), "forbidden-model"},
		{"a loose flag cannot replace the environment", policyPath, append(submit, "codex", "--model", "tiny", "--policy", open), "forbidden-model"},
		{"self review", policyPath, append(submit, "opencode", "--model", "m", "--role", "verifier", "--author-model", "m", "--author-family", "x"), "reviewer"},
		{"llm-call", policyPath, []string{"llm-call", "--provider", "api", "--model", "tiny", "--prompt", "p", "--json"}, "forbidden-model"},
		{"allowed", policyPath, append(submit, "codex", "--model", "big"), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(bin, tc.args...)
			cmd.Dir = dir
			cmd.Env = append(append([]string{}, env...), "G8S_POLICY="+tc.envPolicy)
			var stderr strings.Builder
			cmd.Stderr = &stderr
			err := cmd.Run()
			if tc.rule == "" {
				if err != nil {
					t.Fatalf("refused: %v\n%s", err, stderr.String())
				}
				return
			}
			var resp struct {
				Data struct {
					Refused struct {
						Rule string `json:"rule"`
					} `json:"refused"`
				} `json:"data"`
				Error struct {
					Code string `json:"code"`
				} `json:"error"`
			}
			if jsonErr := json.Unmarshal([]byte(stderr.String()), &resp); err == nil || jsonErr != nil || resp.Data.Refused.Rule != tc.rule || resp.Error.Code != "E_POLICY_REFUSED" {
				t.Fatalf("err=%v json=%v\n%s", err, jsonErr, stderr.String())
			}
		})
	}
}
