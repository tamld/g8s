package policy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"strings"
	"time"
)

const (
	defaultHookTimeout = 30 * time.Second
	maxHookReason      = 2000
)

// run starts the hook with the request on standard input. Exit code 0 admits
// the request; anything else, including a hook that cannot start, refuses it.
func (h *Hook) run(ctx context.Context, req Request) error {
	timeout := defaultHookTimeout
	if h.TimeoutSeconds > 0 {
		timeout = time.Duration(h.TimeoutSeconds) * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	input, err := json.Marshal(req)
	if err != nil {
		return refuse(RulePreSubmit, "encode request: %v", err)
	}
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, h.Command[0], h.Command[1:]...)
	cmd.Stdin = bytes.NewReader(input)
	cmd.Stderr = &stderr
	// A grandchild that keeps stderr open must not hold the submit forever.
	cmd.WaitDelay = time.Second
	err = cmd.Run()
	if err == nil {
		return nil
	}
	reason := strings.TrimSpace(strings.ToValidUTF8(stderr.String(), "?"))
	if len(reason) > maxHookReason {
		reason = strings.ToValidUTF8(reason[:maxHookReason], "") + "..."
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return refuse(RulePreSubmit, "hook did not finish within %s", timeout)
	}
	if reason == "" {
		reason = "hook failed: " + err.Error()
	}
	return refuse(RulePreSubmit, "%s", reason)
}
