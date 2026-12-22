package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tamld/g8s/internal/cli"
	"github.com/tamld/g8s/internal/controlplane"
	"github.com/tamld/g8s/internal/harness"
	"github.com/tamld/g8s/internal/outcome"
	"github.com/tamld/g8s/internal/pathutil"
)

const outcomeUsage = "Usage: g8s outcome <record|list|floors|attribute|lint> [flags]"

type outcomeOptions struct {
	class, task, verdict, missed, wrongForm, attribution, note string
	explicitPacket                                             bool
	unit, window, value                                        string
	limit, misses                                              int
	light, strong, vague, explicit                             string
	promptFile                                                 string
}

func (o *outcomeOptions) flags(fs *flag.FlagSet, sub string) {
	if sub != "lint" {
		fs.StringVar(&o.class, "class", "", "task class")
	}
	switch sub {
	case "record":
		fs.StringVar(&o.task, "task", "", "stored task ID")
		fs.StringVar(&o.verdict, "verdict", "", "pass or fail")
		fs.StringVar(&o.missed, "missed", "", "comma-separated missing fields")
		fs.StringVar(&o.wrongForm, "wrong-form", "", "comma-separated fields with the wrong form")
		fs.BoolVar(&o.explicitPacket, "explicit-packet", false, "mark the explicit packet")
		fs.StringVar(&o.attribution, "attribution", "unknown", "packet, capability or unknown")
		fs.StringVar(&o.note, "note", "", "verification note")
		fs.StringVar(&o.unit, "cost-unit", "", "usd or window_pct")
		fs.StringVar(&o.window, "cost-window", "", "api, 5h, week or month")
		fs.StringVar(&o.value, "cost-value", "", "non-negative cost in the given unit")
	case "list":
		fs.IntVar(&o.limit, "limit", 50, "maximum entries, newest first")
	case "floors":
		fs.IntVar(&o.misses, "misses", outcome.DefaultMisses, "capability misses since last pass")
	case "attribute":
		fs.StringVar(&o.light, "light-model", "", "light model ID")
		fs.StringVar(&o.strong, "strong-model", "", "strong model ID")
		fs.StringVar(&o.vague, "vague", "", "vague packet fingerprint")
		fs.StringVar(&o.explicit, "explicit", "", "explicit packet fingerprint")
	case "lint":
		fs.StringVar(&o.promptFile, "prompt-file", "", "prompt file (default stdin)")
	default:
		exitUsage("outcome", sub, "", outcomeUsage, "", false)
	}
}

func runOutcome(args []string) {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		fmt.Println(outcomeUsage)
		return
	}
	sub := args[0]
	fs := flag.NewFlagSet("outcome "+sub, flag.ContinueOnError)
	_, traceID, jsonl, _ := cli.AddCommonFlags(fs)
	var opts outcomeOptions
	opts.flags(fs, sub)
	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		exitUsage("outcome", sub, *traceID, err.Error(), outcomeUsage, *jsonl)
	}
	if fs.NArg() != 0 {
		exitUsage("outcome", sub, *traceID, "unexpected positional argument", outcomeUsage, *jsonl)
	}
	opts.class = strings.TrimSpace(opts.class)
	data, code, err := opts.execute(sub, time.Now)
	if err != nil {
		if code == cli.CodeUsage {
			exitUsage("outcome", sub, *traceID, err.Error(), outcomeUsage, *jsonl)
		}
		exitRuntime("outcome", sub, *traceID, code, err, "", *jsonl)
	}
	env := cli.NewEnvelope("outcome_"+sub, "outcome", sub, data)
	env.TraceID = *traceID
	if err := cli.WriteResponse(os.Stdout, env, *jsonl); err != nil {
		exitRuntime("outcome", sub, *traceID, cli.CodeIO, err, "", *jsonl)
	}
	if warnings, ok := data.(outcomeLintResult); ok && len(warnings.Warnings) > 0 {
		os.Exit(1)
	}
}

func (o outcomeOptions) execute(sub string, now func() time.Time) (any, string, error) {
	switch sub {
	case "record":
		return o.record(now)
	case "lint":
		prompt, err := readOutcomePrompt(o.promptFile)
		if err != nil {
			return nil, cli.CodeIO, err
		}
		return outcomeLintResult{outcome.Lint(string(prompt))}, "", nil
	}
	entries, err := outcome.Read(pathutil.DefaultStateDir())
	if err != nil {
		return nil, cli.CodeIO, err
	}
	if o.class != "" {
		entries = slices.DeleteFunc(entries, func(e outcome.Entry) bool { return e.TaskClass != o.class })
	}
	switch sub {
	case "list":
		if o.limit < 1 {
			return nil, cli.CodeUsage, errors.New("--limit must be positive")
		}
		return map[string]any{"entries": outcome.NewestFirst(entries)[:min(o.limit, len(entries))]}, "", nil
	case "floors":
		if o.misses < 1 {
			return nil, cli.CodeUsage, errors.New("--misses must be positive")
		}
		return map[string]any{"floors": outcome.Floors(entries, o.misses)}, "", nil
	default:
		if o.class == "" || o.light == "" || o.strong == "" || o.vague == "" || o.explicit == "" || o.light == o.strong || o.vague == o.explicit {
			return nil, cli.CodeUsage, errors.New("attribute requires --class, distinct --light-model and --strong-model, and distinct --vague and --explicit fingerprints")
		}
		return outcome.Attribute(o.newestRuns(entries)), "", nil
	}
}

