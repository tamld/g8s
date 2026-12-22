package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
)

func verifierCLI(t *testing.T) (string, func(int, ...string) string) {
	t.Helper()
	bin := buildG8sBinary(t)
	dir := t.TempDir()
	for _, key := range []string{"HOME", "USERPROFILE", "XDG_CONFIG_HOME", "G8S_STATE_DIR"} {
		t.Setenv(key, dir)
	}
	t.Setenv("G8S_POLICY", "")
	t.Setenv("G8S_PROVIDERS", filepath.Join(dir, "providers.json"))
	return dir, func(code int, args ...string) string {
		t.Helper()
		cmd := exec.Command(bin, args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != code {
			t.Fatalf("%v want exit %d, got %v: %s", args, code, err, out)
		}
		return string(out)
	}
}

func swarmTestServer(t *testing.T, calls *atomic.Int32) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			if _, err := w.Write([]byte(`{"data":[]}`)); err != nil {
				t.Error(err)
			}
			return
		}
		calls.Add(1)
		var req struct {
			Model    string
			Messages []struct{ Content string }
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) == 0 {
			t.Errorf("request: %+v, %v", req, err)
			http.Error(w, "bad request", 400)
			return
		}
		prompt := req.Messages[len(req.Messages)-1].Content
		a := strings.Contains(prompt, "alpha")
		if a == strings.Contains(prompt, "beta") || !strings.HasPrefix(req.Model, "org/") {
			t.Errorf("unexpected packet %+v", req)
		}
		reply := `{"verdict":"pass","claims":[]}`
		if a && req.Model == "org/one" {
			reply = `{"verdict":"flagged","claims":[{"claim":"date","evidence":"June"}]}`
		}
		w.Header().Set("Content-Type", "application/json")
		if _, err := fmt.Fprintf(w, `{"model":%q,"choices":[{"message":{"role":"assistant","content":%q}}],"usage":{"prompt_tokens":20,"completion_tokens":4,"total_tokens":24}}`, req.Model, reply); err != nil {
			t.Error(err)
		}
	}))
}

func TestSwarmVerifyCLI(t *testing.T) {
	dir, run := verifierCLI(t)
	var calls atomic.Int32
	server := swarmTestServer(t, &calls)
	defer server.Close()
	write := func(file, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("providers.json", fmt.Sprintf(`{"version":"1.0","providers":[{"name":"mock","class":"api_call","slots":4,"protocol":"openai","base_url":%q,"allow_unlisted_models":true}]}`, server.URL+"/v1"))
	write("items.jsonl", `{"id":"A","text":"alpha","source":"June"}
{"id":"B","text":"beta","source":"July"}`)
	base := []string{"swarm", "verify", "--items", "items.jsonl"}
	run(2, base...)
	run(2, append(base, "--verifier", "mock/org/one", "--verifier", "mock/org/one")...)
	args := append(base, "--verifier", "mock/org/one", "--verifier", "mock/org/two", "--verifier", "mock/org/three", "--records", "out.jsonl", "--json")
	write("policy.json", `{"version":1,"providers":{"mock":{"forbidden_models":["org/three","three"]}}}`)
	t.Setenv("G8S_POLICY", filepath.Join(dir, "policy.json"))
	if out := run(1, args...); !strings.Contains(out, "forbidden-model") || calls.Load() != 0 {
		t.Fatalf("policy: %s, calls %d", out, calls.Load())
	}
	t.Setenv("G8S_POLICY", "")
	out := run(1, args...)
	var env struct {
		Data struct {
			Decisions []struct{ Item, Decision string }
		}
	}
	if err := json.Unmarshal([]byte(out), &env); err != nil || len(env.Data.Decisions) != 2 || env.Data.Decisions[0].Decision != "flagged" || env.Data.Decisions[1].Decision != "pass" || calls.Load() != 6 {
		t.Fatalf("calls=%d output=%s err=%v", calls.Load(), out, err)
	}
	path := filepath.Join(dir, "out.jsonl")
	info, err := os.Stat(path)
	if err != nil || (runtime.GOOS != "windows" && info.Mode().Perm() != 0o600) {
		t.Fatalf("mode: %v %v", info, err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 6 || !strings.Contains(lines[0], `"input_tokens":20`) {
		t.Fatalf("records: %s", raw)
	}
	write("first", strings.Join(lines[:3], "\n"))
	write("rest", strings.Join(lines[3:], "\n"))
	run(0, "converge", "--records", "first", "rest", "--decide", "majority", "--json")
	human := run(1, "converge", "--records", "out.jsonl")
	if !strings.Contains(human, "flagged") || !strings.Contains(human, "calls=6") || calls.Load() != 6 {
		t.Fatal(human)
	}
	run(2, "converge", "--records", "first", "first")
}
