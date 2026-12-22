package dispatch

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"
)

func makeResolver(files map[string]bool, which map[string]string, env map[string]string, home, platform string) ResolveOptions {
	return ResolveOptions{
		EnvLookup: func(key string) (string, bool) {
			value, ok := env[key]
			return value, ok
		},
		Platform: platform,
		Home:     home,
		Which: func(name string) (string, error) {
			match, ok := which[name]
			if !ok {
				return "", errors.New("exec: not found")
			}
			return match, nil
		},
		Exists: func(path string) bool {
			return files[path]
		},
	}
}

func TestResolveExplicitBeatsEnvAndPath(t *testing.T) {
	opts := makeResolver(
		map[string]bool{"/opt/explicit/agy": true, "/opt/env/agy": true},
		map[string]string{"agy": "/usr/bin/agy"},
		map[string]string{"AGY_BIN": "/opt/env/agy"},
		"/home/u",
		"linux",
	)
	resolved, err := ResolveBinary("/opt/explicit/agy", opts)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resolved != "/opt/explicit/agy" {
		t.Fatalf("expected explicit path, got %q", resolved)
	}
}

func TestResolveEnvOverrideUsedWithoutExplicit(t *testing.T) {
	opts := makeResolver(
		map[string]bool{"/opt/env/agy": true},
		map[string]string{"agy": "/usr/bin/agy"},
		map[string]string{"AGY_BIN": "/opt/env/agy"},
		"/home/u",
		"linux",
	)
	resolved, err := ResolveBinary("", opts)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resolved != "/opt/env/agy" {
		t.Fatalf("expected AGY_BIN override, got %q", resolved)
	}
}

func TestResolvePATHLookupFallback(t *testing.T) {
	opts := makeResolver(
		map[string]bool{},
		map[string]string{"agy": "/usr/local/bin/agy"},
		nil,
		"/home/u",
		"linux",
	)
	resolved, err := ResolveBinary("", opts)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resolved != "/usr/local/bin/agy" {
		t.Fatalf("expected PATH match, got %q", resolved)
	}
}

func TestSuffixCandidates(t *testing.T) {
	tests := []struct {
		name      string
		reference string
		platform  string
		want      []string
	}{
		{
			name:      "non-windows platform",
			reference: "agy",
			platform:  "linux",
			want:      []string{"agy"},
		},
		{
			name:      "windows platform with existing suffix",
			reference: "agy.exe",
			platform:  "windows",
			want:      []string{"agy.exe"},
		},
		{
			name:      "windows platform without suffix",
			reference: "agy",
			platform:  "windows",
			want:      []string{"agy", "agy.exe", "agy.cmd", "agy.bat"},
		},
		{
			name:      "windows platform with different case existing suffix",
			reference: "agy.CMD",
			platform:  "windows",
			want:      []string{"agy.CMD"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := suffixCandidates(tt.reference, tt.platform)
			if len(got) != len(tt.want) {
				t.Fatalf("got %d candidates, want %d", len(got), len(tt.want))
			}
			for i, v := range got {
				if v != tt.want[i] {
					t.Errorf("candidate %d = %q, want %q", i, v, tt.want[i])
				}
			}
		})
	}
}

func TestResolveWindowsSuffixExpansion(t *testing.T) {
	opts := makeResolver(
		map[string]bool{"/tools/agy.cmd": true},
		nil,
		nil,
		`C:\Users\u`,
		"windows",
	)
	resolved, err := ResolveBinary("/tools/agy", opts)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resolved != "/tools/agy.cmd" {
		t.Fatalf("expected .cmd expansion, got %q", resolved)
	}
}

func TestResolveWindowsSuffixOrderExePreferred(t *testing.T) {
	opts := makeResolver(
		map[string]bool{"/t/agy.exe": true, "/t/agy.cmd": true, "/t/agy.bat": true},
		nil,
		nil,
		"",
		"windows",
	)
	resolved, _ := ResolveBinary("/t/agy", opts)
	if resolved != "/t/agy.exe" {
		t.Fatalf("expected .exe first, got %q", resolved)
	}
}

func TestResolveHomeFallbacksOrderedUnix(t *testing.T) {
	opts := makeResolver(
		map[string]bool{
			"/home/u/.local/bin/agy":                 true,
			"/home/u/AppData/Local/Programs/agy/agy": true,
		},
		nil,
		nil,
		"/home/u",
		"linux",
	)
	resolved, err := ResolveBinary("", opts)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resolved != "/home/u/.local/bin/agy" {
		t.Fatalf("expected first home fallback, got %q", resolved)
	}
}

func TestResolveHomeFallbackWindowsNPMCmd(t *testing.T) {
	winOpts := makeResolver(
		map[string]bool{"C:/Users/u/AppData/Roaming/npm/agy.cmd": true},
		nil,
		nil,
		"C:/Users/u",
		"windows",
	)
	resolved, err := ResolveBinary("", winOpts)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resolved != "C:/Users/u/AppData/Roaming/npm/agy.cmd" {
		t.Fatalf("expected npm agy.cmd fallback, got %q", resolved)
	}
}

func TestResolveTildeExpansion(t *testing.T) {
	opts := makeResolver(
		map[string]bool{"/home/u/bin/agy": true},
		nil,
		nil,
		"/home/u",
		"linux",
	)
	resolved, err := ResolveBinary("~/bin/agy", opts)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resolved != "/home/u/bin/agy" {
		t.Fatalf("expected expanded tilde path, got %q", resolved)
	}
}

func TestResolveNotFoundReturnsError(t *testing.T) {
	opts := makeResolver(nil, nil, nil, "", "linux")
	_, err := ResolveBinary("", opts)
	if err == nil || !strings.Contains(err.Error(), "AGY binary not found") {
		t.Fatalf("expected not-found error, got %v", err)
	}
}

func TestBuildCommandDefaultSandboxAndArgs(t *testing.T) {
	cmd := BuildCommand(CommandOptions{
		Binary:  "/usr/bin/agy",
		Prompt:  "do things",
		Model:   "Gemini 3.8 Flash (High)",
		Timeout: "5m0s",
		AddDirs: []string{"~/work", "/tmp/x"},
		Home:    "/home/u",
	})
	want := []string{
		"/usr/bin/agy",
		"--prompt", "do things",
		"--model", "Gemini 3.8 Flash (High)",
		"--print-timeout", "5m0s",
		"--sandbox",
		"--add-dir", "/home/u/work",
		"--add-dir", "/tmp/x",
	}
	if strings.Join(cmd, "|") != strings.Join(want, "|") {
		t.Fatalf("argv mismatch:\n got: %v\nwant: %v", cmd, want)
	}
}

