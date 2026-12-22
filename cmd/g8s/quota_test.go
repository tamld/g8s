package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestQuotaGateCLI(t *testing.T) {
	bin := buildG8sBinary(t)
	codexHome := t.TempDir()
	session := filepath.Join(codexHome, "sessions", "2026", "12", "23", "s.jsonl")
	if err := os.MkdirAll(filepath.Dir(session), 0o700); err != nil {
		t.Fatal(err)
	}
	line := fmt.Sprintf(`{"timestamp":%q,"payload":{"rate_limits":{"primary":{"used_percent":80,"window_minutes":300}}}}`, time.Now().UTC().Format(time.RFC3339Nano))
	if err := os.WriteFile(session, []byte(line+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		args string
		exit int
		want string
	}{
		{"--gate codex:5h:95 --need 15", 0, "GO codex 5h"},
		{"--gate codex:5h:95 --need 16", 1, "STOP codex 5h"},
		{"--gate codex:weekly:95", 1, "unknown"},
		{"--gate codex:5h:95 --max-age 1ns", 1, "old"},
		{"--gate commandcode:5h:95", 1, "no usable source"},
		{"--gate nope:5h:95", 2, "no quota probe"},
		{"--gate codex:5h", 2, "want"},
		{"--need 5", 2, "--gate"},
		{"--provider codex", 0, "80.0% used"},
	} {
		cmd := exec.Command(bin, append([]string{"quota"}, strings.Fields(tc.args)...)...)
		cmd.Env = append(os.Environ(), "CODEX_HOME="+codexHome, "G8S_STATE_DIR="+t.TempDir())
		out, err := cmd.CombinedOutput()
		code := 0
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			code = exit.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		if code != tc.exit || !strings.Contains(string(out), tc.want) {
			t.Errorf("quota %s: exit %d, want %d with %q:\n%s", tc.args, code, tc.exit, tc.want, out)
		}
	}
	cmd := exec.Command(bin, "quota", "--gate", "codex:5h:95", "--json")
	cmd.Env = append(os.Environ(), "CODEX_HOME="+codexHome, "G8S_STATE_DIR="+t.TempDir())
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	var env struct {
		Kind string `json:"kind"`
		Data struct {
			Gate struct {
				Go bool `json:"go"`
			} `json:"gate"`
		} `json:"data"`
	}
	if err := json.Unmarshal(out, &env); err != nil || env.Kind != "quota" || !env.Data.Gate.Go {
		t.Fatalf("envelope: %v\n%s", err, out)
	}
}
