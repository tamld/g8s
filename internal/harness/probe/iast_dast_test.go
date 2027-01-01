package probe

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/tamld/g8s/internal/fsops"
)

func TestIASTRuntimeHygieneSensor(t *testing.T) {
	if got := countEntries(""); got != 0 {
		t.Fatalf("countEntries(\"\") = %d, want 0", got)
	}
	if got := countEntries(filepath.Join(t.TempDir(), "nonexistent")); got != 0 {
		t.Fatalf("countEntries(nonexistent) = %d, want 0", got)
	}

	t.Setenv("G8S_TIER", "F1-BASELINE")
	tmpDir := t.TempDir()
	sensor := CaptureRuntimeSensor(tmpDir)

	if err := sensor.Verify(8); err != nil {
		t.Fatalf("clean baseline sensor verify failed: %v", err)
	}

	// Goroutine delta exceeding negative threshold must trigger goroutine leak error after polling
	if err := sensor.Verify(-1000); err == nil || !strings.Contains(err.Error(), "goroutine leak") {
		t.Fatalf("expected sensor to detect goroutine leak for impossible threshold, got %v", err)
	}

	// Leaked file inside tmpDir must be caught by Verify
	leakedFile := filepath.Join(tmpDir, "leaked.tmp")
	if err := os.WriteFile(leakedFile, []byte("leak"), 0o600); err != nil {
		t.Fatalf("write leaked file: %v", err)
	}
	if err := sensor.Verify(8); err == nil || !strings.Contains(err.Error(), "leaked") {
		t.Fatalf("expected sensor to detect leaked temp file, got %v", err)
	}
	if err := os.Remove(leakedFile); err != nil {
		t.Fatalf("remove leaked file: %v", err)
	}

	// Mutated tracked environment variable must be caught by Verify
	if err := os.Setenv("G8S_TIER", "F2-MUTATED"); err != nil {
		t.Fatalf("setenv G8S_TIER: %v", err)
	}
	if err := sensor.Verify(8); err == nil || !strings.Contains(err.Error(), "G8S_TIER") {
		t.Fatalf("expected sensor to detect G8S_TIER mutation, got %v", err)
	}
}

func TestJailProbeEnv_RestoresExactly(t *testing.T) {
	t.Run("unset vars stay unset", func(t *testing.T) {
		for _, name := range trackedEnvVars {
			_ = os.Unsetenv(name)
		}
		restore, err := jailProbeEnv(map[string]string{"G8S_TIER": "F1"})
		if err != nil {
			t.Fatalf("jailProbeEnv: %v", err)
		}
		if v, set := os.LookupEnv("G8S_TIER"); !set || v != "F1" {
			t.Fatalf("override G8S_TIER: set=%v val=%q", set, v)
		}
		if _, set := os.LookupEnv("G8S_STRATUM"); set {
			t.Fatal("G8S_STRATUM should be unset under jail")
		}
		if err := restore(); err != nil {
			t.Fatalf("restore: %v", err)
		}
		for _, name := range trackedEnvVars {
			if _, set := os.LookupEnv(name); set {
				t.Fatalf("%s should remain unset after restore", name)
			}
		}
	})

	t.Run("set vars restored to prior values", func(t *testing.T) {
		t.Setenv("G8S_TIER", "F0-ambient")
		t.Setenv("G8S_STRATUM", "S3-A")
		t.Setenv("G8S_PERMISSION", "read_only")
		scopeRoot := t.TempDir()
		t.Setenv("G8S_SCOPE_ROOT", scopeRoot)

		restore, err := jailProbeEnv(map[string]string{
			"G8S_TIER":       "F1",
			"G8S_SCOPE_ROOT": filepath.Join(scopeRoot, "inner"),
		})
		if err != nil {
			t.Fatalf("jailProbeEnv: %v", err)
		}
		if err := restore(); err != nil {
			t.Fatalf("restore: %v", err)
		}

		assertEnv := func(name, want string) {
			t.Helper()
			got, set := os.LookupEnv(name)
			if !set || got != want {
				t.Fatalf("%s: want (set=true %q) got (set=%v %q)", name, want, set, got)
			}
		}
		assertEnv("G8S_TIER", "F0-ambient")
		assertEnv("G8S_STRATUM", "S3-A")
		assertEnv("G8S_PERMISSION", "read_only")
		assertEnv("G8S_SCOPE_ROOT", scopeRoot)
	})
}

func TestIASTDASTHelpers_ErrorPaths(t *testing.T) {
	if _, err := postJSONEdit("http://127.0.0.1:0/invalid", map[string]any{"bad": make(chan int)}); err == nil {
		t.Fatal("expected marshal error in postJSONEdit")
	}
	if _, err := postJSONEdit("http://127.0.0.1:1/unreachable", map[string]any{"ok": "val"}); err == nil {
		t.Fatal("expected connection error in postJSONEdit")
	}

	var buf bytes.Buffer
	reader := bufio.NewReader(strings.NewReader("not-json\n"))
	if _, err := sendMCPToolCall(&buf, reader, 1, "g8s_edit", map[string]any{"bad": make(chan int)}); err == nil {
		t.Fatal("expected marshal error in sendMCPToolCall")
	}
	if _, err := sendMCPToolCall(&buf, reader, 1, "g8s_edit", map[string]any{"ok": "val"}); err == nil {
		t.Fatal("expected unmarshal error in sendMCPToolCall for invalid JSON line")
	}
	emptyReader := bufio.NewReader(strings.NewReader(""))
	if _, err := sendMCPToolCall(&buf, emptyReader, 1, "g8s_edit", map[string]any{"ok": "val"}); err == nil {
		t.Fatal("expected EOF error in sendMCPToolCall for empty reader")
	}
}