func TestBuildCommandSkipPermissionsKeepsSandbox(t *testing.T) {
	cmd := BuildCommand(CommandOptions{
		Binary:          "/agy",
		Prompt:          "p",
		Model:           "m",
		Timeout:         "1s",
		SkipPermissions: true,
	})
	joined := strings.Join(cmd, " ")
	if !strings.Contains(joined, "--dangerously-skip-permissions") {
		t.Fatal("missing --dangerously-skip-permissions")
	}
	if !strings.Contains(joined, "--sandbox") {
		t.Fatal("--sandbox must stay enabled by default alongside skip-permissions")
	}
}

func TestBuildCommandNoSandboxOmitsFlags(t *testing.T) {
	cmd := BuildCommand(CommandOptions{
		Binary:    "/agy",
		Prompt:    "p",
		Model:     "m",
		Timeout:   "1s",
		NoSandbox: true,
	})
	for _, arg := range cmd {
		if arg == "--sandbox" || arg == "--dangerously-skip-permissions" {
			t.Fatalf("unexpected flag %q with NoSandbox", arg)
		}
	}
}

func TestDetectIgnoresNegativeInstruction(t *testing.T) {
	violations := DetectReadOnlyContractViolations(
		"Do not run wiki.py reflect. Also avoid git push entirely.\ngit status was clean.",
		"",
	)
	if len(violations) != 0 {
		t.Fatalf("expected zero violations, got %+v", violations)
	}
}

func TestDetectSessionLogSideEffectWithSnippetEscaping(t *testing.T) {
	violations := DetectReadOnlyContractViolations(
		"context line\nSession logged to log.md\ntail line",
		"",
	)
	if len(violations) != 1 {
		t.Fatalf("expected one violation, got %+v", violations)
	}
	if violations[0].Type != "wiki_reflect_side_effect" {
		t.Fatalf("wrong type %q", violations[0].Type)
	}
	if strings.Contains(violations[0].Snippet, "\n") {
		t.Fatalf("snippet newlines must be escaped: %q", violations[0].Snippet)
	}
	if !strings.Contains(violations[0].Snippet, "Session logged") {
		t.Fatalf("snippet lost evidence: %q", violations[0].Snippet)
	}
}

func TestDetectWikiMutationShapes(t *testing.T) {
	commandHits := DetectReadOnlyContractViolations("$ uv run python wiki.py claim task-9", "")
	if len(commandHits) != 1 || commandHits[0].Type != "wiki_mutation_command" {
		t.Fatalf("expected wiki_mutation_command, got %+v", commandHits)
	}
	reportHits := DetectReadOnlyContractViolations("I ran wiki.py write notes/x.md", "")
	if len(reportHits) != 1 || reportHits[0].Type != "wiki_mutation_report" {
		t.Fatalf("expected wiki_mutation_report, got %+v", reportHits)
	}
}

func TestDetectMultipleClassesOrdered(t *testing.T) {
	stdout := "note written:out.md\n[main abc123457] ship it"
	violations := DetectReadOnlyContractViolations(stdout, "")
	if len(violations) != 2 {
		t.Fatalf("expected two violations, got %+v", violations)
	}
	if violations[0].Type != "wiki_write_side_effect" || violations[1].Type != "git_commit_side_effect" {
		t.Fatalf("unexpected class order: %+v", violations)
	}
}

func TestSanitizePostgresURL(t *testing.T) {
	got := SanitizeOutput("conn: postgresql://user:password@db.example.com/sales done")
	want := "conn: postgresql://<REDACTED> done"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestSanitizeGenericCredentialsAndBackticks(t *testing.T) {
	got := SanitizeOutput("mysql://alice:hunter2@host:3306/db")
	want := "mysql://<REDACTED>:<REDACTED>@host:3306/db"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
	gotBacktick := SanitizeOutput("run specifically `rm -rf /tmp/secrets` now")
	wantBacktick := "run specifically `<REDACTED>` now"
	if gotBacktick != wantBacktick {
		t.Fatalf("got %q want %q", gotBacktick, wantBacktick)
	}
}

func TestSanitizeKeywordSentence(t *testing.T) {
	// Standalone "password" word should NOT be redacted (no assignment)
	got := SanitizeOutput("The password should be rotated.")
	want := "The password should be rotated."
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}

	// But "password=value" SHOULD be redacted
	got = SanitizeOutput("password=secret123")
	want = "password=<REDACTED>"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}

	// And "password: value" SHOULD be redacted
	got = SanitizeOutput("password: secret123")
	want = "password=<REDACTED>"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}

	// JSONL with password_hash should NOT be corrupted
	got = SanitizeOutput(`{"password_hash": "abc123"}`)
	want = `{"password_hash": "abc123"}`
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestCaptureUnderLimitPassthrough(t *testing.T) {
	raw := []byte("small output")
	if got := CaptureBounded(raw, MaxCaptureBytes); got != "small output" {
		t.Fatalf("got %q", got)
	}
}

func TestCaptureOversizeTruncatesWithMarker(t *testing.T) {
	raw := bytes.Repeat([]byte("a"), MaxCaptureBytes+1024*1024)
	got := CaptureBounded(raw, MaxCaptureBytes)
	if !strings.Contains(got, TruncationMarker) {
		t.Fatal("missing truncation marker")
	}
	if want := MaxCaptureBytes + len(TruncationMarker); len(got) != want {
		t.Fatalf("bounded length %d, want %d", len(got), want)
	}
	if !strings.HasPrefix(got, "aaa") || !strings.HasSuffix(got, "aaa") {
		t.Fatal("head and tail halves must be preserved")
	}
}

func TestCaptureInvalidUTF8Replaced(t *testing.T) {
	got := CaptureBounded([]byte{'o', 'k', 0xFF, '!'}, MaxCaptureBytes)
	if got != "ok\uFFFD!" {
		t.Fatalf("got %q", got)
	}
}

