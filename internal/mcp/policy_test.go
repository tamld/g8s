package mcp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tamld/g8s/internal/controlplane"
)

// Every MCP tool that starts work must answer with the policy's rule.
func TestMCPToolsApplyPolicy(t *testing.T) {
	s, _, _, _ := newTestServer(t)
	dir := t.TempDir()
	store, err := controlplane.NewControlPlane(filepath.Join(dir, "cp.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	s.cp = store
	s.prober = fakeResolver{}
	policyPath, providersPath := filepath.Join(dir, "policy.json"), filepath.Join(dir, "providers.json")
	for path, text := range map[string]string{
		policyPath:    `{"version":1,"providers":{"codex":{"forbidden_models":["tiny"]},"api":{"forbidden_models":["tiny"]}}}`,
		providersPath: `{"providers":[{"class":"api_call","name":"api","slots":1,"base_url":"http://127.0.0.1:1/v1","models":[{"id":"tiny"}]}]}`,
	} {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("G8S_POLICY", policyPath)
	t.Setenv("G8S_PROVIDERS_CONFIG", providersPath)
	for tool, tc := range map[string]struct {
		args map[string]any
		rule string
	}{
		"g8s_submit":   {map[string]any{"idempotency_key": "k", "payload": map[string]any{"prompt": "p", "provider": "codex", "model": "tiny"}, "model": "big", "add_dirs": []string{"."}}, "forbidden-model"},
		"g8s_llm_call": {map[string]any{"provider": "api", "model": "tiny", "prompt": "p"}, "forbidden-model"},
		"g8s_dispatch": {map[string]any{"prompt": "p", "add_dirs": []string{dir}}, "unknown-provider"},
	} {
		_, rpcErr := callTool(t, s, tool, tc.args)
		if rpcErr == nil {
			t.Errorf("%s: accepted", tool)
			continue
		}
		data, err := json.Marshal(rpcErr.Data)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(data), `"refused":{"rule":"`+tc.rule+`"`) {
			t.Errorf("%s: %s %s", tool, rpcErr.Message, data)
		}
	}
}

type fakeResolver struct{}

func (fakeResolver) Resolve(string) (string, error) { return "agy", nil }
