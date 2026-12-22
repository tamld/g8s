package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/tamld/g8s/internal/controlplane"
	"github.com/tamld/g8s/internal/pathutil"
)

func TestReportErrorWritesToConfiguredWriter(t *testing.T) {
	var buf bytes.Buffer
	reportError(errors.New("boom"), &buf)
	want := fmt.Sprintf("%s: boom", AppName)
	if !strings.Contains(buf.String(), want) {
		t.Fatalf("reportError output = %q, want it to contain %q", buf.String(), want)
	}
}

func TestDatabasePathHonorsEnvOverride(t *testing.T) {
	override := filepath.Join(t.TempDir(), "custom", "gatekeepers.db")
	t.Setenv("G8S_DB", override)

	got, err := databasePath()
	if err != nil {
		t.Fatalf("databasePath() error = %v", err)
	}
	if got != override {
		t.Fatalf("databasePath() = %q, want env override %q", got, override)
	}
}

func TestDatabasePathDefaultsToHomeStateDirectory(t *testing.T) {
	t.Setenv("G8S_DB", "")

	got, err := databasePath()
	if err != nil {
		t.Fatalf("databasePath() error = %v", err)
	}
	want := pathutil.DefaultDatabasePath()
	if got != want {
		t.Fatalf("databasePath() = %q, want %q", got, want)
	}
	if info, err := os.Stat(filepath.Dir(got)); err != nil || !info.IsDir() {
		t.Fatalf("parent directory of default path was not created 0700: stat err=%v", err)
	}
}

func TestDatabasePathCreatesParentDirectoriesWithRestrictedPermissions(t *testing.T) {
	root := t.TempDir()
	nested := filepath.Join(root, "deep", "nested")
	t.Setenv("G8S_DB", filepath.Join(nested, "g8s.db"))

	if _, err := databasePath(); err != nil {
		t.Fatalf("databasePath() error = %v", err)
	}
	info, err := os.Stat(nested)
	if err != nil {
		t.Fatalf("stat nested dir: %v", err)
	}
	if runtime.GOOS != "windows" {
		if perm := info.Mode().Perm(); perm&0o077 != 0 {
			t.Fatalf("created directory perms = %o, want no group/other access", perm)
		}
	}
}

type stringFlagAccumulator interface {
	String() string
	Set(string) error
}

func TestPathFlagsAccumulatesRepeatedValuesInOrder(t *testing.T) {
	var paths pathFlags

	for _, p := range []string{"/tmp/alpha", "/tmp/beta", "/tmp/gamma"} {
		if err := paths.Set(p); err != nil {
			t.Fatalf("Set(%q) error = %v", p, err)
		}
	}
	if paths.String() != "/tmp/alpha,/tmp/beta,/tmp/gamma" {
		t.Fatalf("String() = %q, want comma-joined ordered list", paths.String())
	}
	if len([]string(paths)) != 3 {
		t.Fatalf("len(paths) = %d, want 3", len([]string(paths)))
	}
	var _ stringFlagAccumulator = &paths
}

func TestPrintUsageMentionsEveryLiveCommand(t *testing.T) {
	usage := captureUsage(t)
	commands := []string{
		"submit", "get", "resume", "tasks", "cancel", "lineage", "children",
		"receipt", "doctor", "init", "config", "completion", "service",
		"analyze", "vault", "worker", "mcp", "roles", "permissions", "providers", "llm-call",
		"version", "orchestrate", "orchestrate-aic", "supervisor-metrics",
		"brief-issue", "brief-consume", "cleanup-worktrees", "cleanup", "migrate", "status",
		"update", "uninstall",
	}
	for _, cmd := range commands {
		if !strings.Contains(usage, cmd) {
			t.Errorf("usage text missing live command %q", cmd)
		}
	}
}

