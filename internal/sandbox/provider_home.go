package sandbox

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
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

// commonHomeSeeds are copied for every redirected provider (commit identity).
var commonHomeSeeds = []string{".gitconfig"}

// maxProviderSeedBytes bounds each copied file; seeds are small config files.
const maxProviderSeedBytes = 1 << 20

// providerHomeDirName is the per-attempt home directory name.
const providerHomeDirName = "provider-home"

// userHomeDirFn is swappable in tests.
var userHomeDirFn = os.UserHomeDir

// redirectsProviderHome reports whether providerName gets a per-attempt home.
func redirectsProviderHome(providerName string) bool {
	_, ok := providerHomeSeeds[strings.ToLower(strings.TrimSpace(providerName))]
	return ok
}

// prepareProviderHome seeds <base>/provider-home for providers listed in
// providerHomeSeeds and returns the env overrides that point the agent at it.
// base is a per-attempt dir the kernel sandbox already allows writes to.
// Other providers get no overrides.
func prepareProviderHome(providerName, base string) ([]string, error) {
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
	rels := append(append([]string{}, commonHomeSeeds...), seeds...)
	for i := 0; i < len(rels); i++ {
		rel := rels[i]
		if err := copyProviderSeed(filepath.Join(realHome, rel), filepath.Join(home, rel)); err != nil {
			removeAllLogged(home)
			return nil, fmt.Errorf("sandbox: seed provider home for %s: %w", name, err)
		}
		// opencode configs reference secrets as {file:~/...}; follow those
		// one level so the copied config still resolves inside the home.
		if name == "opencode" && strings.HasSuffix(rel, "opencode.json") {
			rels = append(rels, homeFileRefs(filepath.Join(home, rel))...)
		}
	}
	env := []string{
		"HOME=" + home,
		"XDG_CONFIG_HOME=" + filepath.Join(home, ".config"),
		"XDG_DATA_HOME=" + filepath.Join(home, ".local", "share"),
		"XDG_STATE_HOME=" + filepath.Join(home, ".local", "state"),
		"XDG_CACHE_HOME=" + filepath.Join(home, ".cache"),
	}
	if name == "codex" {
		env = append(env, "CODEX_HOME="+filepath.Join(home, ".codex"))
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
