package sandbox

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func fakeOperatorHome(t *testing.T, files map[string]string) string {
	t.Helper()
	home := t.TempDir()
	for rel, body := range files {
		p := filepath.Join(home, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	orig := userHomeDirFn
	userHomeDirFn = func() (string, error) { return home, nil }
	t.Cleanup(func() { userHomeDirFn = orig })
	return home
}

func envValue(env []string, key string) string {
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && k == key {
			return v
		}
	}
	return ""
}

func TestProviderHomeUnknownProviderUntouched(t *testing.T) {
	env, err := prepareProviderHome("custom", t.TempDir(), nil, "")
	if err != nil || env != nil || RedirectsProviderHome("custom") {
		t.Fatalf("env=%v err=%v, want no redirect", env, err)
	}
}

func TestProviderHomeCodexSeedsOnlyAllowlist(t *testing.T) {
	real := fakeOperatorHome(t, map[string]string{
		".codex/auth.json":        `{"OPENAI_API_KEY":"auth"}`,
		".codex/config.toml":      "model = \"m\"\n",
		".codex/sessions/old.log": "history must not be copied",
		".gitconfig":              "[user]\n\tname = Ann\n",
	})
	attemptTmp := t.TempDir()
	env, err := prepareProviderHome("Codex", attemptTmp, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(attemptTmp, providerHomeDirName)
	for _, rel := range []string{".codex/auth.json", ".codex/config.toml", ".gitconfig"} {
		info, err := os.Stat(filepath.Join(home, rel))
		if err != nil {
			t.Fatalf("seed %s missing: %v", rel, err)
		}
		// Windows has no POSIX permission bits; Go reports 0666 there.
		if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
			t.Fatalf("seed %s mode=%v, want 0600", rel, info.Mode().Perm())
		}
	}
	if _, err := os.Stat(filepath.Join(home, ".codex/sessions")); !os.IsNotExist(err) {
		t.Fatal("non-allowlisted state was copied")
	}
	if envValue(env, "HOME") != home || envValue(env, "CODEX_HOME") != filepath.Join(home, ".codex") {
		t.Fatalf("env=%v", env)
	}
	if !strings.HasPrefix(envValue(env, "XDG_DATA_HOME"), home) {
		t.Fatalf("XDG_DATA_HOME escapes the attempt home: %v", env)
	}
	// The agent writes into its copy; the operator's file is unchanged.
	if err := os.WriteFile(filepath.Join(home, ".codex/auth.json"), []byte("refreshed"), 0o600); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(real, ".codex/auth.json")); string(b) != `{"OPENAI_API_KEY":"auth"}` {
		t.Fatalf("operator auth.json changed: %q", b)
	}
}

func TestProviderHomeMissingSeedsAreSkipped(t *testing.T) {
	fakeOperatorHome(t, nil)
	env, err := prepareProviderHome("opencode", t.TempDir(), nil, "")
	if err != nil || envValue(env, "HOME") == "" || envValue(env, "CODEX_HOME") != "" {
		t.Fatalf("env=%v err=%v", env, err)
	}
}

func TestProviderHomeFailsClosed(t *testing.T) {
	fakeOperatorHome(t, map[string]string{".commandcode/auth.json": strings.Repeat("x", maxProviderSeedBytes+1)})
	if _, err := prepareProviderHome("commandcode", "", nil, ""); err == nil {
		t.Fatal("empty attempt tmp dir accepted")
	}
	attemptTmp := t.TempDir()
	if _, err := prepareProviderHome("commandcode", attemptTmp, nil, ""); err == nil {
		t.Fatal("oversize seed accepted")
	}
	if _, err := os.Stat(filepath.Join(attemptTmp, providerHomeDirName)); !os.IsNotExist(err) {
		t.Fatal("partial provider home left behind after failure")
	}
}

func TestPrepareRedirectsProviderHomeAndCleansUp(t *testing.T) {
	fakeOperatorHome(t, map[string]string{".codex/auth.json": `{"OPENAI_API_KEY":"auth"}`})
	runDir := t.TempDir()
	launch, err := Prepare(Config{
		Argv:         []string{"true"},
		RunDir:       runDir,
		StateDir:     t.TempDir(),
		Permission:   "read_only",
		ProviderName: "codex",
		NoSandbox:    true,
		BaseEnv:      []string{"HOME=/operator", "XDG_DATA_HOME=/operator/.local/share", "PATH=/usr/bin"},
	})
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(runDir, providerHomeDirName)
	if strings.HasPrefix(home, launch.TempDir) {
		t.Fatal("provider home under TMPDIR: codex refuses a CODEX_HOME there")
	}
	if envValue(launch.Env, "HOME") != home || envValue(launch.Env, "XDG_DATA_HOME") != filepath.Join(home, ".local", "share") {
		t.Fatalf("launch env still points at the operator home: HOME=%q XDG_DATA_HOME=%q",
			envValue(launch.Env, "HOME"), envValue(launch.Env, "XDG_DATA_HOME"))
	}
	launch.Cleanup()
	if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Fatal("provider home (with credential copies) survived Cleanup")
	}
}

func TestProviderHomeOpencodeFollowsHomeFileRefs(t *testing.T) {
	fakeOperatorHome(t, map[string]string{
		".config/opencode/opencode.json":     `{"providers":{"r":{"settings":{"apiKey":"{file:~/.config/opencode/.secrets/k}"}}},"x":"{file:~/../etc/passwd}"}`,
		".config/opencode/.secrets/k":        "secret",
		".config/opencode/.secrets/unlisted": "not referenced",
	})
	base := t.TempDir()
	if _, err := prepareProviderHome("opencode", base, nil, ""); err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(base, providerHomeDirName)
	if b, err := os.ReadFile(filepath.Join(home, ".config/opencode/.secrets/k")); err != nil || string(b) != "secret" {
		t.Fatalf("referenced secret not seeded: %q %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(home, ".config/opencode/.secrets/unlisted")); !os.IsNotExist(err) {
		t.Fatal("unreferenced file copied")
	}
	if refs := homeFileRefs(filepath.Join(home, ".config/opencode/opencode.json")); len(refs) != 1 {
		t.Fatalf("escaping reference not dropped: %v", refs)
	}
}
