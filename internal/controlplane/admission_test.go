package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/tamld/g8s/internal/policy"
)

func refusedRule(err error) string {
	var r *policy.Refusal
	if errors.As(err, &r) {
		return r.Rule
	}
	return ""
}

func TestSubmitTaskAppliesPolicy(t *testing.T) {
	store, _ := newTestStore(t)
	path := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(path, []byte(`{"version":1,"providers":{"codex":{"models":["big"],"forbidden_models":["tiny"]}},"read_only_roles":["verifier"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("G8S_POLICY", path)
	submit := func(key, payload string, change func(*SubmitTaskRequest)) error {
		req := SubmitTaskRequest{IdempotencyKey: key, Payload: json.RawMessage(payload), Model: "big", AddDirs: []string{"."}}
		change(&req)
		_, err := store.SubmitTask(context.Background(), req)
		return err
	}
	same := func(*SubmitTaskRequest) {}
	for _, tc := range []struct {
		name, payload string
		change        func(*SubmitTaskRequest)
		want          string
	}{
		{"allowed", `{"prompt":"p","provider":"codex","model":"big"}`, same, ""},
		{"payload model", `{"prompt":"p","provider":"codex","model":"tiny"}`, same, policy.RuleForbiddenModel},
		{"field model hides behind the payload", `{"prompt":"p","provider":"codex","model":"big"}`, func(r *SubmitTaskRequest) { r.Model = "tiny" }, policy.RuleForbiddenModel},
		{"payload model hides behind the field", `{"prompt":"p","provider":"codex","model":"tiny"}`, func(r *SubmitTaskRequest) { r.Model = "big" }, policy.RuleForbiddenModel},
		{"provider only in the fields", `{"prompt":"p","model":"big"}`, func(r *SubmitTaskRequest) { r.Provider = "other" }, policy.RuleProvider},
		{"payload permission", `{"prompt":"p","provider":"codex","model":"big","role":"verifier","permission":"workspace_write"}`, same, policy.RuleReadOnlyRole},
	} {
		if got := submit(tc.name, tc.payload, tc.change); refusedRule(got) != tc.want || (tc.want == "" && got != nil) {
			t.Errorf("%s: %v, want rule %q", tc.name, got, tc.want)
		}
	}
	tasks, err := store.ListTasks(context.Background(), TaskFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 1 {
		t.Errorf("%d tasks stored, want only the allowed one", len(tasks))
	}
}

func TestResubmitTaskAppliesPolicy(t *testing.T) {
	clock := newFakeClock()
	store, _ := newTestStoreWithClock(t, clock)
	orig, err := store.SubmitTask(context.Background(), SubmitTaskRequest{
		IdempotencyKey: "retry", Model: "tiny", AddDirs: []string{"."}, Payload: json.RawMessage(`{"prompt":"p","provider":"codex","model":"tiny"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	failTaskInDB(t, store.db, orig.TaskID, "context deadline exceeded", float64(clock.Now().UnixNano())/1e9)
	// The policy is newer than the task, so the retry must be refused.
	path := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(path, []byte(`{"version":1,"providers":{"codex":{"forbidden_models":["tiny"]}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("G8S_POLICY", path)
	opts := ResubmitOpts{Enabled: true, MaxPerTask: 2, MaxPerHour: 10}
	if _, err := store.ResubmitTask(context.Background(), orig.TaskID, opts); refusedRule(err) != policy.RuleForbiddenModel {
		t.Fatalf("retry: %v", err)
	}
	t.Setenv("G8S_POLICY", "")
	if _, err := store.ResubmitTask(context.Background(), orig.TaskID, opts); err != nil {
		t.Fatalf("retry without a policy: %v", err)
	}
}