type outcomeLintResult struct {
	Warnings []outcome.Warning `json:"warnings"`
}

func readOutcomePrompt(file string) ([]byte, error) {
	if file == "" || file == "-" {
		return io.ReadAll(os.Stdin)
	}
	if err := harness.ValidateScopePath(file); err != nil {
		return nil, err
	}
	return os.ReadFile(file)
}

func (o outcomeOptions) newestRuns(entries []outcome.Entry) outcome.Runs {
	latest := func(fingerprint, model string) *outcome.Entry {
		var found *outcome.Entry
		for i := range entries {
			e := &entries[i]
			if e.PacketFingerprint != fingerprint || e.Model != model {
				continue
			}
			if found == nil || !e.RecordedAt.Before(found.RecordedAt) {
				found = e
			}
		}
		return found
	}
	return outcome.Runs{
		VagueLight:     latest(o.vague, o.light),
		VagueStrong:    latest(o.vague, o.strong),
		ExplicitLight:  latest(o.explicit, o.light),
		ExplicitStrong: latest(o.explicit, o.strong),
	}
}

func (o outcomeOptions) record(now func() time.Time) (any, string, error) {
	if strings.TrimSpace(o.task) == "" {
		return nil, cli.CodeUsage, errors.New("--task is required")
	}
	db, err := databasePath()
	if err != nil {
		return nil, cli.CodeIO, err
	}
	store, err := controlplane.NewControlPlane(db, now)
	if err != nil {
		return nil, cli.CodeRuntime, err
	}
	task, err := store.GetTask(context.Background(), o.task)
	if err := errors.Join(err, store.Close()); err != nil {
		return nil, cli.CodeRuntime, err
	}
	if task == nil {
		return nil, cli.CodeNotFound, fmt.Errorf("unknown task: %s", o.task)
	}
	entry, err := o.entryFromRequest(task.Request)
	if err != nil {
		return nil, cli.CodeUsage, err
	}
	entry.RecordedAt = now().UTC()
	if err := entry.Validate(); err != nil {
		return nil, cli.CodeUsage, err
	}
	return entry, cli.CodeIO, outcome.Append(pathutil.DefaultStateDir(), entry)
}

func (o outcomeOptions) entryFromRequest(raw json.RawMessage) (outcome.Entry, error) {
	var req struct {
		Prompt, Provider, Model, Effort string
		TaskClass                       string `json:"task_class"`
		PromptHash                      string `json:"prompt_hash"`
		Redacted                        bool   `json:"prompt_redacted"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return outcome.Entry{}, err
	}
	if o.class == "" {
		o.class = req.TaskClass
	}
	fingerprint := req.PromptHash
	if !req.Redacted && req.Prompt != "" {
		fingerprint = outcome.Fingerprint(req.Prompt)
	}
	e := outcome.Entry{
		TaskID: o.task, TaskClass: o.class, Provider: req.Provider, Model: req.Model, Effort: req.Effort,
		PacketFingerprint: fingerprint, PacketExplicit: o.explicitPacket, Verified: o.verdict,
		Missed: strings.Split(o.missed, ","), WrongForm: strings.Split(o.wrongForm, ","),
		Attribution: o.attribution, Note: o.note,
	}
	if o.unit != "" || o.window != "" || o.value != "" {
		value, err := strconv.ParseFloat(o.value, 64)
		if err != nil {
			return outcome.Entry{}, fmt.Errorf("invalid --cost-value: %w", err)
		}
		e.Cost = &outcome.Cost{Unit: o.unit, Window: o.window, Value: value}
	}
	e.Normalize()
	return e, nil
}

func appendOutcomeWarning(warnings []string, class, provider, model string) []string {
	entries, err := outcome.Read(pathutil.DefaultStateDir())
	if err != nil {
		return append(warnings, "could not check outcome floor: "+err.Error())
	}
	for _, f := range outcome.Floors(entries, outcome.DefaultMisses) {
		if f.TaskClass == class && f.Provider == provider && f.Model == model {
			return append(warnings, fmt.Sprintf("%s/%s is below the floor for task class %s (%d capability misses since last pass)", provider, model, class, f.Misses))
		}
	}
	return warnings
}
