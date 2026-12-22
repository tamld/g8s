package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

type verifyTransport struct{}

func (verifyTransport) RoundTrip(*http.Request) (*http.Response, error) {
	score := os.Getenv("TEST_JEV_SCORE")
	switch score {
	case "", "offline":
		os.Exit(99) // A deterministic rejection must not reach Jev.
	case "unavailable":
		return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
	}
	body := `{"answers":{"output_quality":{"score":` + score +
		`,"confidence":0.9},"output_authenticity":{"noul":0.01,"confidence":0.8}}}`
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
}

type verifyCase struct {
	name, output, score string
	flags               []string
	exit                int
	action, reason      string
}

func TestReflexVerify(t *testing.T) {
	if i := slices.Index(os.Args, "--"); i >= 0 && os.Getenv("TEST_REFLEX_CHILD") == "1" {
		http.DefaultTransport = verifyTransport{}
		runReflex(os.Args[i+1:])
		os.Exit(0)
	}

	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("G8S_STATE_DIR", dir)
	t.Setenv("G8S_SELECT", "")
	t.Setenv("TYPESAFE_API_KEYS", "")
	t.Setenv("TYPESAFE_API_KEY_FALLBACK", "")
	t.Setenv("TEST_REFLEX_CHILD", "1")
	schema := `{"type":"object","required":["n"],"properties":{"n":{"type":"integer"}}}`
	if err := os.WriteFile(filepath.Join(dir, "schema.json"), []byte(schema), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []verifyCase{
		{"empty", "", "", nil, 1, "reject", "empty"},
		{"space", " \r\n\t", "", nil, 1, "reject", "empty"},
		{"cut JSON", ` {"n":[1,2]`, "", nil, 1, "reject", "JSON"},
		{"cut fence", "here\n```go\nfunc f()", "", nil, 1, "reject", "fence"},
		{"missing second", "one", "", []string{"--expect-contains", "one", "--expect-contains", "two"}, 1, "reject", "missing"},
		{"schema mismatch", `{"n":"1"}`, "", []string{"--expect-schema", "schema.json"}, 1, "reject", "schema"},
		{"offline", "one", "offline", nil, 3, "not_assessed", "key"},
		{"unavailable", "one", "unavailable", []string{"--jsonl"}, 3, "not_assessed", "HTTP 503"},
		{"pass", `{"n":1}`, "2.7", []string{"--expect-schema", "schema.json", "--expect-contains", "n", "--expect-contains", "1"}, 0, "accept", ""},
		{"live reject", "one", "1.5", nil, 1, "reject", "risk"},
		{"zero score", "one", "0", nil, 1, "reject", "risk"},
		{"bad score", "one", "null", nil, 3, "not_assessed", "score"},
		{"text", "one", "5", []string{"--json=false"}, 0, "accept", "jev_risk_score=0.00/5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TEST_JEV_SCORE", tc.score)
			t.Setenv("TYPESAFE_API_KEY", "fake")
			if tc.score == "offline" {
				t.Setenv("TYPESAFE_API_KEY", "")
			}
			args := []string{"-test.run=^TestReflexVerify$", "--", "verify", "--no-enrich", "--output", tc.output}
			cmd := exec.Command(os.Args[0], append(args, tc.flags...)...)
			cmd.Dir = dir
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			out, err := cmd.Output()
			if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != tc.exit {
				t.Fatalf("want exit %d, got %v\n%s%s", tc.exit, err, out, stderr.String())
			}
			if slices.Contains(tc.flags, "--json=false") {
				if !bytes.Contains(out, []byte(tc.reason)) || bytes.Contains(out, []byte("quality")) {
					t.Errorf("unexpected text verdict: %s", out)
				}
				return
			}
			checkVerifyJSON(t, tc, out, stderr.String())
		})
	}
}

func checkVerifyJSON(t *testing.T, tc verifyCase, out []byte, stderr string) {
	t.Helper()
	var env struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(out, &env); err != nil {
		t.Fatalf("decode verdict: %v, %s", err, out)
	}
	data := env.Data
	reason, _ := data["reason"].(string)
	if data["action"] != tc.action || !strings.Contains(reason, tc.reason) || data["is_fallback"] != (tc.exit == 3) {
		t.Fatalf("unexpected verdict: %s", out)
	}
	if tc.exit == 3 && !strings.Contains(stderr, reason) {
		t.Errorf("missing fallback reason on stderr: %q", stderr)
	}
	if _, ok := data["quality"]; ok || strings.Contains(reason, "output quality") {
		t.Errorf("misleading quality claim: %s", out)
	}
	if tc.exit == 0 && data["jev_risk_score"] != 2.3 {
		t.Errorf("want L3 risk 2.3: %s", out)
	}
	if _, ok := data["jev_risk_score"]; ok && (tc.exit == 3 || tc.score == "") {
		t.Errorf("unexpected score without assessment: %s", out)
	}
}
