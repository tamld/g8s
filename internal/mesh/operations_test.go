package mesh

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestMeshOperationCatalog(t *testing.T) {
	s := limitsStore(t)
	var catalog map[string]json.RawMessage
	if err := json.Unmarshal(msgMustExec(t, s, "list", struct{}{}), &catalog); err != nil {
		t.Fatal(err)
	}
	if got := slices.Sorted(maps.Keys(catalog)); !slices.Equal(got, Operations()) {
		t.Fatalf("listed %v, dispatched %v", got, Operations())
	}
	for op, entry := range catalog {
		if handlers[op].run == nil {
			t.Fatalf("%s has no dispatcher", op)
		}
		if _, err := handlers[op].compile(); err != nil {
			t.Fatalf("%s schema: %v", op, err)
		}
		raw := msgMustExec(t, s, "describe", map[string]string{"op": op})
		var schema struct {
			Type                 string
			Properties           map[string]json.RawMessage
			Required             []string
			AdditionalProperties bool
			Description          string
		}
		if err := json.Unmarshal(raw, &schema); err != nil || string(raw) != string(entry) || schema.Type != "object" || schema.AdditionalProperties || schema.Properties == nil {
			t.Fatalf("%s schema: %s (%v)", op, raw, err)
		}
		if op == "claim" && (!slices.Contains(schema.Required, "context_revision") || !strings.Contains(schema.Description, "accept") || !strings.Contains(string(schema.Properties["lease_seconds"]), `"maximum":900`)) {
			t.Fatalf("incomplete claim schema: %s", raw)
		}
	}
}

func TestMeshFieldErrors(t *testing.T) {
	s := limitsStore(t)
	for _, tc := range []struct{ op, input, want string }{
		{"oops", `{}`, strings.Join(Operations(), ", ")},
		{"describe", `{"op":"oops"}`, strings.Join(Operations(), ", ")},
		{"register", `{"node_id":"a"}`, "incarnation"},
		{"register", `{"node_id":"a!","incarnation":"i"}`, "node_id"},
		{"register", `{"node_id":"a","incarnation":"i","transport":{"keepalive_threshold":101}}`, "keepalive_threshold"},
		{"register", `{"node_id":"a","incarnation":"i","transport":{"extra":1}}`, "extra"},
		{"register", `{"node_id":"a","incarnation":"i","Node_ID":"bad"}`, "Node_ID"},
		{"send", `{"node_id":"s","incarnation":"i","message_id":"m","kind":"note","to_node":"r","payload":{}}`, "to_incarnation"},
		{"quota-publish", `{"node_id":"s","incarnation":"i","observation":{"source":"test","observed_at":"2026-01-01T00:00:00Z","windows":[{"name":"test","status":"observed","window_minutes":1,"used_percent":101}]}}`, "used_percent"},
		{"snapshot", `{"typo":true}`, "typo"},
		{"release", `{"node_id":"s","incarnation":"i"}`, "task_id"},
		{"ack", `{"node_id":"s","incarnation":"i","seq":-1}`, "seq"},
		{"claim", `{"node_id":"s","incarnation":"i","task_id":"t","resource":"r","paths":["../bad"],"context_revision":0}`, "paths"},
		{"accept", `{"node_id":"s","incarnation":"i","task_id":"t","context_revision":0,"artifact_ref":"r","artifact_sha256":"bad"}`, "artifact_sha256"},
	} {
		if _, err := s.Execute(context.Background(), tc.op, json.RawMessage(tc.input)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s %s: want %q, got %v", tc.op, tc.input, tc.want, err)
		}
	}
}

func TestMeshExplicitRenew(t *testing.T) {
	s := limitsStore(t)
	now := time.Unix(1700000000, 0)
	s.now = func() time.Time { return now }
	req := map[string]any{"node_id": "s", "incarnation": "i", "task_id": "t", "lease_seconds": 900}
	fail := func(key string, value any, want string) {
		t.Helper()
		input := maps.Clone(req)
		input[key] = value
		if err := msgExecErr(t, s, "renew", input); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("renew %v: want %s, got %v", input, want, err)
		}
	}
	fail("task_id", "t", "task_id")
	claim := maps.Clone(req)
	claim["resource"], claim["paths"], claim["context_revision"] = "repo", []string{"src"}, 0
	claim["lease_seconds"] = 901
	if err := msgExecErr(t, s, "claim", claim); err == nil || !strings.Contains(err.Error(), "lease_seconds") {
		t.Fatalf("claim above cap: %v", err)
	}
	claim["lease_seconds"] = 900
	msgMustExec(t, s, "claim", claim)
	now = now.Add(600 * time.Second)
	fail("node_id", "r", "owner")
	fail("incarnation", "old", "incarnation")
	fail("paths", []string{"other"}, "paths")
	fail("resource", "other", "resource")
	fail("context_revision", 1, "context_revision")
	fail("lease_seconds", -1, "lease_seconds")
	fail("lease_seconds", 901, "lease_seconds")
	for _, seconds := range []int{900, 1} {
		req["lease_seconds"] = seconds
		var out claimResponse
		if err := json.Unmarshal(msgMustExec(t, s, "renew", req), &out); err != nil || out.Claim.ExpiresAt != now.Unix()+900 || !slices.Equal(out.Claim.Paths, []string{"src"}) {
			t.Fatalf("renew %d: %+v %v", seconds, out, err)
		}
	}
	now = now.Add(900 * time.Second)
	fail("task_id", "t", "expired")
}

func TestMeshStaleRevisionHint(t *testing.T) {
	s := limitsStore(t)
	for _, task := range []string{"first", "second"} {
		msgMustExec(t, s, "claim", claimRequest{NodeID: "s", Incarnation: "i", TaskID: task, Resource: "repo", Paths: []string{task}})
	}
	accept := claimAcceptRequest{NodeID: "s", Incarnation: "i", TaskID: "first", ArtifactRef: "ref", ArtifactSHA256: claimDummySHA}
	msgMustExec(t, s, "accept", accept)
	msgMustExec(t, s, "accept", accept)
	accept.TaskID = "second"
	for op, input := range map[string]any{
		"claim":  claimRequest{NodeID: "s", Incarnation: "i", TaskID: "third", Resource: "repo", Paths: []string{"third"}},
		"renew":  claimReleaseRequest{NodeID: "s", Incarnation: "i", TaskID: "second"},
		"accept": accept,
	} {
		if err := msgExecErr(t, s, op, input); err == nil || !strings.Contains(err.Error(), "current revision 1") || !strings.Contains(err.Error(), "--op snapshot") {
			t.Errorf("%s: %v", op, err)
		}
	}
	retry := claimRequest{NodeID: "s", Incarnation: "i", TaskID: "second", Resource: "repo", Paths: []string{"second"}, ContextRevision: 1}
	if err := msgExecErr(t, s, "claim", retry); err == nil || !strings.Contains(err.Error(), "current revision 1") {
		t.Fatalf("retry of old claim: %v", err)
	}
}
