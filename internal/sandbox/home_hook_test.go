package sandbox

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"testing"
	"time"
)

func TestProviderHomeHook(t *testing.T) {
	fakeOperatorHome(t, nil)
	for _, path := range []string{"queued", "direct"} {
		for _, outcome := range []string{"success", "failure", "cancel", "timeout"} {
			t.Run(path+"/"+outcome, func(t *testing.T) {
				calls := 0
				var seen string
				hook := func(family, home string) error {
					calls++
					seen = home
					if _, err := os.Stat(home); err != nil || family != "codex" {
						t.Errorf("hook %q %q: %v", family, home, err)
					}
					return errors.New("simulated hook failure")
				}
				argv := []string{os.Args[0], "-test.run=^TestHomeChild$"}
				var cleanup func()
				if path == "direct" {
					_, fn, err := TemporaryProviderHome("codex", argv, "", hook)
					if err != nil {
						t.Fatal(err)
					}
					cleanup = fn
				} else {
					prep, err := Prepare(Config{Argv: argv, ProviderName: "codex", StateDir: t.TempDir(), NoSandbox: true, Permission: "read_only", BeforeHomeRemoval: hook})
					if err != nil {
						t.Fatal(err)
					}
					cleanup = prep.Cleanup
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if outcome == "timeout" {
					var stop context.CancelFunc
					ctx, stop = context.WithTimeout(ctx, time.Millisecond)
					defer stop()
				}
				cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
				cmd.Env = append(os.Environ(), "G8S_TEST_HOME_CHILD="+outcome)
				if err := cmd.Start(); err != nil && ctx.Err() == nil {
					t.Fatal(err)
				}
				if outcome == "cancel" {
					cancel()
				}
				err := cmd.Wait()
				cleanup()
				cleanup()
				if (err == nil) != (outcome == "success") || calls != 1 {
					t.Fatalf("run=%v calls=%d", err, calls)
				}
				if _, err := os.Stat(seen); !os.IsNotExist(err) {
					t.Fatalf("home still present: %v", err)
				}
			})
		}
	}
}

func TestHomeChild(t *testing.T) {
	switch os.Getenv("G8S_TEST_HOME_CHILD") {
	case "failure":
		os.Exit(2)
	case "timeout", "cancel":
		time.Sleep(5 * time.Second)
	}
}
