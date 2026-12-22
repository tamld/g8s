package sandbox

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// A worker that refreshes a copied login can invalidate the operator's own:
// the provider replaces the refresh token, and only the disposable home learns
// the new one. A login that stays valid for this long is therefore copied
// without its refresh token. A login that expires sooner keeps it, because the
// attempt could not finish otherwise.
const loginValidFor = 3 * time.Hour

const openCodeLoginTimeout = 30 * time.Second

// filterCodexLogin removes the refresh token of a ChatGPT login.
func filterCodexLogin(data []byte, now time.Time) ([]byte, error) {
	var login map[string]json.RawMessage
	if err := json.Unmarshal(data, &login); err != nil {
		return nil, fmt.Errorf("parse login: %w", err)
	}
	var tokens map[string]json.RawMessage
	if err := json.Unmarshal(login["tokens"], &tokens); err != nil || tokens == nil {
		return data, nil // API key login
	}
	var access string
	if err := json.Unmarshal(tokens["access_token"], &access); err != nil {
		return data, nil
	}
	if expires, ok := jwtExpiry(access); !ok || expires.Before(now.Add(loginValidFor)) {
		return data, nil
	}
	tokens["refresh_token"] = json.RawMessage(`""`)
	var err error
	if login["tokens"], err = json.Marshal(tokens); err != nil {
		return nil, err
	}
	// codex refreshes a login that it has not refreshed for some days.
	if login["last_refresh"], err = json.Marshal(now.UTC()); err != nil {
		return nil, err
	}
	return json.Marshal(login)
}

func jwtExpiry(token string) (time.Time, bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return time.Time{}, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return time.Time{}, false
	}
	var claims struct {
		Expires int64 `json:"exp"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil || claims.Expires == 0 {
		return time.Time{}, false
	}
	return time.Unix(claims.Expires, 0), true
}

// filterOpenCodeAuthFile removes refresh tokens from the auth.json of opencode
// 1.x, which maps a provider to its login.
func filterOpenCodeAuthFile(data []byte, now time.Time) ([]byte, error) {
	var logins map[string]map[string]any
	if err := json.Unmarshal(data, &logins); err != nil {
		return nil, fmt.Errorf("parse login: %w", err)
	}
	for _, login := range logins {
		dropRefreshToken(login, now)
	}
	return json.Marshal(logins)
}

func dropRefreshToken(login map[string]any, now time.Time) {
	expires, ok := login["expires"].(float64)
	if _, has := login["refresh"]; has && ok && time.UnixMilli(int64(expires)).After(now.Add(loginValidFor)) {
		login["refresh"] = ""
	}
}

// filterOpenCodeLogins removes refresh tokens from an "opencode auth export".
func filterOpenCodeLogins(data []byte, now time.Time) ([]byte, int, error) {
	var logins []map[string]any
	if err := json.Unmarshal(data, &logins); err != nil {
		return nil, 0, fmt.Errorf("parse exported logins: %w", err)
	}
	for _, login := range logins {
		if value, ok := login["value"].(map[string]any); ok {
			dropRefreshToken(value, now)
		}
	}
	out, err := json.Marshal(logins)
	return out, len(logins), err
}

// copyOpenCodeLogins moves logins that opencode 2.x keeps in its database.
// Copying the database would also hand over every past session. A failure is
// not fatal: the operator may use an API key from the environment, and an
// attempt without a login fails with opencode's own message.
func copyOpenCodeLogins(realHome string, homeEnv, argv []string) {
	if _, err := os.Stat(filepath.Join(realHome, ".local", "share", "opencode", "opencode.db")); errors.Is(err, fs.ErrNotExist) {
		return
	}
	program, err := OpenCodeProgram(argv)
	if err != nil {
		log.Printf("[warn] sandbox: opencode logins not copied: %v", err)
		return
	}
	exported, err := runOpenCodeAuth(program, os.Environ(), nil, "export")
	if err != nil {
		log.Printf("[warn] sandbox: opencode auth export: %v", err)
		return
	}
	logins, count, err := filterOpenCodeLogins(exported, time.Now())
	if err == nil && count > 0 {
		_, err = runOpenCodeAuth(program, ScrubEnv(os.Environ(), homeEnv, "opencode", "", "", ""), logins, "import")
	}
	if err != nil {
		log.Printf("[warn] sandbox: opencode auth import: %v", err)
	}
}

// runOpenCodeAuth never returns the command's output in an error: it can hold
// the login.
func runOpenCodeAuth(program []string, env []string, stdin []byte, action string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), openCodeLoginTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, program[0], append(slices.Clone(program[1:]), "auth", action, "--standalone")...)
	cmd.Env = env
	cmd.Dir = os.TempDir()
	cmd.Stdin = bytes.NewReader(stdin)
	cmd.WaitDelay = time.Second
	return cmd.Output()
}