// captureUsage redirects stdout while printUsage runs so the advertised
// command surface can be asserted without spawning a subprocess.
func captureUsage(t *testing.T) string {
	t.Helper()

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	done := make(chan []byte, 1)
	go func() {
		b, _ := io.ReadAll(r)
		done <- b
	}()

	orig := os.Stdout
	os.Stdout = w
	printUsage()
	os.Stdout = orig
	if err := w.Close(); err != nil {
		t.Fatalf("close writer: %v", err)
	}

	out := <-done
	_ = r.Close()
	return string(out)
}

func TestSubmitHelp(t *testing.T) {
	binPath := buildG8sBinary(t)
	cmd := exec.Command(binPath, "submit", "--help")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("submit --help failed: %v\nOutput: %s", err, string(out))
	}
	output := string(out)
	if strings.Contains(output, `"kind":"error"`) || strings.Contains(output, "E_USAGE") {
		t.Fatalf("submit --help returned error envelope:\n%s", output)
	}
	if !strings.Contains(output, "idempotency-key") || !strings.Contains(output, "prompt") {
		t.Fatalf("submit --help output missing expected flag definitions:\n%s", output)
	}
}

func TestAllSubcommandsHelp(t *testing.T) {
	binPath := buildG8sBinary(t)
	subcommands := []string{
		"version",
		"roles",
		"permissions",
		"providers",
		"llm-call",
		"submit",
		"get",
		"resume",
		"tasks",
		"cancel",
		"lineage",
		"children",
		"receipt",
		"doctor",
		"init",
		"config",
		"completion",
		"service",
		"worker",
		"analyze",
		"vault",
		"orchestrate",
		"orchestrate-aic",
		"supervisor-metrics",
		"brief-issue",
		"brief-consume",
		"cleanup-worktrees",
		"cleanup",
		"status",
		"state",
		"migrate",
		"converge",
		"sleep",
		"wake",
		"mcp",
	}

	for _, sub := range subcommands {
		t.Run(sub, func(t *testing.T) {
			cmd := exec.Command(binPath, sub, "--help")
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%s --help failed: %v\nOutput: %s", sub, err, string(out))
			}
			output := string(out)
			if strings.Contains(output, `"kind":"error"`) || strings.Contains(output, "E_USAGE") {
				t.Fatalf("%s --help returned error envelope:\n%s", sub, output)
			}
			if len(strings.TrimSpace(output)) == 0 {
				t.Fatalf("%s --help returned empty output", sub)
			}
		})
	}
}

