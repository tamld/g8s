package main

import (
	"errors"
	"os"

	"github.com/tamld/g8s/internal/cli"
	"github.com/tamld/g8s/internal/policy"
)

// exitSubmitError ends a command whose request was not accepted. A policy
// refusal keeps its rule in the envelope's data, so that a caller can act on it.
func exitSubmitError(cmd, traceID string, err error, hint string, jsonl bool) {
	var refusal *policy.Refusal
	if !errors.As(err, &refusal) {
		exitRuntime(cmd, "", traceID, cli.CodeRuntime, err, hint, jsonl)
		return
	}
	if traceID == "" {
		traceID = cli.GenerateTraceID()
	}
	env := cli.NewErrorEnvelope(cmd, "", traceID, policy.Code, refusal.Error(), "", "")
	markRefusal(&env, err)
	if err := cli.WriteResponse(os.Stderr, env, jsonl); err != nil {
		os.Exit(2)
	}
	os.Exit(1)
}

// markRefusal turns an error envelope into the structured policy form. Other
// errors leave the envelope as it is.
func markRefusal(env *cli.Envelope, err error) {
	var refusal *policy.Refusal
	if !errors.As(err, &refusal) {
		return
	}
	env.Data = refusal.Data()
	env.Error.Code = policy.Code
	env.Error.Hint = "Change the request to satisfy the rule, or change the policy file"
}