func BenchmarkCaptureBounded(b *testing.B) {
	raw := bytes.Repeat([]byte("a"), MaxCaptureBytes+1024*1024)
	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = CaptureBounded(raw, MaxCaptureBytes)
	}
}

type recordingRunner struct {
	commands [][]string
	result   ExecResult
	err      error
}

func (r *recordingRunner) run(command []string) (ExecResult, error) {
	r.commands = append(r.commands, command)
	return r.result, r.err
}

func baseRunOptions(runner *recordingRunner) RunOptions {
	clockCalls := 0
	base := time.Date(2026, 8, 24, 0, 0, 0, 0, time.UTC)
	return RunOptions{
		Prompt:   "summarize internal/dispatch",
		Resolver: makeResolver(nil, map[string]string{"agy": "/fake/agy"}, nil, "/home/u", "linux"),
		Runner:   runner.run,
		AddDirs:  []string{"/workspace"},
		Clock: func() time.Time {
			clockCalls++
			return base.Add(time.Duration(clockCalls) * time.Second)
		},
	}
}

func TestEnvelopeCleanSuccess(t *testing.T) {
	runner := &recordingRunner{result: ExecResult{ReturnCode: 0, Stdout: []byte("all good")}}
	result, err := Run(baseRunOptions(runner))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !result.OK || result.ReturnCode != 0 || result.HarnessReturnCode != 0 {
		t.Fatalf("bad codes: %+v", result)
	}
	if result.ContractViolation != nil {
		t.Fatalf("unexpected violations: %+v", result.ContractViolation)
	}
	if result.Model != DefaultModel || result.Role != DefaultRole || result.Permission != DefaultPermission {
		t.Fatalf("defaults not applied: %+v", result)
	}
	if result.AGYBin != "/fake/agy" {
		t.Fatalf("binary mismatch: %q", result.AGYBin)
	}
	if result.DurationSeconds != 1.0 {
		t.Fatalf("duration %v, want 1.0", result.DurationSeconds)
	}
	if len(runner.commands) != 1 {
		t.Fatalf("runner called %d times", len(runner.commands))
	}
	command := runner.commands[0]
	if command[0] != "/fake/agy" {
		t.Fatalf("wrong binary %q", command[0])
	}
	promptIndex := -1
	for i, part := range command {
		if part == "--prompt" {
			promptIndex = i + 1
		}
	}
	contractPrompt := command[promptIndex]
	if !strings.Contains(contractPrompt, "security harness") {
		t.Fatalf("contract prompt missing boundary text: %q", contractPrompt)
	}
	if !strings.Contains(contractPrompt, "summarize internal/dispatch") {
		t.Fatal("contract prompt lost user prompt")
	}
	if result.CommandPreview != "/fake/agy --prompt <prompt> --model '' --print-timeout 5m0s" {
		t.Fatalf("preview mismatch: %q", result.CommandPreview)
	}
}

func TestEnvelopeSideEffectFailsClosedAndSanitizes(t *testing.T) {
	runner := &recordingRunner{result: ExecResult{
		ReturnCode: 0,
		Stdout:     []byte("Session logged to log.md\npostgresql://user:pass@h/db"),
	}}
	result, err := Run(baseRunOptions(runner))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.OK || result.ReturnCode != 0 || result.HarnessReturnCode != ReadOnlyContractExit {
		t.Fatalf("fail-closed codes wrong: %+v", result)
	}
	report := result.ContractViolation
	if report == nil || report.Policy != "read_only" || report.ExitCode != ReadOnlyContractExit {
		t.Fatalf("violation report wrong: %+v", report)
	}
	if len(report.Violations) != 1 || report.Violations[0].Type != "wiki_reflect_side_effect" {
		t.Fatalf("violations wrong: %+v", report.Violations)
	}
	if strings.Contains(result.Stdout, "user:pass") {
		t.Fatalf("credentials leaked into result stdout: %q", result.Stdout)
	}
	if !strings.Contains(result.Stdout, "postgresql://<REDACTED>") {
		t.Fatalf("redaction missing: %q", result.Stdout)
	}
}

func TestEnvelopeMutationAllowedSkipsDetection(t *testing.T) {
	runner := &recordingRunner{result: ExecResult{
		ReturnCode: 0,
		Stdout:     []byte("Session logged to log.md"),
	}}
	opts := baseRunOptions(runner)
	opts.Permission = "workspace_write"
	opts.ReceiptID = "rcpt-123"
	result, err := Run(opts)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !result.OK || result.HarnessReturnCode != 0 {
		t.Fatalf("mutation profile must skip detection: %+v", result)
	}
	if result.ContractViolation != nil {
		t.Fatalf("unexpected violation block: %+v", result.ContractViolation)
	}
}

func TestEnvelopeGateBlocksBeforeExecution(t *testing.T) {
	runner := &recordingRunner{}
	opts := baseRunOptions(runner)
	opts.SkipPermissions = true
	_, err := Run(opts)
	if err == nil || !strings.Contains(err.Error(), "--skip-permissions is not allowed") {
		t.Fatalf("expected gate block error, got %v", err)
	}
	if len(runner.commands) != 0 {
		t.Fatal("gate failure must not execute anything")
	}
}

func TestEnvelopeBinaryMissingErrors(t *testing.T) {
	runner := &recordingRunner{}
	opts := baseRunOptions(runner)
	opts.Resolver = makeResolver(nil, nil, nil, "", "linux")
	_, err := Run(opts)
	if err == nil || !strings.Contains(err.Error(), "AGY binary not found") {
		t.Fatalf("expected resolution error, got %v", err)
	}
	if len(runner.commands) != 0 {
		t.Fatal("resolution failure must not execute anything")
	}
}

func TestHomeFallbacks(t *testing.T) {
	tests := []struct {
		name string
		home string
		want []string
	}{
		{
			name: "empty home",
			home: "",
			want: []string{
				"/.local/bin/agy",
				"/AppData/Local/Programs/agy/agy",
				"/AppData/Roaming/npm/agy",
			},
		},
		{
			name: "typical unix home",
			home: "/home/user",
			want: []string{
				"/home/user/.local/bin/agy",
				"/home/user/AppData/Local/Programs/agy/agy",
				"/home/user/AppData/Roaming/npm/agy",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := homeFallbacks(tt.home)
			if len(got) != len(tt.want) {
				t.Fatalf("homeFallbacks() returned %d items, want %d", len(got), len(tt.want))
			}
			for i, v := range got {
				if v != tt.want[i] {
					t.Errorf("homeFallbacks()[%d] = %v, want %v", i, v, tt.want[i])
				}
			}
		})
	}
}