func TestSubmitAndWorkerE2E(t *testing.T) {
	binPath := buildG8sBinary(t)
	tempDir := t.TempDir()
	stateDir := filepath.Join(tempDir, "state")
	configDir := filepath.Join(tempDir, "config")
	_ = os.MkdirAll(stateDir, 0o700)
	_ = os.MkdirAll(configDir, 0o700)

	// Mock provider configuration that outputs valid success JSON
	providersPath := filepath.Join(configDir, "providers.json")
	mockArgs := `["sh", "-c", "echo '{\"status\":\"succeeded\"}'"]`
	if runtime.GOOS == "windows" {
		mockCmd := filepath.Join(tempDir, "mock_success.cmd")
		if err := os.WriteFile(mockCmd, []byte("@echo off\r\necho {\"status\":\"succeeded\"}\r\n"), 0o755); err != nil {
			t.Fatalf("write mock success: %v", err)
		}
		mockArgs = fmt.Sprintf(`[%s]`, strconv.Quote(filepath.ToSlash(mockCmd)))
	}
	providerJSON := fmt.Sprintf(`{
  "version": "1.0",
  "providers": [
    {
      "name": "mock-success",
      "class": "platform_dispatch",
      "enforcement": "in-process",
      "models": [{"id": "gemini-3.8-flash-high"}],
      "args": %s
    }
  ]
}`, mockArgs)
	if err := os.WriteFile(providersPath, []byte(providerJSON), 0o600); err != nil {
		t.Fatalf("write mock providers: %v", err)
	}

	envVars := append(os.Environ(),
		"G8S_STATE_DIR="+stateDir,
		"G8S_PROVIDERS="+providersPath,
	)

	// 1. Submit a task
	submitCmd := exec.Command(binPath, "submit", "--idempotency-key", "e2e-task-1", "--prompt", "inspect repo", "--model", "gemini-3.8-flash-high", "--json")
	submitCmd.Env = envVars
	submitOut, err := submitCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("submit failed: %v\nOutput: %s", err, string(submitOut))
	}

	var submitEnv struct {
		Data struct {
			TaskID string `json:"task_id"`
			State  string `json:"state"`
		} `json:"data"`
	}
	if err := json.Unmarshal(submitOut, &submitEnv); err != nil {
		t.Fatalf("unmarshal submit output: %v\nOutput: %s", err, string(submitOut))
	}
	if submitEnv.Data.TaskID == "" {
		t.Fatalf("empty task_id in submit response: %s", string(submitOut))
	}
	taskID := submitEnv.Data.TaskID

	// 2. Run worker --once (should claim and execute)
	workerCmd := exec.Command(binPath, "worker", "--once", "--json")
	workerCmd.Env = envVars
	workerOut, err := workerCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("worker failed: %v\nOutput: %s", err, string(workerOut))
	}

	// 3. Inspect task via g8s get - should be WORKER_COMPLETED
	getCmd := exec.Command(binPath, "get", taskID, "--json")
	getCmd.Env = envVars
	getOut, err := getCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("get failed: %v\nOutput: %s", err, string(getOut))
	}

	var getEnv struct {
		Data struct {
			TaskID string `json:"task_id"`
			State  string `json:"state"`
		} `json:"data"`
	}
	if err := json.Unmarshal(getOut, &getEnv); err != nil {
		t.Fatalf("unmarshal get output: %v\nOutput: %s", err, string(getOut))
	}
	if getEnv.Data.State != "WORKER_COMPLETED" {
		t.Fatalf("task state = %q, want WORKER_COMPLETED\nGet output: %s\nWorker output: %s", getEnv.Data.State, string(getOut), string(workerOut))
	}

	// 4. Supervisor accepts result via controlplane Store
	dbPath := filepath.Join(stateDir, "g8s.db")
	store, err := controlplane.NewControlPlane(dbPath, nil)
	if err != nil {
		t.Fatalf("open controlplane: %v", err)
	}
	defer store.Close()

	// Verify task exists before accepting
	task, err := store.GetTask(context.Background(), taskID)
	if err != nil {
		t.Fatalf("GetTask before accept: %v", err)
	}
	if task == nil {
		t.Fatalf("task %s not found in controlplane", taskID)
	}
	t.Logf("Task state before accept: %s", task.State)

	if err := store.AcceptResult(context.Background(), taskID, "supervisor-e2e"); err != nil {
		t.Fatalf("AcceptResult: %v", err)
	}

	// 5. Verify final state is SUPERVISOR_ACCEPTED
	getCmd2 := exec.Command(binPath, "get", taskID, "--json")
	getCmd2.Env = envVars
	getOut2, err := getCmd2.CombinedOutput()
	if err != nil {
		t.Fatalf("get failed: %v\nOutput: %s", err, string(getOut2))
	}
	var getEnv2 struct {
		Data struct {
			TaskID string `json:"task_id"`
			State  string `json:"state"`
		} `json:"data"`
	}
	if err := json.Unmarshal(getOut2, &getEnv2); err != nil {
		t.Fatalf("unmarshal get output: %v\nOutput: %s", err, string(getOut2))
	}
	if getEnv2.Data.State != "SUPERVISOR_ACCEPTED" {
		t.Fatalf("task state = %q, want SUPERVISOR_ACCEPTED\nGet output: %s", getEnv2.Data.State, string(getOut2))
	}

	errMockArgs := `["sh", "-c", "echo '{\"v\":1,\"kind\":\"error\",\"cmd\":\"g8s\",\"error\":{\"code\":\"E_USAGE\",\"message\":\"unknown command \\\"--prompt-file\\\"\"}}'"]`
	if runtime.GOOS == "windows" {
		errMockCmd := filepath.Join(tempDir, "mock_err.cmd")
		if err := os.WriteFile(errMockCmd, []byte("@echo off\r\necho {\"v\":1,\"kind\":\"error\",\"cmd\":\"g8s\",\"error\":{\"code\":\"E_USAGE\",\"message\":\"unknown command \\\"--prompt-file\\\"\"}}\r\n"), 0o755); err != nil {
			t.Fatalf("write mock err cmd: %v", err)
		}
		errMockArgs = fmt.Sprintf(`[%s]`, strconv.Quote(filepath.ToSlash(errMockCmd)))
	}
	errProviderJSON := fmt.Sprintf(`{
  "version": "1.0",
  "providers": [
    {
      "name": "mock-error-envelope",
      "class": "platform_dispatch",
      "enforcement": "in-process",
      "models": [{"id": "gemini-3.8-flash-high"}],
      "args": %s
    }
  ]
}`, errMockArgs)
	if err := os.WriteFile(providersPath, []byte(errProviderJSON), 0o600); err != nil {
		t.Fatalf("write err mock providers: %v", err)
	}

	// Submit second task
	submitCmd2 := exec.Command(binPath, "submit", "--idempotency-key", "e2e-task-2", "--prompt", "failing prompt", "--model", "gemini-3.8-flash-high", "--json")
	submitCmd2.Env = envVars
	submitOut2, err := submitCmd2.CombinedOutput()
	if err != nil {
		t.Fatalf("submit2 failed: %v\nOutput: %s", err, string(submitOut2))
	}

	var submitEnv2 struct {
		Data struct {
			TaskID string `json:"task_id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(submitOut2, &submitEnv2); err != nil {
		t.Fatalf("unmarshal submit2 output: %v", err)
	}
	taskID2 := submitEnv2.Data.TaskID

	// Run worker --once (child exits 0, but stdout is error envelope -> must fail)
	workerCmd2 := exec.Command(binPath, "worker", "--once", "--json")
	workerCmd2.Env = envVars
	_ = workerCmd2.Run() // worker may exit non-zero when task fails, which is expected

	// Verify task 2 is WORKER_COMPLETED (worker completed execution)
	getCmd3 := exec.Command(binPath, "get", taskID2, "--json")
	getCmd3.Env = envVars
	getOut3, err := getCmd3.CombinedOutput()
	if err != nil {
		t.Fatalf("get3 failed: %v\nOutput: %s", err, string(getOut3))
	}

	var getEnv3 struct {
		Data struct {
			TaskID string `json:"task_id"`
			State  string `json:"state"`
		} `json:"data"`
	}
	if err := json.Unmarshal(getOut3, &getEnv3); err != nil {
		t.Fatalf("unmarshal get3 output: %v", err)
	}
	if getEnv3.Data.State != "WORKER_COMPLETED" {
		t.Fatalf("task state = %q, want WORKER_COMPLETED", getEnv3.Data.State)
	}

	// Supervisor rejects result (anti-success-theater)
	if err := store.RejectResult(context.Background(), taskID2, "supervisor-e2e", "error envelope in stdout", ""); err != nil {
		t.Fatalf("RejectResult: %v", err)
	}

	// Verify final state is SUPERVISOR_REJECTED
	getCmd4 := exec.Command(binPath, "get", taskID2, "--json")
	getCmd4.Env = envVars
	getOut4, err := getCmd4.CombinedOutput()
	if err != nil {
		t.Fatalf("get4 failed: %v\nOutput: %s", err, string(getOut4))
	}

	var getEnv4 struct {
		Data struct {
			TaskID    string  `json:"task_id"`
			State     string  `json:"state"`
			LastError *string `json:"last_error"`
		} `json:"data"`
	}
	if err := json.Unmarshal(getOut4, &getEnv4); err != nil {
		t.Fatalf("unmarshal get4 output: %v", err)
	}
	if getEnv4.Data.State == "SUCCEEDED" {
		t.Fatalf("anti-success-theater violation: task state is SUCCEEDED despite error envelope on stdout")
	}
	if getEnv4.Data.State != "SUPERVISOR_REJECTED" {
		t.Fatalf("task state = %q, want SUPERVISOR_REJECTED", getEnv4.Data.State)
	}
	if getEnv4.Data.LastError == nil || !strings.Contains(*getEnv4.Data.LastError, "unknown command") {
		msg := "<nil>"
		if getEnv4.Data.LastError != nil {
			msg = *getEnv4.Data.LastError
		}
		t.Fatalf("expected last_error to mention 'unknown command', got %q", msg)
	}
}

func TestExitCodeSubmitBadArgs(t *testing.T) {
	binPath := buildG8sBinary(t)
	cmd := exec.Command(binPath, "submit")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected submit with no args to fail, but succeeded with output: %s", string(out))
	}
	exitErr, ok := err.(*exec.ExitError)
	if !ok {
		t.Fatalf("expected ExitError, got %T: %v", err, err)
	}
	if exitErr.ExitCode() != 2 {
		t.Fatalf("expected exit code 2 on bad submit args, got %d\nOutput: %s", exitErr.ExitCode(), string(out))
	}
}

func TestExitCodeGetBadId(t *testing.T) {
	binPath := buildG8sBinary(t)
	tempDir := t.TempDir()
	dbPath := filepath.Join(tempDir, "test.db")
	cmd := exec.Command(binPath, "get", "nonexistent-task-id-12345")
	cmd.Env = append(cmd.Environ(), "G8S_DB="+dbPath)
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected get nonexistent to fail, but succeeded with output: %s", string(out))
	}
	exitErr, ok := err.(*exec.ExitError)
	if !ok {
		t.Fatalf("expected ExitError, got %T: %v", err, err)
	}
	if exitErr.ExitCode() != 1 {
		t.Fatalf("expected exit code 1 on get nonexistent, got %d\nOutput: %s", exitErr.ExitCode(), string(out))
	}
}

func TestExitCodeVersion(t *testing.T) {
	binPath := buildG8sBinary(t)
	cmd := exec.Command(binPath, "--version")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("expected g8s --version to exit 0, got error: %v\nOutput: %s", err, string(out))
	}
}

func TestExitCodeWorkerOnceFailed(t *testing.T) {
	binPath := buildG8sBinary(t)
	tempDir := t.TempDir()
	stateDir := filepath.Join(tempDir, "state")
	configDir := filepath.Join(tempDir, "config")
	_ = os.MkdirAll(stateDir, 0o700)
	_ = os.MkdirAll(configDir, 0o700)

	providersPath := filepath.Join(configDir, "providers.json")
	failMockArgs := `["sh", "-c", "echo '{\"v\":1,\"kind\":\"error\",\"cmd\":\"g8s\",\"error\":{\"code\":\"E_USAGE\",\"message\":\"task failed deliberate\"}}'"]`
	if runtime.GOOS == "windows" {
		failMockCmd := filepath.Join(tempDir, "mock_fail.cmd")
		if err := os.WriteFile(failMockCmd, []byte("@echo off\r\necho {\"v\":1,\"kind\":\"error\",\"cmd\":\"g8s\",\"error\":{\"code\":\"E_USAGE\",\"message\":\"task failed deliberate\"}}\r\n"), 0o755); err != nil {
			t.Fatalf("write mock fail cmd: %v", err)
		}
		failMockArgs = fmt.Sprintf(`[%s]`, strconv.Quote(filepath.ToSlash(failMockCmd)))
	}
	providerJSON := fmt.Sprintf(`{
  "version": "1.0",
  "providers": [
    {
      "name": "mock-error-envelope",
      "class": "platform_dispatch",
      "enforcement": "in-process",
      "models": [{"id": "gemini-3.8-flash-high"}],
      "args": %s
    }
  ]
}`, failMockArgs)
	if err := os.WriteFile(providersPath, []byte(providerJSON), 0o600); err != nil {
		t.Fatalf("write err mock providers: %v", err)
	}

	envVars := append(os.Environ(),
		"G8S_STATE_DIR="+stateDir,
		"G8S_PROVIDERS="+providersPath,
	)

	submitCmd := exec.Command(binPath, "submit", "--idempotency-key", "worker-fail-task", "--prompt", "test fail", "--model", "gemini-3.8-flash-high", "--json")
	submitCmd.Env = envVars
	if out, err := submitCmd.CombinedOutput(); err != nil {
		t.Fatalf("submit failed: %v\nOutput: %s", err, string(out))
	}

	workerCmd := exec.Command(binPath, "worker", "--once", "--json")
	workerCmd.Env = envVars
	out, err := workerCmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected worker --once to exit 1 on FAILED task, but got exit 0\nOutput: %s", string(out))
	}
	exitErr, ok := err.(*exec.ExitError)
	if !ok {
		t.Fatalf("expected ExitError, got %T: %v", err, err)
	}
	if exitErr.ExitCode() != 1 {
		t.Fatalf("expected exit code 1 from worker --once on FAILED task, got %d\nOutput: %s", exitErr.ExitCode(), string(out))
	}
}

func TestNoColorInPipe(t *testing.T) {
	binPath := buildG8sBinary(t)
	tempDir := t.TempDir()
	dbPath := filepath.Join(tempDir, "test.db")
	envVars := append(os.Environ(), "G8S_DB="+dbPath)

	// 1. Submit with --json through pipe (exec.Command pipes stdout by default)
	submitCmd := exec.Command(binPath, "submit", "--idempotency-key", "no-color-task", "--prompt", "test ansi", "--model", "gemini-3.8-flash-high", "--json")
	submitCmd.Env = envVars
	submitOut, err := submitCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("submit failed: %v\nOutput: %s", err, string(submitOut))
	}
	if bytes.Contains(submitOut, []byte("\033")) || bytes.Contains(submitOut, []byte("\x1b")) {
		t.Fatalf("submit --json output contains ANSI escape codes:\n%q", string(submitOut))
	}

	// 2. Doctor output through pipe
	docCmd := exec.Command(binPath, "doctor")
	docCmd.Env = envVars
	docOut, _ := docCmd.CombinedOutput()
	if bytes.Contains(docOut, []byte("\033")) || bytes.Contains(docOut, []byte("\x1b")) {
		t.Fatalf("doctor piped output contains ANSI escape codes:\n%q", string(docOut))
	}
}

func TestSubmitPromptFromFile(t *testing.T) {
	binPath := buildG8sBinary(t)
	tempDir := t.TempDir()
	dbPath := filepath.Join(tempDir, "test.db")
	envVars := append(os.Environ(), "G8S_DB="+dbPath)

	promptFile := filepath.Join(tempDir, "prompt.txt")
	promptContent := "prompt loaded from file content"
	if err := os.WriteFile(promptFile, []byte(promptContent), 0o600); err != nil {
		t.Fatalf("write prompt file: %v", err)
	}

	submitCmd := exec.Command(binPath, "submit", "--idempotency-key", "file-prompt-task", "--prompt-file", promptFile, "--model", "gemini-3.8-flash-high", "--json")
	submitCmd.Env = envVars
	submitOut, err := submitCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("submit with --prompt-file failed: %v\nOutput: %s", err, string(submitOut))
	}

	var submitEnv struct {
		Data struct {
			TaskID string `json:"task_id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(submitOut, &submitEnv); err != nil {
		t.Fatalf("unmarshal submit output: %v", err)
	}
	if submitEnv.Data.TaskID == "" {
		t.Fatalf("expected non-empty task_id in response: %s", string(submitOut))
	}

	// Verify task in DB has the file prompt
	getCmd := exec.Command(binPath, "get", submitEnv.Data.TaskID, "--json")
	getCmd.Env = envVars
	getOut, err := getCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("get task failed: %v\nOutput: %s", err, string(getOut))
	}
	if !strings.Contains(string(getOut), promptContent) {
		t.Fatalf("expected get task payload to contain %q, got: %s", promptContent, string(getOut))
	}
}

