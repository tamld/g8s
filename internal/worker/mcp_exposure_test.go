package worker

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tamld/g8s/internal/config"
)

func TestRunOnceRefusesExposedMCPServers(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	path := filepath.Join(home, ".gemini", "config", "mcp_config.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"mcpServers":{"infra":{"command":"x"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, allow := range []bool{false, true} {
		registry := []config.ProviderEntry{{
			Name: "agy", Class: "platform_dispatch", Enforcement: config.EnforcementInProcess, AllowMCP: allow,
		}}
		env := newWorkerEnv(t, nil, WithProviderRegistry(registry))
		submitTask(t, env, "mcp-exposure", 1, map[string]any{"permission": "read_only", "provider": "agy"})
		final, err := env.sup.RunOnce(t.Context(), RunOptions{WorkerID: "worker", LeaseSeconds: 60})
		if err != nil || final == nil {
			t.Fatalf("RunOnce = %+v, %v", final, err)
		}
		spawned := len(env.runner.spawned) > 0
		if spawned != allow {
			t.Fatalf("allow_mcp=%v: provider started = %v; result %s", allow, spawned, final.Result)
		}
		if allow {
			continue
		}
		var result map[string]any
		if err := json.Unmarshal(final.Result, &result); err != nil {
			t.Fatal(err)
		}
		if detail, _ := result["error"].(string); result["code"] != "E_MCP_EXPOSED" || !strings.Contains(detail, "~/.gemini/config/mcp_config.json") {
			t.Fatalf("result = %s", final.Result)
		}
	}
}