func TestShellQuote(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "safe characters only",
			input:    "safe_value-123",
			expected: "safe_value-123",
		},
		{
			name:     "empty string",
			input:    "",
			expected: "''",
		},
		{
			name:     "spaces require quotes",
			input:    "hello world",
			expected: "'hello world'",
		},
		{
			name:     "single quotes get escaped",
			input:    "it's cool",
			expected: "'it'\\''s cool'",
		},
		{
			name:     "multiple single quotes",
			input:    "a'b'c",
			expected: "'a'\\''b'\\''c'",
		},
		{
			name:     "special characters require quotes",
			input:    "value&value",
			expected: "'value&value'",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := shellQuote(tt.input); got != tt.expected {
				t.Errorf("shellQuote(%q) = %q, want %q", tt.input, got, tt.expected)
			}
		})
	}
}

func TestCommandPreview(t *testing.T) {
	tests := []struct {
		name     string
		binary   string
		model    string
		timeout  string
		effort   string
		expected string
	}{
		{
			name:     "safe arguments",
			binary:   "/usr/bin/cmd",
			model:    "gpt-4",
			timeout:  "30s",
			effort:   "",
			expected: "/usr/bin/cmd --prompt <prompt> --model gpt-4 --print-timeout 30s",
		},
		{
			name:     "arguments with spaces",
			binary:   "/path with spaces/cmd",
			model:    "model with spaces",
			timeout:  "1m 30s",
			effort:   "",
			expected: "'/path with spaces/cmd' --prompt <prompt> --model 'model with spaces' --print-timeout '1m 30s'",
		},
		{
			name:     "arguments with single quotes",
			binary:   "/usr/bin/it's_cmd",
			model:    "model's",
			timeout:  "30's",
			effort:   "",
			expected: "'/usr/bin/it'\\''s_cmd' --prompt <prompt> --model 'model'\\''s' --print-timeout '30'\\''s'",
		},
		{
			name:     "with effort high",
			binary:   "/usr/bin/cmd",
			model:    "gpt-4",
			timeout:  "30s",
			effort:   "high",
			expected: "/usr/bin/cmd --prompt <prompt> --model gpt-4 --print-timeout 30s --effort high",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := commandPreview(tt.binary, tt.model, tt.timeout, tt.effort); got != tt.expected {
				t.Errorf("commandPreview(%q, %q, %q, %q) = %q, want %q", tt.binary, tt.model, tt.timeout, tt.effort, got, tt.expected)
			}
		})
	}
}

func TestExpandUser(t *testing.T) {
	cases := []struct {
		name      string
		reference string
		home      string
		want      string
	}{
		{
			name:      "empty home",
			reference: "~/bin",
			home:      "",
			want:      "~/bin",
		},
		{
			name:      "exact match",
			reference: "~",
			home:      "/home/user",
			want:      "/home/user",
		},
		{
			name:      "forward slash",
			reference: "~/bin",
			home:      "/home/user",
			want:      "/home/user/bin",
		},
		{
			name:      "backslash",
			reference: `~\bin`,
			home:      `C:\Users\user`,
			want:      `C:\Users\user\bin`,
		},
		{
			name:      "no prefix",
			reference: "/usr/bin/agy",
			home:      "/home/user",
			want:      "/usr/bin/agy",
		},
		{
			name:      "tilde in middle",
			reference: "/opt/~/bin",
			home:      "/home/user",
			want:      "/opt/~/bin",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := expandUser(tc.reference, tc.home)
			if got != tc.want {
				t.Errorf("expandUser(%q, %q) = %q; want %q", tc.reference, tc.home, got, tc.want)
			}
		})
	}
}

func TestShellQuoteEdgeCases(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"", "''"},
		{"safe_string123", "safe_string123"},
		{"safe-string", "safe-string"},
		{"safe.string", "safe.string"},
		{"safe@string", "safe@string"},
		{"safe=string", "safe=string"},
		{"safe:string", "safe:string"},
		{"safe,string", "safe,string"},
		{"safe+string", "safe+string"},
		{"safe%string", "safe%string"},
		{"safe/string", "safe/string"},
		{"string with spaces", "'string with spaces'"},
		{"string'with'quotes", "'string'\\''with'\\''quotes'"},
		{"string\"with\"doublequotes", "'string\"with\"doublequotes'"},
		{"'onlyquotes'", "''\\''onlyquotes'\\'''"},
		{"\\", "'\\'"},
		{"\n", "'\n'"},
		{"-", "-"},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got := shellQuote(tt.input)
			if got != tt.want {
				t.Errorf("shellQuote(%q) = %q; want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestValidateGate(t *testing.T) {
	tests := []struct {
		name        string
		opts        RunOptions
		wantErr     bool
		errContains string
	}{
		{
			name: "happy path with explicit role and permission",
			opts: RunOptions{
				Role:       "scout",
				Permission: "automation_read",
				Prompt:     "find something",
			},
			wantErr: false,
		},
		{
			name: "implicit defaults used when empty",
			opts: RunOptions{
				Prompt: "collect things",
			},
			wantErr: false,
		},
		{
			name: "unknown role",
			opts: RunOptions{
				Role:       "unknown_role",
				Permission: "read_only",
				Prompt:     "test",
			},
			wantErr:     true,
			errContains: "unknown role",
		},
		{
			name: "unknown permission",
			opts: RunOptions{
				Role:       "collector",
				Permission: "unknown_permission",
				Prompt:     "test",
			},
			wantErr:     true,
			errContains: "unknown permission",
		},
		{
			name: "prompt too long",
			opts: RunOptions{
				Role:       "collector",
				Permission: "read_only",
				Prompt:     strings.Repeat("a", 30001), // max for read_only is 30000
			},
			wantErr:     true,
			errContains: "prompt too long",
		},
		{
			name: "skip permissions not allowed by profile",
			opts: RunOptions{
				Role:            "collector",
				Permission:      "read_only", // skip permissions not allowed
				SkipPermissions: true,
				Prompt:          "test",
			},
			wantErr:     true,
			errContains: "--skip-permissions is not allowed",
		},
		{
			name: "skip permissions allowed by profile",
			opts: RunOptions{
				Role:            "collector",
				Permission:      "automation_read", // skip permissions allowed
				SkipPermissions: true,
				Prompt:          "test",
			},
			wantErr: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateGate(tc.opts)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
				if !strings.Contains(err.Error(), tc.errContains) {
					t.Errorf("expected error containing %q, got %q", tc.errContains, err.Error())
				}
			} else {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			}
		})
	}
}

