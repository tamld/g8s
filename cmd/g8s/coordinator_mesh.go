package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"

	"github.com/tamld/g8s/internal/cli"
	"github.com/tamld/g8s/internal/mesh"
)

func runCoordinatorMesh(args []string) {
	if tier := strings.ToUpper(strings.TrimSpace(os.Getenv("G8S_TIER"))); tier == "F1" || tier == "F2" {
		jsonl := false
		for _, a := range args {
			if a == "--jsonl" {
				jsonl = true
				break
			}
		}
		exitRuntime("coordinator", "mesh", "", cli.CodeDenied, fmt.Errorf("coordinator protocol is F0-only: worker tier %s is forbidden", tier), "Coordinator operations require F0 tier authority", jsonl)
	}

	fs := flag.NewFlagSet("coordinator mesh", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.Usage = func() { coordinatorMeshUsage(fs) }

	_, traceID, jsonl, _ := cli.AddCommonFlagsWithDefaults(fs, true)
	meshDirFlag := fs.String("mesh-dir", os.Getenv("G8S_MESH_DIR"), "path to mesh state directory (defaults to G8S_MESH_DIR)")
	opFlag := fs.String("op", "", "mesh operation to execute (required)")
	inputFlag := fs.String("input", "", "optional path to JSON input file, '-' for stdin, or inline JSON (missing input uses {})")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(0)
		}
		exitUsage("coordinator", "mesh", *traceID, err.Error(), "usage: g8s coordinator mesh --mesh-dir <dir> --op <operation> [--input <file|-|json>] [--json]", *jsonl)
	}

	op := strings.TrimSpace(*opFlag)
	if op == "" {
		exitUsage("coordinator", "mesh", *traceID, "--op is required", "Valid operations: "+strings.Join(mesh.Operations(), ", "), *jsonl)
	}
	if err := mesh.CheckOperation(op); err != nil {
		exitUsage("coordinator", "mesh", *traceID, err.Error(), "Use --op list for input schemas", *jsonl)
	}
	meshDir := strings.TrimSpace(*meshDirFlag)
	if meshDir == "" && !mesh.IsDiscovery(op) {
		exitUsage("coordinator", "mesh", *traceID, "--mesh-dir is required (or set G8S_MESH_DIR)", "Provide --mesh-dir <dir> or export G8S_MESH_DIR=<dir>", *jsonl)
	}

	inputData := []byte("{}")
	inputVal := strings.TrimSpace(*inputFlag)
	if inputVal != "" {
		var r io.Reader
		var closer io.Closer

		if inputVal == "-" {
			r = os.Stdin
		} else if strings.HasPrefix(inputVal, "{") || strings.HasPrefix(inputVal, "[") {
			if info, err := os.Stat(inputVal); err != nil || info.IsDir() {
				r = strings.NewReader(inputVal)
			} else {
				f, err := os.Open(inputVal)
				if err != nil {
					exitRuntime("coordinator", "mesh", *traceID, cli.CodeIO, fmt.Errorf("open input file: %w", err), "Ensure input file is accessible", *jsonl)
				}
				closer = f
				r = f
			}
		} else {
			f, err := os.Open(inputVal)
			if err != nil {
				exitRuntime("coordinator", "mesh", *traceID, cli.CodeIO, fmt.Errorf("open input file: %w", err), "Provide a valid file path or JSON input", *jsonl)
			}
			closer = f
			r = f
		}

		if closer != nil {
			defer closer.Close()
		}

		data, err := io.ReadAll(io.LimitReader(r, 16385))
		if err != nil {
			exitRuntime("coordinator", "mesh", *traceID, cli.CodeIO, fmt.Errorf("read input: %w", err), "", *jsonl)
		}
		if len(data) > 16384 {
			exitRuntime("coordinator", "mesh", *traceID, cli.CodeInvalid, errors.New("input exceeds maximum size of 16384 bytes"), "Provide input <= 16384 bytes", *jsonl)
		}

		trimmed := strings.TrimSpace(string(data))
		if len(trimmed) == 0 {
			inputData = []byte("{}")
		} else {
			if !json.Valid(data) {
				exitRuntime("coordinator", "mesh", *traceID, cli.CodeInvalid, errors.New("input is not valid JSON"), "Provide valid JSON input", *jsonl)
			}
			inputData = data
		}
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	resRaw, err := mesh.ExecuteInDir(ctx, meshDir, op, inputData)
	if err != nil {
		exitRuntime("coordinator", "mesh", *traceID, cli.CodeRuntime, err, "", *jsonl)
	}

	if len(resRaw) == 0 {
		resRaw = json.RawMessage("{}")
	}

	env := cli.NewEnvelope("coordinator_mesh", "coordinator", "mesh", resRaw)
	env.TraceID = *traceID
	if err := cli.WriteResponse(os.Stdout, env, *jsonl); err != nil {
		exitRuntime("coordinator", "mesh", *traceID, cli.CodeIO, err, "", *jsonl)
	}
}

func coordinatorMeshUsage(fs *flag.FlagSet) {
	out := fs.Output()
	fmt.Fprintln(out, "Usage: g8s coordinator mesh --op <operation> [--mesh-dir <dir>] [--input <file|-|json>]")
	fs.PrintDefaults()
	fmt.Fprintln(out, `Use --op list or --op describe --input '{"op":"claim"}' without a ledger.`)
	raw, err := mesh.ExecuteInDir(context.Background(), "", "list", json.RawMessage("{}"))
	if err != nil {
		fmt.Fprintln(out, err)
		return
	}
	var catalog map[string]struct {
		Description string
		Properties  map[string]json.RawMessage
		Required    []string
	}
	if err := json.Unmarshal(raw, &catalog); err != nil {
		fmt.Fprintln(out, err)
		return
	}
	for _, name := range slices.Sorted(maps.Keys(catalog)) {
		op := catalog[name]
		fmt.Fprintf(out, "\n%s  %s\n", name, op.Description)
		for _, field := range slices.Sorted(maps.Keys(op.Properties)) {
			need := "optional"
			if slices.Contains(op.Required, field) {
				need = "required"
			}
			fmt.Fprintf(out, "  %-18s %s  %s\n", field, need, op.Properties[field])
		}
	}
}
