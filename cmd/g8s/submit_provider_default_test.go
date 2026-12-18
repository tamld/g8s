package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestSubmitNamedProviderWithoutDefault_RefusesForeignModel pins #1066: a
// named provider with no configured or catalog default must be refused at
// submit time instead of inheriting another provider's default model id.
func TestSubmitNamedProviderWithoutDefault_RefusesForeignModel(t *testing.T) {
	binPath := buildG8sBinary(t)
	tempDir := t.TempDir()
	cfgPath := filepath.Join(tempDir, "providers.json")
	cfg := `{"providers":[{"name":"agy","default_model":"gemini-4-hydrogen-high"}]}`
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	envVars := []string{
		"G8S_DB=" + filepath.Join(tempDir, "provider_default.db"),
		"G8S_PROVIDERS_CONFIG=" + cfgPath,
	}

	_, code, raw := runSubmitCLI(t, binPath, envVars,
		"--idempotency-key", "kimi-no-default",
		"--prompt", "Task prompt",
		"--provider", "kimi",
	)
	if code == 0 {
		t.Fatal("expected submit to refuse a provider with no default model")
	}
	if !strings.Contains(raw, "kimi") || !strings.Contains(raw, "has no configured or catalog default model") {
		t.Fatalf("expected no-default refusal, got: %s", raw)
	}
	if strings.Contains(raw, "gemini-4-hydrogen-high") {
		t.Fatalf("foreign agy default leaked into kimi submit: %s", raw)
	}

	// An explicit --model bypasses the default lookup entirely.
	_, _, raw = runSubmitCLI(t, binPath, envVars,
		"--idempotency-key", "kimi-explicit-model",
		"--prompt", "Task prompt",
		"--provider", "kimi",
		"--model", "kimi-k3",
	)
	if strings.Contains(raw, "has no configured or catalog default model") {
		t.Fatalf("explicit --model must not hit the no-default refusal: %s", raw)
	}
}