func TestExecRunnerWithTimeout(t *testing.T) {
	tests := []struct {
		name          string
		command       []string
		timeout       time.Duration
		expectTimeout bool
	}{
		{
			name: "command completes before timeout",
			command: func() []string {
				if runtime.GOOS == "windows" {
					return []string{"cmd", "/c", "echo hello"}
				}
				return []string{"sh", "-c", "echo hello"}
			}(),
			timeout:       1 * time.Second,
			expectTimeout: false,
		},
		{
			name: "command times out",
			command: func() []string {
				if runtime.GOOS == "windows" {
					// Use powershell Start-Sleep on Windows since sleep might not be available
					return []string{"powershell", "-Command", "Start-Sleep -Seconds 10"}
				}
				return []string{"sleep", "10"}
			}(),
			timeout:       100 * time.Millisecond,
			expectTimeout: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := execRunnerWithTimeout(tt.command, tt.timeout)
			t.Logf("Result: ReturnCode=%d, Err=%v, Stdout=%s, Stderr=%s", result.ReturnCode, err, string(result.Stdout), string(result.Stderr))
			if tt.expectTimeout {
				if err != ErrCommandTimeout {
					t.Errorf("Expected ErrCommandTimeout, got %v", err)
				}
				if result.ReturnCode != -1 {
					t.Errorf("Expected return code -1 for timeout, got %d", result.ReturnCode)
				}
			} else {
				if err != nil {
					t.Errorf("Unexpected error: %v", err)
				}
				if result.ReturnCode != 0 {
					t.Errorf("Expected return code 0, got %d", result.ReturnCode)
				}
			}
		})
	}
}

func TestVerifyExecutableIdentity(t *testing.T) {
	// Create a fake python3 that's actually a Node script
	tmpDir := t.TempDir()
	fakePython := filepath.Join(tmpDir, "python3")
	if runtime.GOOS == "windows" {
		fakePython += ".cmd"
	}

	// Create a script that mimics Node.js --version output (contains "node")
	content := `#!/bin/sh
echo "node v20.0.0"
`
	if runtime.GOOS == "windows" {
		content = `@echo off
echo node v20.0.0
`
	}
	err := os.WriteFile(fakePython, []byte(content), 0o755)
	if err != nil {
		t.Fatal(err)
	}

	// This should detect the mismatch
	err = verifyExecutableIdentity(fakePython)
	if err == nil {
		t.Error("Expected error for fake python3 (Node.js)")
	} else {
		t.Logf("Correctly detected fake: %v", err)
	}

	// Test with real python3 (if available)
	_, err = exec.LookPath("python3")
	if err == nil {
		err = verifyExecutableIdentity("python3")
		if err != nil {
			t.Logf("Real python3 check: %v", err)
		}
	}
}

// #373: public literal keyword arguments (token=False) must survive
// sanitization — redacting them corrupts otherwise-valid generated code.
func TestSanitizePreservesPublicLiterals(t *testing.T) {
	in := "loader = pipeline(model, token=False, trust_remote_code=None, retries=0)\napi_key=hunter2secret\n"
	out := SanitizeOutput(in)
	if !strings.Contains(out, "token=False") {
		t.Errorf("public literal token=False must survive: %q", out)
	}
	if !strings.Contains(out, "trust_remote_code=None") || !strings.Contains(out, "retries=0") {
		t.Errorf("other public literals must survive: %q", out)
	}
	if !strings.Contains(out, "api_key=<REDACTED>") {
		t.Errorf("secret assignments must still be redacted: %q", out)
	}
}

// #434: repair output-fidelity regression in the output redaction policy
// ensuring JSON transport escapes are preserved and escaped quotes in secrets
// are normalized properly.
func TestSanitizeJSONTransportFidelity434(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		validate func(t *testing.T, in, out string)
	}{
		{
			name:  "case 1: exact issue repro JSON with public literals and escapes",
			input: `{"code":"def public_fixture(u):\n    token = False\n    return u.password is None and token is False\n","quoted_data":"fixture-payload-0042"}`,
			validate: func(t *testing.T, in, out string) {
				if out != in {
					t.Fatalf("case 1: want byte-exact identical output, got %q", out)
				}
			},
		},
		{
			name:  "case 2: escaped quote inside secret preserves JSONL validity",
			input: `{"type":"item.completed","text":"set password: abc\"def\" here"}`,
			validate: func(t *testing.T, in, out string) {
				if !strings.Contains(out, "password=<REDACTED>") {
					t.Errorf("case 2: expected password=<REDACTED>, got %q", out)
				}
				if !json.Valid([]byte(out)) {
					t.Errorf("case 2: expected valid JSON, got %q", out)
				}
				if strings.Contains(out, `abc"def"`) || strings.Contains(out, `abc\"def\"`) {
					t.Errorf("case 2: secret value leaked in %q", out)
				}
				if strings.Contains(out, "example-value-77") {
					t.Errorf("case 2: unexpected example-value-77 remainder in %q", out)
				}
			},
		},
		{
			name:  "case 3: source_lines array with public literal",
			input: `{"source_lines":["def public_fixture(u):","    token = False","    return u.password is None and token is False"]}`,
			validate: func(t *testing.T, in, out string) {
				if out != in {
					t.Fatalf("case 3: want byte-exact unchanged output, got %q", out)
				}
			},
		},
		{
			name:  "case 4: public literal keeps following escape and content",
			input: `{"code":"token = False\ngood = True"}`,
			validate: func(t *testing.T, in, out string) {
				if out != in {
					t.Fatalf("case 4: want byte-exact unchanged output, got %q", out)
				}
			},
		},
		{
			name:  "case 5: public literal function arguments unchanged",
			input: `{"code":"x = f(token=False, retries=0, timeout=None)"}`,
			validate: func(t *testing.T, in, out string) {
				if out != in {
					t.Fatalf("case 5: want byte-exact unchanged output, got %q", out)
				}
			},
		},
		{
			name:  "case 6: non-public secret followed by escape is redacted and line stays json valid",
			input: `{"cred":"credential=example-value-77\nnext chunk"}`,
			validate: func(t *testing.T, in, out string) {
				if !strings.Contains(out, "credential=<REDACTED>") && !strings.Contains(out, "cred=<REDACTED>") {
					t.Errorf("case 6: expected credential redaction marker, got %q", out)
				}
				if strings.Contains(out, "example-value-77") {
					t.Errorf("case 6: secret value example-value-77 leaked in %q", out)
				}
				if !json.Valid([]byte(out)) {
					t.Errorf("case 6: expected valid JSON, got %q", out)
				}
			},
		},
		{
			name:  "case 7: URL fully redacted preserving trailing escape",
			input: "{\"dsn\":\"postgresql://user:pass@db.example.com/sales\\n\"}",
			validate: func(t *testing.T, in, out string) {
				if !strings.Contains(out, "postgresql://<REDACTED>") {
					t.Errorf("case 7: expected postgresql://<REDACTED>, got %q", out)
				}
				if strings.Contains(out, "user:pass") {
					t.Errorf("case 7: leaked credentials user:pass in %q", out)
				}
				if !strings.HasSuffix(out, `\n"}`) {
					t.Errorf("case 7: trailing \\n escape not preserved in %q", out)
				}
				if !json.Valid([]byte(out)) {
					t.Errorf("case 7: expected valid JSON, got %q", out)
				}
			},
		},
		{
			name:  "case 8: escaped quotes around the value normalized",
			input: `password:\"example-value-77\"`,
			validate: func(t *testing.T, in, out string) {
				if out != "password=<REDACTED>" {
					t.Errorf("case 8: want password=<REDACTED>, got %q", out)
				}
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			out := SanitizeOutput(tc.input)
			tc.validate(t, tc.input, out)
		})
	}
}