func TestSubmitPromptFromStdin(t *testing.T) {
	binPath := buildG8sBinary(t)
	tempDir := t.TempDir()
	dbPath := filepath.Join(tempDir, "test.db")
	envVars := append(os.Environ(), "G8S_DB="+dbPath)

	promptContent := "prompt piped through stdin stream"
	submitCmd := exec.Command(binPath, "submit", "--idempotency-key", "stdin-prompt-task", "--model", "gemini-3.8-flash-high", "--json")
	submitCmd.Env = envVars
	submitCmd.Stdin = strings.NewReader(promptContent)
	submitOut, err := submitCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("submit with stdin prompt failed: %v\nOutput: %s", err, string(submitOut))
	}

	var submitEnv struct {
		Data struct {
			TaskID string `json:"task_id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(submitOut, &submitEnv); err != nil {
		t.Fatalf("unmarshal submit output: %v", err)
	}
	if submitEnv.Data.TaskID == "" {
		t.Fatalf("expected non-empty task_id in response: %s", string(submitOut))
	}

	// Verify task in DB has the stdin prompt
	getCmd := exec.Command(binPath, "get", submitEnv.Data.TaskID, "--json")
	getCmd.Env = envVars
	getOut, err := getCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("get task failed: %v\nOutput: %s", err, string(getOut))
	}
	if !strings.Contains(string(getOut), promptContent) {
		t.Fatalf("expected get task payload to contain %q, got: %s", promptContent, string(getOut))
	}
}

func TestSubmitPromptFileError(t *testing.T) {
	binPath := buildG8sBinary(t)
	tempDir := t.TempDir()
	dbPath := filepath.Join(tempDir, "test.db")
	envVars := append(os.Environ(), "G8S_DB="+dbPath)

	submitCmd := exec.Command(binPath, "submit", "--idempotency-key", "file-prompt-task", "--prompt-file", "/nonexistent/path/to/prompt.txt", "--model", "gemini-3.8-flash-high", "--json")
	submitCmd.Env = envVars
	out, err := submitCmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected submit with nonexistent prompt file to fail, but got exit 0\nOutput: %s", string(out))
	}
	exitErr, ok := err.(*exec.ExitError)
	if !ok {
		t.Fatalf("expected ExitError, got %T: %v", err, err)
	}
	if exitErr.ExitCode() != 1 {
		t.Fatalf("expected exit code 1 on nonexistent prompt-file IO error, got %d\nOutput: %s", exitErr.ExitCode(), string(out))
	}
}

func TestVersionStamp(t *testing.T) {
	binPath := buildG8sBinary(t)

	// 1. Text output
	cmd := exec.Command(binPath, "--version")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("g8s --version failed: %v\nOutput: %s", err, string(out))
	}
	output := string(out)
	if !strings.Contains(output, "g8s version") && !strings.Contains(output, Version) {
		t.Fatalf("version output missing version string:\n%s", output)
	}
	if !strings.Contains(output, "commit:") {
		t.Fatalf("version output missing commit stamp:\n%s", output)
	}
	if !strings.Contains(output, "built:") {
		t.Fatalf("version output missing build stamp:\n%s", output)
	}

	// 2. JSON output
	jsonCmd := exec.Command(binPath, "version", "--json")
	jsonOut, err := jsonCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("g8s version --json failed: %v\nOutput: %s", err, string(jsonOut))
	}
	var env struct {
		Data struct {
			Version   string `json:"version"`
			Commit    string `json:"commit"`
			BuildTime string `json:"build_time"`
		} `json:"data"`
	}
	if err := json.Unmarshal(jsonOut, &env); err != nil {
		t.Fatalf("unmarshal version json failed: %v\nOutput: %s", err, string(jsonOut))
	}
	if env.Data.Version != Version {
		t.Fatalf("expected version %q, got %q", Version, env.Data.Version)
	}
	if env.Data.Commit == "" {
		t.Fatalf("expected non-empty commit in version JSON data")
	}
	if env.Data.BuildTime == "" {
		t.Fatalf("expected non-empty build_time in version JSON data")
	}
}

func TestStderrFailureOutput(t *testing.T) {
	binPath := buildG8sBinary(t)
	tempDir := t.TempDir()
	dbPath := filepath.Join(tempDir, "test.db")
	envVars := append(os.Environ(), "G8S_DB="+dbPath)

	tests := []struct {
		name           string
		args           []string
		env            []string
		wantExitCode   int
		wantStderrCont string
		wantNoStdout   bool
	}{
		{
			name:           "submit no args text mode -> envelope to stderr",
			args:           []string{"submit", "--json=false"},
			env:            envVars,
			wantExitCode:   2,
			wantStderrCont: `kind": "error`,
			wantNoStdout:   true,
		},
		{
			name:           "submit no args json mode -> envelope to stderr",
			args:           []string{"submit"},
			env:            envVars,
			wantExitCode:   2,
			wantStderrCont: `kind": "error`,
			wantNoStdout:   true,
		},
		{
			name:           "get nonexistent text mode -> envelope error to stderr",
			args:           []string{"get", "nonexistent-123", "--json=false"},
			env:            envVars,
			wantExitCode:   1,
			wantStderrCont: `kind": "error`,
			wantNoStdout:   true,
		},
		{
			name:           "get nonexistent json mode -> envelope to stderr",
			args:           []string{"get", "nonexistent-123", "--json"},
			env:            envVars,
			wantExitCode:   1,
			wantStderrCont: `kind": "error`,
			wantNoStdout:   true,
		},
		{
			name:           "unknown command text mode -> envelope error to stderr",
			args:           []string{"notacommand", "--json=false"},
			env:            envVars,
			wantExitCode:   2,
			wantStderrCont: `kind": "error`,
			wantNoStdout:   true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(binPath, tc.args...)
			cmd.Env = tc.env

			var stdoutBuf, stderrBuf bytes.Buffer
			cmd.Stdout = &stdoutBuf
			cmd.Stderr = &stderrBuf

			err := cmd.Run()
			exitCode := 0
			if exitErr, ok := err.(*exec.ExitError); ok {
				exitCode = exitErr.ExitCode()
			}

			if exitCode != tc.wantExitCode {
				t.Fatalf("exit code: got %d, want %d\nstdout: %s\nstderr: %s", exitCode, tc.wantExitCode, stdoutBuf.String(), stderrBuf.String())
			}

			stderr := stderrBuf.String()
			stdout := stdoutBuf.String()

			if tc.wantStderrCont != "" && !strings.Contains(stderr, tc.wantStderrCont) {
				t.Fatalf("stderr missing %q:\nstderr: %s\nstdout: %s", tc.wantStderrCont, stderr, stdout)
			}
			if tc.wantNoStdout && strings.TrimSpace(stdout) != "" {
				t.Fatalf("expected empty stdout but got: %q\nstderr: %s", stdout, stderr)
			}
		})
	}
}
