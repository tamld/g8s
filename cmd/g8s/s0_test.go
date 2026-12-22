package main

import (
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tamld/g8s/internal/signing"
)

type scriptedHuman struct {
	line    string
	secrets []string
}

func (h *scriptedHuman) Line(string) (string, error) { return h.line, nil }

func (h *scriptedHuman) Secret(string) ([]byte, error) {
	if len(h.secrets) == 0 {
		return nil, io.EOF
	}
	next := h.secrets[0]
	h.secrets = h.secrets[1:]
	return []byte(next), nil
}

const s0TestPass = "correct horse battery"

func TestS0KeygenApproveDeliver(t *testing.T) {
	env := newDeliverTrustRootEnv(t)
	if _, err := s0Keygen(env.stateDir, &scriptedHuman{secrets: []string{s0TestPass, s0TestPass}}); err == nil {
		t.Fatal("keygen replaced an existing public key")
	}
	if err := os.Remove(filepath.Join(env.stateDir, signing.S0PublicKeyFile)); err != nil {
		t.Fatal(err)
	}
	if _, err := s0Keygen(env.stateDir, &scriptedHuman{secrets: []string{s0TestPass, "something different"}}); err == nil {
		t.Fatal("keygen accepted two different passphrases")
	}
	if _, err := s0Keygen(env.stateDir, &scriptedHuman{secrets: []string{s0TestPass, s0TestPass}}); err != nil {
		t.Fatal(err)
	}

	wtDir := createWorktree(t, env.repoDir, "s0-approve")
	const target = "internal/sandbox/policy_contract.go"
	env.writeWorktreeTCBFile(t, wtDir, target, "package sandbox\n// approved\n// \x1b[2Khidden\n")
	taskID := setupDeliverTask(t, env.dbPath, issueTestReceipt(t, env.rcDBPath, []string{"internal/sandbox/**"}), wtDir)
	request := filepath.Join(env.stateDir, "request.json")
	if res := runDeliverHermetic(t, env, nil, taskID, "--s0-request", request, "--json"); res.exitCode != 0 || !strings.Contains(res.stdout, `"delivered"`) {
		t.Fatalf("write request: %+v", res)
	}
	delivered := filepath.Join(env.repoDir, filepath.FromSlash(target))
	if _, err := os.Stat(delivered); !os.IsNotExist(err) {
		t.Fatalf("a request delivered the file: %v", err)
	}

	out := filepath.Join(env.stateDir, "approval.json")
	var shown strings.Builder
	approve := func(line, pass string, ttl time.Duration) error {
		_, err := s0Approve(env.stateDir, request, out, "operator", ttl, time.Now().UTC(), &scriptedHuman{line: line, secrets: []string{pass}}, &shown)
		return err
	}
	for name, err := range map[string]error{
		"no":             approve("yes", s0TestPass, time.Hour),
		"bad passphrase": approve("approve", "not the passphrase", time.Hour),
		"long ttl":       approve("approve", s0TestPass, 25*time.Hour),
	} {
		if err == nil {
			t.Errorf("%s: signed", name)
		}
	}
	env.writeWorktreeTCBFile(t, wtDir, target, "package sandbox\n// swapped\n")
	if err := approve("approve", s0TestPass, time.Hour); err == nil || !strings.Contains(err.Error(), "changed after") {
		t.Errorf("swapped file: %v", err)
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Fatalf("a refused approval left a file: %v", err)
	}

	env.writeWorktreeTCBFile(t, wtDir, target, "package sandbox\n// approved\n// \x1b[2Khidden\n")
	if err := approve("approve", s0TestPass, time.Hour); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(shown.String(), "\x1b") || !strings.Contains(shown.String(), "[2Khidden") {
		t.Errorf("the content was not shown safely: %q", shown.String())
	}
	if !strings.Contains(shown.String(), target) || !strings.Contains(shown.String(), "(trusted)") {
		t.Errorf("the human was not shown the file: %s", shown.String())
	}
	if res := runDeliverHermetic(t, env, nil, taskID, "--s0-approval", out); res.exitCode != 0 {
		t.Fatalf("deliver with the approval: %+v", res)
	}
	if _, err := os.Stat(delivered); err != nil {
		t.Fatal(err)
	}
}

func TestS0RequestRefusals(t *testing.T) {
	if _, err := buildS0Request("t", t.TempDir(), []string{"README.md"}, nil, nil, nil, true, nil); err == nil {
		t.Error("a request was written for a delivery without trusted files")
	}
	if _, err := buildS0Request("t", t.TempDir(), []string{"internal/sandbox/x.go"}, nil, nil, nil, false, nil); err == nil {
		t.Error("a request was written for failed checks")
	}
	bad := filepath.Join(t.TempDir(), "r.json")
	data, err := json.Marshal(map[string]string{"signature": "x"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bad, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s0Approve(t.TempDir(), bad, bad+".out", "x", time.Hour, time.Now(), &scriptedHuman{}, io.Discard); err == nil {
		t.Error("unknown request field accepted")
	}
}

// An agent runs commands without a terminal and must not reach the prompts.
func TestS0NeedsATerminal(t *testing.T) {
	env := newDeliverTrustRootEnv(t)
	_, code, out := runCLIInDir(t, env.binPath, env.repoDir, []string{"G8S_STATE_DIR=" + env.stateDir, "G8S_DB=" + env.dbPath}, "s0", "keygen", "--json")
	if code == 0 || !strings.Contains(out, "interactive terminal") {
		t.Errorf("keygen without a terminal: %d %s", code, out)
	}
	if _, err := os.Stat(filepath.Join(env.stateDir, signing.S0PrivateKeyFile)); !os.IsNotExist(err) {
		t.Errorf("a key was written: %v", err)
	}
}

func TestS0DiffShowsTheSnapshot(t *testing.T) {
	repo := initGitRepo(t)
	t.Chdir(repo)
	for _, args := range [][]string{{"add", "f.txt"}, {"-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "f"}} {
		if err := os.WriteFile("f.txt", []byte("one\ntwo\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	diff := string(s0Diff("f.txt", []byte("one\nthree\n")))
	if !strings.Contains(diff, "-two") || !strings.Contains(diff, "+three") {
		t.Errorf("diff = %q", diff)
	}
	if got := string(s0Diff("new.txt", []byte("all of it"))); got != "all of it" {
		t.Errorf("new file = %q", got)
	}
}