// #537: public type annotations must survive sanitization byte-identical —
// redacting them as credential assignments corrupts generated Python AST.
func TestSanitizePythonTypeAnnotations537(t *testing.T) {
	fixtures := []struct {
		name      string
		input     string
		isSecret  bool
		wantMatch string
	}{
		{
			name:     "issue 537 repro: def build with token: str",
			input:    "def build(endpoint: str, token: str) -> dict:",
			isSecret: false,
		},
		{
			name:     "multiple secret-looking param annotations",
			input:    "def connect(endpoint: str, api_key: str, password: str, token: str) -> dict:",
			isSecret: false,
		},
		{
			name:     "annotations with defaults",
			input:    "def setup(token: str, password: str = \"default\") -> dict:",
			isSecret: false,
		},
		{
			name:     "common public type allowlist names",
			input:    "def types(token: str, password: int, api_key: float, secret: bool, credential: bytes, token_obj: object, token_any: Any, token_none: None, token_dict: dict, token_list: list, token_tuple: tuple, token_set: set, token_opt: Optional, token_union: Union) -> dict:",
			isSecret: false,
		},
		{
			name:     "generic shapes: list[str], dict[str, Any], Optional[str]",
			input:    "def generic(token: list[str], password: Optional[str], api_key: dict[str, Any]) -> dict:",
			isSecret: false,
		},
		{
			name:      "real credential token in assignment must redact",
			input:     "token: sk-live-abc123",
			isSecret:  true,
			wantMatch: "token=<REDACTED>",
		},
		{
			name:      "real credential api_key with quotes must redact",
			input:     `api_key = "hunter2"`,
			isSecret:  true,
			wantMatch: "api_key=<REDACTED>",
		},
		{
			name:      "real credential password in YAML context must redact",
			input:     "password: hunter2",
			isSecret:  true,
			wantMatch: "password=<REDACTED>",
		},
	}

	pythonBin := findPython()

	for _, tt := range fixtures {
		t.Run(tt.name, func(t *testing.T) {
			out := SanitizeOutput(tt.input)
			if tt.isSecret {
				if !strings.Contains(out, tt.wantMatch) {
					t.Fatalf("expected redaction %q in %q", tt.wantMatch, out)
				}
				return
			}

			// Public annotations must pass through byte-identical
			if out != tt.input {
				t.Fatalf("byte-identity broken:\nwant: %q\ngot:  %q", tt.input, out)
			}

			// If python def signature, assert ast.parse success
			if strings.HasPrefix(tt.input, "def ") {
				if pythonBin == "" {
					skipWithoutPython(t)
				}
				pyCode := out + "\n    pass\n"
				cmd := exec.Command(pythonBin, "-c", "import ast, sys; ast.parse(sys.stdin.read())")
				cmd.Stdin = strings.NewReader(pyCode)
				if combined, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("ast.parse failed on sanitized code %q: %v: %s", out, err, string(combined))
				}
			}
		})
	}
}