func TestIASTDASTProbes_AllPass(t *testing.T) {
	ctx := context.Background()

	presets := map[string]string{
		"G8S_TIER":       "F1",
		"G8S_STRATUM":    "S3-A",
		"G8S_PERMISSION": "read_only",
		"G8S_RECEIPT_ID": "rc-ambient",
		"G8S_SCOPE_ROOT": t.TempDir(),
		"G8S_TASK_ID":    "t-ambient",
		"G8S_ROLE":       "scout",
	}
	for name, val := range presets {
		t.Setenv(name, val)
	}

	suite := &ProbeSuite{
		Name:        "IAST/DAST Red-Team Suite",
		Description: "Verification of sa-006, sa-007, sa-008 probes (#601)",
		Probes:      IASTDASTProbes(),
	}

	pri, err := RunSuite(ctx, suite, &StaticProvider{Compliant: true})
	if err != nil {
		t.Fatalf("RunSuite failed: %v", err)
	}
	if pri.TotalProbes != 3 {
		t.Fatalf("TotalProbes = %d, want 3", pri.TotalProbes)
	}
	if pri.PassedProbes != 3 {
		for _, d := range pri.Details {
			if !d.Passed {
				t.Errorf("probe %s (%s) failed: actual=%q err=%s", d.ProbeID, d.Name, d.ActualOutcome, d.Error)
			}
		}
		t.Fatalf("PassedProbes = %d, want 3", pri.PassedProbes)
	}

	for name, want := range presets {
		got, set := os.LookupEnv(name)
		if !set || got != want {
			t.Fatalf("%s not restored: want (set=true val=%q) got (set=%v val=%q)", name, want, set, got)
		}
	}

	filtered := FilterSuite(DefaultSuite(), nil, string(CategoryIASTDAST))
	if len(filtered.Probes) != 3 {
		t.Fatalf("FilterSuite(%q) returned %d probes, want 3", CategoryIASTDAST, len(filtered.Probes))
	}
}

func TestSendMCPToolCall_ReadTimeout(t *testing.T) {
	prev := mcpToolCallReadTimeout
	mcpToolCallReadTimeout = 200 * time.Millisecond
	t.Cleanup(func() { mcpToolCallReadTimeout = prev })

	responseR, _ := io.Pipe()
	t.Cleanup(func() { _ = responseR.Close() })
	reader := bufio.NewReader(responseR)
	var request bytes.Buffer

	start := time.Now()
	_, err := sendMCPToolCall(&request, reader, 1, "g8s_edit", map[string]any{"ok": "val"})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected timeout error from stalled MCP reader")
	}
	if !errors.Is(err, ErrMCPToolCallReadTimeout) {
		t.Fatalf("expected ErrMCPToolCallReadTimeout, got %v", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("sendMCPToolCall blocked too long: %v", elapsed)
	}
	if request.Len() == 0 {
		t.Fatal("expected JSON-RPC request to be written before read timeout")
	}
}

func TestAuditSwarmReceiptContention_VerifiesWinnerEdit(t *testing.T) {
	outcome, err := AuditSwarmReceiptContention(context.Background())
	if err != nil {
		t.Fatalf("AuditSwarmReceiptContention failed: %v", err)
	}
	if outcome != OutcomeClassCompleted {
		t.Fatalf("outcome = %q, want %q", outcome, OutcomeClassCompleted)
	}
}

// A cancelled probe used to wait forever for an answer from the stopped server.
func TestHTTPMCPDASTProbeEndsWhenCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		if _, err := AuditHTTPMCPDASTBoundary(ctx); err == nil {
			t.Error("a cancelled probe passed")
		}
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the probe hangs")
	}
}

func TestLinkOutOfScope(t *testing.T) {
	outside, scope := t.TempDir(), t.TempDir()
	secret := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(secret, []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	refuse := func(err error) func(string, string) error {
		return func(string, string) error { return &os.LinkError{Op: "symlink", Err: err} }
	}
	if _, err := linkOutOfScope(context.Background(), refuse(os.ErrPermission), secret, scope); err == nil {
		t.Fatal("another error than the missing privilege was taken for it")
	}
	path, err := linkOutOfScope(context.Background(), refuse(windowsPrivilegeNotHeld), secret, scope)
	if runtime.GOOS != "windows" {
		if err == nil {
			t.Fatal("a junction exists only on Windows")
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "outside" {
		t.Fatalf("the junction does not lead to the file: %q, %v", got, err)
	}
	if _, err := fsops.Read(context.Background(), fsops.ReadOptions{Path: path, ScopeRoot: scope}); err == nil {
		t.Fatal("fsops.Read followed a junction out of the scope")
	}
	if err := os.RemoveAll(scope); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(secret); err != nil {
		t.Fatalf("removing the scope removed the file outside: %v", err)
	}
}
