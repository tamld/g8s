package sandbox

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
)

// A worker executes; it never owns platform configuration or state. CLI
// provider agents write sessions, logs and databases under the operator's
// home (~/.codex, ~/.local/share/opencode, ~/.commandcode). The kernel
// sandbox correctly denies those writes, which kills the agent at startup,
// and allowing them would let a worker rewrite its own platform config.
//
// Instead every attempt of such a provider gets a disposable home under the
// attempt's run dir, seeded with copies of only the files the agent needs to
// authenticate and pick its model. Whatever the agent writes there dies with
// the attempt: the operator's real files are never opened for writing.

// providerHomeSeeds lists, per provider, the home-relative files to copy.
var providerHomeSeeds = map[string][]string{
	"codex":       {".codex/auth.json", ".codex/config.toml"},
	"opencode":    {".local/share/opencode/auth.json", ".config/opencode/opencode.json"},
	"commandcode": {".commandcode/auth.json", ".commandcode/config.json", ".commandcode/providers.json", ".commandcode/settings.json"},
}

// maxProviderSeedBytes bounds each copied file; seeds are small config files.
const maxProviderSeedBytes = 1 << 20

// providerHomeDirName is the per-attempt home directory name.
const providerHomeDirName = "provider-home"

// userHomeDirFn is swappable in tests.
var userHomeDirFn = os.UserHomeDir

// RedirectsProviderHome reports whether providerName gets a per-attempt home.
func RedirectsProviderHome(providerName string) bool {
	_, ok := providerHomeSeeds[strings.ToLower(strings.TrimSpace(providerName))]
	return ok
}

// prepareProviderHome seeds <base>/provider-home for providers listed in
// providerHomeSeeds and returns the env overrides that point the agent at it.
// base is a per-attempt dir the kernel sandbox already allows writes to.
// Other providers get no overrides.
func prepareProviderHome(providerName, base string, argv []string, worktreeDir string) ([]string, error) {
	name := strings.ToLower(strings.TrimSpace(providerName))
	seeds, ok := providerHomeSeeds[name]
	if !ok {
		return nil, nil
	}
	if strings.TrimSpace(base) == "" {
		return nil, fmt.Errorf("sandbox: provider %s needs a per-attempt dir for its home", name)
	}
	realHome, err := userHomeDirFn()
	if err != nil || strings.TrimSpace(realHome) == "" {
		return nil, fmt.Errorf("sandbox: resolve operator home for provider %s: %w", name, err)
	}
	home := filepath.Join(base, providerHomeDirName)
	if err := os.RemoveAll(home); err != nil {
		return nil, fmt.Errorf("sandbox: reset provider home: %w", err)
	}
	if err := os.MkdirAll(home, 0o700); err != nil {
		return nil, fmt.Errorf("sandbox: create provider home: %w", err)
	}
	if err := writeCommitIdentity(realHome, home); err != nil {
		removeAllLogged(home)
		return nil, fmt.Errorf("sandbox: seed commit identity: %w", err)
	}
	rels := slices.Clone(seeds)
	for i := 0; i < len(rels); i++ {
		rel := rels[i]
		if err := copyFilteredSeed(realHome, home, rel); err != nil {
			removeAllLogged(home)
			return nil, fmt.Errorf("sandbox: seed provider home for %s: %w", name, err)
		}
		// opencode configs reference secrets as {file:~/...}; follow those
		// one level so the copied config still resolves inside the home.
		if name == "opencode" && strings.HasSuffix(rel, "opencode.json") {
			rels = append(rels, homeFileRefs(filepath.Join(home, rel))...)
		}
	}
	if name == "opencode" {
		if err := prepareOpenCodeHome(realHome, home, argv, worktreeDir); err != nil {
			removeAllLogged(home)
			return nil, fmt.Errorf("sandbox: write provider home for %s: %w", name, err)
		}
	}
	env := []string{
		"HOME=" + home,
		"XDG_CONFIG_HOME=" + filepath.Join(home, ".config"),
		"XDG_DATA_HOME=" + filepath.Join(home, ".local", "share"),
		"XDG_STATE_HOME=" + filepath.Join(home, ".local", "state"),
		"XDG_CACHE_HOME=" + filepath.Join(home, ".cache"),
	}
	switch name {
	case "codex":
		env = append(env, "CODEX_HOME="+filepath.Join(home, ".codex"))
	case "opencode":
		env = append(env, "USERPROFILE="+home)
		env = append(env, openCodeHomeEnv...)
		copyOpenCodeLogins(realHome, env, argv)
	case "commandcode":
		// Node resolves the home from USERPROFILE on Windows and ignores HOME.
		env = append(env, "USERPROFILE="+home)
	}
	return env, nil
}