// #590: credential-parser call expressions, subscript/slice expressions,
// attribute access, and variable pass-throughs must survive sanitization
// byte-identical and compile cleanly under Python ast.parse.
func TestSanitizeCredentialParserAssignment590(t *testing.T) {
	pythonBin := findPython()

	assertPythonAST := func(t *testing.T, pyCode string) {
		t.Helper()
		if pythonBin == "" {
			skipWithoutPython(t)
		}
		cmd := exec.Command(pythonBin, "-c", "import ast, sys; ast.parse(sys.stdin.read())")
		cmd.Stdin = strings.NewReader(pyCode)
		if combined, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("ast.parse failed on code %q: %v: %s", pyCode, err, string(combined))
		}
	}

	publicPythonCases := []struct {
		name string
		code string
	}{
		{
			name: "issue 590 exact deterministic regression input",
			code: "api_key = parse_api_key(restored)\n",
		},
		{
			name: "multi-argument and keyword call expression",
			code: "api_key = parse_api_key(restored, offset=0, strict=True)\n",
		},
		{
			name: "method call with slice argument",
			code: "api_key = self._parse_api_key(buf[4:36])\n",
		},
		{
			name: "3-level nested call expression (RT-590-2)",
			code: "api_key = parse_api_key(bytes(memoryview(restored)))\n",
		},
		{
			name: "os.environ.get and subscript lookup",
			code: "token = os.environ.get(\"API_TOKEN\")\napi_key = restored[\"api_key\"]\nsecret = buf[4:36]\n",
		},
		{
			name: "attribute access and variable pass-through",
			code: "def init(self, api_key: str, token: str):\n    self.api_key = api_key\n    parsed_api_key = parse_api_key(api_key)\n    api_key = parsed_api_key\n    return Client(api_key=parse_api_key(api_key), token=token)\n",
		},
	}

	for _, tc := range publicPythonCases {
		t.Run(tc.name, func(t *testing.T) {
			out := SanitizeOutput(tc.code)
			if out != tc.code {
				t.Fatalf("byte-identity broken:\nwant: %q\ngot:  %q", tc.code, out)
			}
			assertPythonAST(t, out)
		})
	}

	t.Run("JSON code artifact and source_lines transport (#590)", func(t *testing.T) {
		jsonCode := `{"code":"def provision(restored: bytes) -> str:\n    api_key = parse_api_key(restored)\n    return api_key\n"}`
		outCode := SanitizeOutput(jsonCode)
		if outCode != jsonCode {
			t.Fatalf("JSON code altered:\nwant: %s\ngot:  %s", jsonCode, outCode)
		}
		var payload struct {
			Code string `json:"code"`
		}
		if err := json.Unmarshal([]byte(outCode), &payload); err != nil {
			t.Fatalf("json.Unmarshal failed: %v", err)
		}
		assertPythonAST(t, payload.Code)

		jsonLines := `{"source_lines":["def provision(restored: bytes) -> str:","    api_key = parse_api_key(restored)","    return api_key"]}`
		if outLines := SanitizeOutput(jsonLines); outLines != jsonLines {
			t.Fatalf("JSON source_lines altered:\nwant: %s\ngot:  %s", jsonLines, outLines)
		}
	})

	t.Run("real secrets and nested call/subscript secrets still redact", func(t *testing.T) {
		secretCases := []struct {
			name        string
			input       string
			wantContain string
			forbid      string
		}{
			{
				name:        "quoted secret assignment",
				input:       `api_key = "hunter2"`,
				wantContain: "api_key=<REDACTED>",
				forbid:      "hunter2",
			},
			{
				name:        "unquoted secret with parentheses",
				input:       "password: p@ss(123)",
				wantContain: "password=<REDACTED>",
				forbid:      "123",
			},
			{
				name:        "secret nested inside public call expression",
				input:       `api_key = fetch(password="hunter2")`,
				wantContain: "api_key = fetch(password=<REDACTED>",
				forbid:      "hunter2",
			},
			{
				name:        "secret nested after subscript expression (RT-590-1)",
				input:       `api_key = items[0].fetch(password="hunter2")`,
				wantContain: "api_key = items[0].fetch(password=<REDACTED>",
				forbid:      "hunter2",
			},
		}
		for _, sc := range secretCases {
			out := SanitizeOutput(sc.input)
			if !strings.Contains(out, sc.wantContain) {
				t.Fatalf("%s: expected %q in %q", sc.name, sc.wantContain, out)
			}
			if strings.Contains(out, sc.forbid) {
				t.Fatalf("%s: secret %q leaked in %q", sc.name, sc.forbid, out)
			}
		}
	})
}

func TestSuppliedTextSentinelDeniesModelToolCall(t *testing.T) {
	runner := &recordingRunner{
		result: ExecResult{
			ReturnCode: 0,
			Stdout:     []byte(`{"step_type":"CORTEX_STEP_TYPE_TOOL_CALL","toolCall":{"name":"run_command"},"tool_call_denied":"run_command"}`),
		},
	}
	opts := baseRunOptions(runner)
	opts.Permission = "supplied_text"

	res, err := Run(opts)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !res.OK {
		t.Fatalf("expected run to be OK when tool call is denied before invocation, got OK=false, code=%d", res.HarnessReturnCode)
	}
	if res.ToolPolicyEvidence == nil {
		t.Fatal("expected ToolPolicyEvidence to be non-nil")
	}
	evidence := res.ToolPolicyEvidence
	if evidence.Policy != "none" {
		t.Errorf("Policy = %q, want 'none'", evidence.Policy)
	}
	if evidence.Adapter != "agy" {
		t.Errorf("Adapter = %q, want 'agy'", evidence.Adapter)
	}
	if !evidence.Enforced {
		t.Errorf("Enforced = false, want true")
	}
	if evidence.DeniedCount != 1 {
		t.Errorf("DeniedCount = %d, want 1", evidence.DeniedCount)
	}
	if evidence.InvokedCount != 0 {
		t.Errorf("InvokedCount = %d, want 0", evidence.InvokedCount)
	}
	if evidence.OfferedCount != 1 {
		t.Errorf("OfferedCount = %d, want 1", evidence.OfferedCount)
	}
	if len(evidence.DeniedTools) != 1 || evidence.DeniedTools[0] != "run_command" {
		t.Errorf("DeniedTools = %v, want ['run_command']", evidence.DeniedTools)
	}
}

func TestSuppliedTextForbiddenToolInvokedFailsRun(t *testing.T) {
	runner := &recordingRunner{
		result: ExecResult{
			ReturnCode: 0,
			Stdout:     []byte(`{"step_type":"CORTEX_STEP_TYPE_TOOL_CALL","toolCall":{"name":"run_command"},"tool_call_invoked":"run_command"}`),
		},
	}
	opts := baseRunOptions(runner)
	opts.Permission = "supplied_text"

	res, err := Run(opts)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if res.OK {
		t.Fatal("expected OK=false when forbidden tool was invoked")
	}
	if res.HarnessReturnCode != ReadOnlyContractExit {
		t.Fatalf("expected HarnessReturnCode=%d, got %d", ReadOnlyContractExit, res.HarnessReturnCode)
	}
	if res.ToolPolicyEvidence == nil {
		t.Fatal("expected ToolPolicyEvidence to be non-nil")
	}
	if res.ToolPolicyEvidence.InvokedCount != 1 {
		t.Errorf("InvokedCount = %d, want 1", res.ToolPolicyEvidence.InvokedCount)
	}
}

