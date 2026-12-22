package main

import (
	"bytes"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/tamld/g8s/internal/cli"
	"github.com/tamld/g8s/internal/swarm"
)

type swarmTotals struct {
	Calls        int   `json:"calls"`
	Errors       int   `json:"errors"`
	InputTokens  int   `json:"input_tokens"`
	OutputTokens int   `json:"output_tokens"`
	P50Ms        int64 `json:"p50_ms"`
	MaxMs        int64 `json:"max_ms"`
}

func summarizeSwarm(records []swarm.Record) swarmTotals {
	totals := swarmTotals{Calls: len(records)}
	latencies := make([]int64, len(records))
	for i, r := range records {
		if r.Error != "" {
			totals.Errors++
		}
		totals.InputTokens += r.InputTokens
		totals.OutputTokens += r.OutputTokens
		latencies[i] = r.LatencyMs
	}
	if len(latencies) > 0 {
		slices.Sort(latencies)
		totals.P50Ms = latencies[(len(latencies)-1)/2]
		totals.MaxMs = latencies[len(latencies)-1]
	}
	return totals
}

func convergeRecords(files []string, mode, traceID string, jsonMode, jsonl bool) {
	var records []swarm.Record
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			exitRuntime("converge", "", traceID, cli.CodeIO, err, "", jsonl)
		}
		rows, err := swarm.ReadRecords(bytes.NewReader(raw))
		if err != nil {
			exitUsage("converge", "", traceID, fmt.Sprintf("%s: %v", file, err), "Supply verifier records in JSONL format", jsonl)
		}
		records = append(records, rows...)
	}
	reportSwarm("converge", "", records, mode, traceID, jsonMode, jsonl)
}

func reportSwarm(cmd, sub string, records []swarm.Record, mode, traceID string, jsonMode, jsonl bool) {
	decisions, err := swarm.Decide(records, mode, nil)
	if err != nil {
		exitUsage(cmd, sub, traceID, err.Error(), "Use unique item/verifier pairs and --decide any-flag or majority", jsonl)
	}
	totals := summarizeSwarm(records)
	failed := false
	for _, d := range decisions {
		if d.Decision == "pass" {
			continue
		}
		failed = true
		if !jsonMode && !jsonl {
			fmt.Printf("%q %s flagged=%s held=%s\n", d.Item, d.Decision, strings.Join(d.Flagged, ","), strings.Join(d.Held, ","))
		}
	}
	if jsonMode || jsonl {
		data := struct {
			Mode      string           `json:"mode"`
			Decisions []swarm.Decision `json:"decisions"`
			Totals    swarmTotals      `json:"totals"`
			Records   []swarm.Record   `json:"records"`
		}{mode, decisions, totals, records}
		env := cli.NewEnvelope("swarm_report", cmd, sub, data)
		env.TraceID = traceID
		if err := cli.WriteResponse(os.Stdout, env, jsonl); err != nil {
			exitRuntime(cmd, sub, traceID, cli.CodeIO, err, "", jsonl)
		}
	} else {
		fmt.Printf("items=%d calls=%d errors=%d input_tokens=%d output_tokens=%d p50=%dms max=%dms\n", len(decisions), totals.Calls, totals.Errors, totals.InputTokens, totals.OutputTokens, totals.P50Ms, totals.MaxMs)
	}
	if failed {
		os.Exit(1)
	}
}