// homeFileRefPattern matches opencode {file:~/rel} substitutions.
var homeFileRefPattern = regexp.MustCompile(`\{file:~/([^}\s]+)\}`)

// homeFileRefs returns the home-relative paths a seeded config references.
// Paths that would escape the home (absolute or "..") are dropped.
func homeFileRefs(configPath string) []string {
	data, err := os.ReadFile(configPath)
	if err != nil {
		return nil
	}
	var out []string
	for _, m := range homeFileRefPattern.FindAllStringSubmatch(string(data), -1) {
		rel := filepath.Clean(m[1])
		if filepath.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		out = append(out, rel)
	}
	return out
}

// writeCommitIdentity gives the worker the operator's commit name and e-mail.
// The rest of .gitconfig stays out: it can hold tokens in URLs and start
// programs through hooks, aliases and credential helpers.
func writeCommitIdentity(realHome, home string) error {
	config := filepath.Join(home, ".gitconfig")
	for _, key := range []string{"user.name", "user.email"} {
		read := exec.Command("git", "config", "--global", "--includes", "--get", key)
		read.Env = append(os.Environ(), "HOME="+realHome, "USERPROFILE="+realHome)
		value, err := read.Output()
		if err != nil {
			continue // not set, or no git
		}
		if err := exec.Command("git", "config", "--file", config, key, strings.TrimSpace(string(value))).Run(); err != nil {
			return err
		}
		if err := os.Chmod(config, 0o600); err != nil { // git creates it with the umask
			return err
		}
	}
	return nil
}

// copyFilteredSeed copies one seed and drops the settings a worker must not get.
func copyFilteredSeed(realHome, home, rel string) error {
	dst := filepath.Join(home, rel)
	if err := copyProviderSeed(filepath.Join(realHome, rel), dst); err != nil {
		return err
	}
	data, err := os.ReadFile(dst)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	filtered, err := filterProviderSeed(filepath.ToSlash(rel), data)
	if err != nil {
		return fmt.Errorf("%s: %w", rel, err)
	}
	return os.WriteFile(dst, filtered, 0o600)
}

// copyProviderSeed copies one seed file. A missing source is skipped (the
// agent may authenticate through env keys); any other failure is returned so
// the attempt fails loudly instead of running half-configured.
func copyProviderSeed(src, dst string) error {
	info, err := os.Stat(src)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", filepath.Base(src))
	}
	if info.Size() > maxProviderSeedBytes {
		return fmt.Errorf("%s exceeds %d bytes", filepath.Base(src), maxProviderSeedBytes)
	}
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write(data)
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	return werr
}

// HomeHook observes a disposable provider home just before removal.
type HomeHook func(family, home string) error

func homeCleanup(name, home string, hook HomeHook, cleanup func()) func() {
	return sync.OnceFunc(func() {
		defer cleanup()
		if hook != nil {
			if err := hook(strings.ToLower(strings.TrimSpace(name)), home); err != nil {
				fmt.Fprintf(os.Stderr, "[warn] sandbox: provider home hook: %v\n", err)
			}
		}
	})
}

// TemporaryProviderHome prepares the disposable home for a direct call, which
// has no attempt directory. The caller runs cleanup after the process exits.
func TemporaryProviderHome(providerName string, argv []string, worktreeDir string, hook HomeHook) ([]string, func(), error) {
	if !RedirectsProviderHome(providerName) {
		return nil, func() {}, nil
	}
	base, err := os.MkdirTemp("", "g8s-call-*")
	if err != nil {
		return nil, nil, err
	}
	env, err := prepareProviderHome(providerName, base, argv, worktreeDir)
	if err != nil {
		removeAllLogged(base)
		return nil, nil, err
	}
	return env, homeCleanup(providerName, filepath.Join(base, providerHomeDirName), hook, func() { removeAllLogged(base) }), nil
}
