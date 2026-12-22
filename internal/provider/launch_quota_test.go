package provider

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestProviderExitBeforeHomeCleanup(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	entered := make(chan struct{})
	release := make(chan struct{})
	h := newProcessHandleWithCleanup("codex", cmd, time.Now(), new(bytes.Buffer), new(bytes.Buffer), func() {
		close(entered)
		<-release
	})
	<-entered
	cancel()
	time.AfterFunc(100*time.Millisecond, func() { close(release) })
	receipt, err := h.Wait(ctx)
	if err != nil || receipt.Status != "COMPLETED" {
		t.Fatalf("cleanup changed exit: %s %v", receipt.Status, err)
	}
}

func TestDirectQuotaHarvest(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("G8S_STATE_DIR", t.TempDir())
	for _, exit := range []string{"success", "failure"} {
		h, err := startCLI("codex", os.Args[0], []string{"-test.run=^TestDirectQuotaChild$", "--", "exec", exit}, Spec{Permission: "read_only", WorktreeDir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		receipt, err := h.Wait(t.Context())
		if (err == nil) != (exit == "success") || receipt.QuotaUsage == nil || len(receipt.QuotaUsage.Windows) != 1 || receipt.QuotaUsage.Windows[0].UsedPct != 73 {
			t.Fatalf("receipt=%+v err=%v", receipt, err)
		}
	}
	if _, err := os.Stat(filepath.Join(os.Getenv("G8S_STATE_DIR"), "quota", "codex.json")); err != nil {
		t.Fatal(err)
	}
}

func TestDirectQuotaChild(t *testing.T) {
	if len(os.Args) < 4 || os.Args[len(os.Args)-2] != "read-only" {
		return
	}
	root := os.Getenv("CODEX_HOME")
	if filepath.Base(filepath.Dir(root)) != "provider-home" {
		t.Fatalf("unexpected codex home %q", root)
	}
	dir := filepath.Join(root, "sessions")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	data := fmt.Sprintf(`{"timestamp":%q,"rate_limits":{"primary":{"used_percent":73,"window_minutes":300,"resets_at":%d}}}`, now.Format(time.RFC3339Nano), now.Add(time.Hour).Unix())
	if err := os.WriteFile(filepath.Join(dir, "session.jsonl"), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	if os.Args[len(os.Args)-1] == "failure" {
		os.Exit(2)
	}
}