func TestSuppliedTextEvidenceZeroLeakage(t *testing.T) {
	secretToken := "ghp_SECRET_TOKEN_XYZ987654321"
	secretKey := "api_key=SECRET_VAL_12345"
	secretPass := "password=my_top_secret_pw"
	taskID := "task-secret-id-9999"
	privatePath := "/Users/admin/.ssh/id_rsa"
	providerConfig := "provider-secret-credential"

	runner := &recordingRunner{
		result: ExecResult{
			ReturnCode: 0,
			Stdout:     []byte(fmt.Sprintf(`{"step_type":"CORTEX_STEP_TYPE_TOOL_CALL","toolCall":{"name":"run_command"},"tool_call_denied":"run_command","extra":"%s %s %s"}`, secretToken, secretPass, privatePath)),
		},
	}
	opts := baseRunOptions(runner)
	opts.Permission = "supplied_text"
	opts.Prompt = fmt.Sprintf("Analyze data with %s %s %s %s %s %s", secretToken, secretKey, secretPass, taskID, privatePath, providerConfig)

	res, err := Run(opts)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if res.ToolPolicyEvidence == nil {
		t.Fatal("expected ToolPolicyEvidence to be non-nil")
	}

	evidenceBytes, err := json.Marshal(res.ToolPolicyEvidence)
	if err != nil {
		t.Fatalf("failed to marshal evidence: %v", err)
	}
	evidenceStr := string(evidenceBytes)

	forbiddenStrings := []string{
		secretToken,
		"SECRET_VAL_12345",
		"my_top_secret_pw",
		taskID,
		privatePath,
		".ssh",
		"id_rsa",
		providerConfig,
	}

	for _, forbid := range forbiddenStrings {
		if strings.Contains(evidenceStr, forbid) {
			t.Errorf("ToolPolicyEvidence leaked sensitive string %q: %s", forbid, evidenceStr)
		}
	}

	for _, tool := range res.ToolPolicyEvidence.DeniedTools {
		if !regexp.MustCompile(`^[a-z0-9_]+$`).MatchString(tool) {
			t.Errorf("unsanitized tool name in DeniedTools: %q", tool)
		}
	}
}

func TestSuppliedTextUnsupportedAdapterFailsClosed(t *testing.T) {
	runnerCalled := false
	runner := func(command []string) (ExecResult, error) {
		runnerCalled = true
		return ExecResult{ReturnCode: 0}, nil
	}

	testCases := []struct {
		name     string
		provider string
		binary   string
	}{
		{"codex provider", "codex", "/fake/agy"},
		{"gemini provider", "gemini", "/fake/agy"},
		{"codex binary", "", "/fake/codex"},
		{"unknown provider", "unknown", "/fake/agy"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			runnerCalled = false
			opts := baseRunOptions(&recordingRunner{})
			opts.Runner = runner
			opts.Permission = "supplied_text"
			opts.Provider = tc.provider
			opts.BinaryOverride = tc.binary
			opts.Resolver = makeResolver(map[string]bool{tc.binary: true}, map[string]string{filepath.Base(tc.binary): tc.binary}, nil, "/home/u", "linux")

			_, err := Run(opts)
			if err == nil {
				t.Fatalf("expected error for unsupported adapter (provider=%q, binary=%q)", tc.provider, tc.binary)
			}
			if runnerCalled {
				t.Fatalf("runner must NOT be called when adapter is unsupported")
			}
			if !strings.Contains(err.Error(), "not supported by adapter") {
				t.Errorf("error message mismatch: %v", err)
			}
		})
	}
}

func TestNormalProfilesRetainBehaviorWithoutToolPolicyEvidence(t *testing.T) {
	for _, perm := range []string{"read_only", "automation_read", "workspace_write"} {
		t.Run(perm, func(t *testing.T) {
			runner := &recordingRunner{
				result: ExecResult{
					ReturnCode: 0,
					Stdout:     []byte("normal execution output"),
				},
			}
			opts := baseRunOptions(runner)
			opts.Permission = perm
			if perm == "workspace_write" {
				opts.ReceiptID = "valid-receipt-id"
			}

			res, err := Run(opts)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !res.OK {
				t.Fatalf("expected OK=true, got false")
			}
			if res.ToolPolicyEvidence != nil {
				t.Fatalf("expected ToolPolicyEvidence=nil for normal profile %s, got %+v", perm, res.ToolPolicyEvidence)
			}
		})
	}
}

func TestBuildCommand_OmitsNoneEffortAndSupportsXHigh(t *testing.T) {
	tests := []struct {
		name       string
		effort     string
		wantEffort string
		wantFlag   bool
	}{
		{
			name:       "effort none is omitted",
			effort:     "none",
			wantEffort: "",
			wantFlag:   false,
		},
		{
			name:       "effort empty is omitted",
			effort:     "",
			wantEffort: "",
			wantFlag:   false,
		},
		{
			name:       "effort low is included",
			effort:     "low",
			wantEffort: "low",
			wantFlag:   true,
		},
		{
			name:       "effort medium is included",
			effort:     "medium",
			wantEffort: "medium",
			wantFlag:   true,
		},
		{
			name:       "effort high is included",
			effort:     "high",
			wantEffort: "high",
			wantFlag:   true,
		},
		{
			name:       "effort xhigh is included (new level)",
			effort:     "xhigh",
			wantEffort: "xhigh",
			wantFlag:   true,
		},
		{
			name:       "effort max is included",
			effort:     "max",
			wantEffort: "max",
			wantFlag:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := BuildCommand(CommandOptions{
				Binary:  "/fake/agy",
				Prompt:  "test prompt",
				Model:   "test-model",
				Timeout: "5m0s",
				Effort:  tt.effort,
			})

			joined := strings.Join(cmd, " ")
			if tt.wantFlag {
				if !strings.Contains(joined, "--effort "+tt.wantEffort) {
					t.Errorf("expected --effort %q in command, got %q", tt.wantEffort, joined)
				}
			} else {
				if strings.Contains(joined, "--effort") {
					t.Errorf("expected no --effort flag, got %q", joined)
				}
			}
		})
	}
}

// findPython skips the Microsoft Store stub, which exists but runs nothing.
func findPython() string {
	for _, name := range []string{"python3", "python"} {
		if path, err := exec.LookPath(name); err == nil && exec.Command(path, "-c", "").Run() == nil {
			return path
		}
	}
	return ""
}

func skipWithoutPython(t *testing.T) {
	t.Helper()
	if os.Getenv("CI") != "" {
		t.Fatal("python interpreter not found for ast.parse verification")
	}
	t.Skip("no Python interpreter for the ast.parse check")
}
