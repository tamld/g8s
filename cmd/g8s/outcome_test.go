package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/tamld/g8s/internal/cli"
	"github.com/tamld/g8s/internal/outcome"
)

func TestOutcomeRoundTrip(t *testing.T) {
	bin := buildG8sBinary(t)
	dir := t.TempDir()
	for _, key := range []string{"HOME", "USERPROFILE", "XDG_CONFIG_HOME", "G8S_STATE_DIR"} {
		t.Setenv(key, dir)
	}
	t.Setenv("G8S_DB", filepath.Join(dir, "tasks.db"))
	t.Setenv("G8S_PROVIDERS", filepath.Join(dir, "providers.json"))
	run := func(want int, args ...string) testEnvelope {
		t.Helper()
		env, code, raw := runCLIInDir(t, bin, dir, nil, append(args, "--json")...)
		require.Equal(t, want, code, raw)
		require.NotEmpty(t, env.Kind, raw)
		return env
	}
	submit := func(i int) string {
		t.Helper()
		env := run(0, "submit", "--idempotency-key", fmt.Sprint("audit-", i), "--task-class", "audit",
			"--provider", "openai", "--model", "gpt-4o", "--prompt", "Check sample.go")
		var task struct {
			ID       string   `json:"task_id"`
			Warnings []string `json:"warnings"`
		}
		require.NoError(t, json.Unmarshal(env.Data, &task))
		require.NotEmpty(t, task.ID)
		if i == 3 {
			require.Contains(t, fmt.Sprint(task.Warnings), "below")
		}
		return task.ID
	}
	for i := range 3 {
		id := submit(i)
		env := run(0, "outcome", "record", "--task", id, "--verdict", "fail", "--missed", "b,a,b", "--attribution", "capability")
		var record struct {
			Class string `json:"task_class"`
		}
		require.NoError(t, json.Unmarshal(env.Data, &record))
		require.Equal(t, "audit", record.Class)
	}
	last := submit(3)
	list := run(0, "outcome", "list", "--class", "audit", "--limit", "1")
	var data struct {
		Entries []struct {
			Provider, Model string
			Missed          []string
			Fingerprint     string `json:"packet_fingerprint"`
		}
	}
	require.NoError(t, json.Unmarshal(list.Data, &data))
	require.Len(t, data.Entries, 1)
	e := data.Entries[0]
	require.Equal(t, "openai", e.Provider)
	require.Equal(t, "gpt-4o", e.Model)
	require.Equal(t, []string{"a", "b"}, e.Missed)
	require.Len(t, e.Fingerprint, 64)
	require.NotContains(t, string(list.Data), "Check sample.go")
	floors := run(0, "outcome", "floors")
	require.Contains(t, string(floors.Data), "gpt-4o")
	attr := run(0, "outcome", "attribute", "--class", "audit", "--light-model", e.Model, "--strong-model", "strong", "--vague", e.Fingerprint, "--explicit", "other")
	require.Contains(t, string(attr.Data), "vague/strong")
	require.NotContains(t, string(attr.Data), `"vague/light"`)
	run(2, "outcome", "record", "--task", last, "--verdict", "pass", "--cost-unit", "usd", "--cost-window", "week", "--cost-value", "1")
	pass := run(0, "outcome", "record", "--task", last, "--verdict", "pass", "--cost-unit", "usd", "--cost-window", "api", "--cost-value", "0.25")
	var recorded outcome.Entry
	require.NoError(t, json.Unmarshal(pass.Data, &recorded))
	require.Equal(t, &outcome.Cost{Unit: "usd", Window: "api", Value: 0.25}, recorded.Cost)
	require.JSONEq(t, `{"floors":[]}`, string(run(0, "outcome", "floors").Data))
	missing := run(1, "outcome", "record", "--task", "absent", "--verdict", "pass", "--class", "audit")
	require.NotNil(t, missing.Error)
	require.Equal(t, cli.CodeNotFound, missing.Error.Code)
	file := filepath.Join(dir, "prompt.txt")
	require.NoError(t, os.WriteFile(file, []byte("List problems"), 0o600))
	require.Contains(t, string(run(1, "outcome", "lint", "--prompt-file", file).Data), "open-list")
	require.NoError(t, os.WriteFile(file, []byte("Read main.go and return a JSON array of strings"), 0o600))
	run(0, "outcome", "lint", "--prompt-file", file)
}

func TestOutcomeRedactedRequest(t *testing.T) {
	raw := json.RawMessage(`{"prompt_redacted":true,"prompt_hash":"stored","model":"model","provider":"provider","effort":"high","task_class":"stored-class"}`)
	opts := outcomeOptions{class: "override"}
	entry, err := opts.entryFromRequest(raw)
	require.NoError(t, err)
	require.Equal(t, "stored", entry.PacketFingerprint)
	require.Equal(t, "override", entry.TaskClass)
	require.Equal(t, "high", entry.Effort)
}

func TestOutcomeNewestRuns(t *testing.T) {
	opts := outcomeOptions{light: "small", strong: "large", vague: "v", explicit: "e"}
	rows := []outcome.Entry{
		{PacketFingerprint: "e", Model: "small", Verified: "fail", Missed: []string{"a"}},
		{PacketFingerprint: "e", Model: "large", Verified: "pass", RecordedAt: time.Unix(2, 0)},
		{PacketFingerprint: "e", Model: "large", Verified: "fail", WrongForm: []string{"a"}, RecordedAt: time.Unix(1, 0)},
		{PacketFingerprint: "v", Model: "small", Verified: "fail", WrongForm: []string{"a"}},
		{PacketFingerprint: "v", Model: "small", Verified: "pass"},
	}
	require.Equal(t, "capability", outcome.Attribute(opts.newestRuns(rows)).Attribution)
}
