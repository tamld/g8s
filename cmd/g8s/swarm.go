package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/tamld/g8s/internal/cli"
	"github.com/tamld/g8s/internal/policy"
	"github.com/tamld/g8s/internal/provider"
	"github.com/tamld/g8s/internal/swarm"
)

type swarmOptions struct {
	verifiers                         []string
	effort, authorModel, authorFamily string
	timeout                           time.Duration
	maxTokens                         int
	traceID                           string
	jsonl                             bool
}

func (o *swarmOptions) addVerifier(value string) error {
	name, model, ok := strings.Cut(value, "/")
	if !ok || strings.TrimSpace(name) == "" || strings.TrimSpace(model) == "" || name != strings.TrimSpace(name) || model != strings.TrimSpace(model) {
		return errors.New("expected provider/model")
	}
	if slices.Contains(o.verifiers, value) {
		return fmt.Errorf("duplicate verifier %q", value)
	}
	o.verifiers = append(o.verifiers, value)
	return nil
}

func runSwarm(args []string) {
	const usage = "g8s swarm verify --items items.jsonl --verifier provider/model [--verifier provider/model ...]"
	if len(args) == 0 || args[0] != "verify" {
		exitUsage("swarm", "", "", "expected verify", usage, false)
	}
	fs := flag.NewFlagSet("swarm verify", flag.ContinueOnError)
	_, traceID, jsonl, jsonMode := cli.AddCommonFlagsWithDefaults(fs, false)
	var opts swarmOptions
	itemsPath := fs.String("items", "", "input JSONL file")
	fs.Func("verifier", "provider/model (repeatable)", opts.addVerifier)
	mode := fs.String("decide", swarm.AnyFlag, "any-flag or majority")
	concurrency := fs.Int("concurrency", 4, "maximum simultaneous calls")
	fs.DurationVar(&opts.timeout, "timeout", 120*time.Second, "timeout per call")
	fs.IntVar(&opts.maxTokens, "max-tokens", 4096, "maximum output tokens per call")
	fs.StringVar(&opts.effort, "effort", "", "reasoning effort")
	fs.StringVar(&opts.authorModel, "author-model", "", "author model for policy checks")
	fs.StringVar(&opts.authorFamily, "author-family", "", "author family for policy checks")
	recordsPath := fs.String("records", "", "output JSONL file")
	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		exitUsage("swarm", "verify", *traceID, err.Error(), usage, *jsonl)
	}
	if fs.NArg() != 0 || *itemsPath == "" || len(opts.verifiers) == 0 {
		exitUsage("swarm", "verify", *traceID, "expected --items and at least one --verifier", usage, *jsonl)
	}
	if *concurrency <= 0 || opts.timeout <= 0 || opts.maxTokens <= 0 || (*mode != swarm.AnyFlag && *mode != swarm.Majority) {
		exitUsage("swarm", "verify", *traceID, "use positive limits and --decide any-flag or majority", usage, *jsonl)
	}
	raw, err := os.ReadFile(*itemsPath)
	if err != nil {
		exitRuntime("swarm", "verify", *traceID, cli.CodeIO, err, "", *jsonl)
	}
	input := string(raw)
	items, err := swarm.ReadItems(strings.NewReader(input))
	if err != nil {
		exitUsage("swarm", "verify", *traceID, err.Error(), usage, *jsonl)
	}
	opts.traceID, opts.jsonl = *traceID, *jsonl
	ctx := context.Background()
	call := opts.prepare(ctx, input)
	records := swarm.Run(ctx, items, opts.verifiers, *concurrency, call)
	if *recordsPath != "" {
		if err := writeSwarmRecords(*recordsPath, records); err != nil {
			exitRuntime("swarm", "verify", *traceID, cli.CodeIO, err, "", *jsonl)
		}
	}
	reportSwarm("swarm", "verify", records, *mode, *traceID, *jsonMode, *jsonl)
}

// Resolve and admit the full list before starting any model call.
func (o swarmOptions) prepare(ctx context.Context, input string) swarm.Call {
	providers := make(map[string]provider.Provider)
	for _, v := range o.verifiers {
		name, model, _ := strings.Cut(v, "/")
		p, err := resolveCallableProvider(ctx, name)
		if err != nil {
			exitUsage("swarm", "verify", o.traceID, err.Error(), "Configure the provider in providers.json", o.jsonl)
		}
		if err := policy.Admit(ctx, policy.Request{
			Entrypoint: "swarm", Provider: p.Name(), Model: model, Role: "verifier", Permission: "supplied_text",
			Effort: o.effort, AuthorModel: o.authorModel, AuthorFamily: o.authorFamily, Prompt: input,
		}); err != nil {
			exitSubmitError("swarm", o.traceID, err, "", o.jsonl)
		}
		providers[v] = p
	}
	return func(ctx context.Context, v, prompt string) (swarm.Answer, error) {
		ctx, cancel := context.WithTimeout(ctx, o.timeout)
		defer cancel()
		_, model, _ := strings.Cut(v, "/")
		res, err := callVerifier(ctx, providers[v], provider.Spec{
			Brief: prompt, Model: model, Effort: o.effort, MaxTokens: o.maxTokens, Timeout: o.timeout, TraceID: o.traceID,
			Role: "verifier", Permission: "supplied_text",
		})
		return swarm.Answer{Text: res.Stdout, InputTokens: res.InputTokens, OutputTokens: res.OutputTokens}, err
	}
}

func writeSwarmRecords(path string, records []swarm.Record) (err error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	if err := f.Chmod(0o600); err != nil {
		return err
	}
	enc := json.NewEncoder(f)
	for _, r := range records {
		if err := enc.Encode(r); err != nil {
			return err
		}
	}
	return nil
}
