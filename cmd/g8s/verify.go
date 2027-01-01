package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/tamld/g8s/internal/cli"
	"github.com/tamld/g8s/internal/controlplane"
	"github.com/tamld/g8s/internal/featuremap"
	"github.com/tamld/g8s/internal/pathutil"
	"github.com/tamld/g8s/internal/receipt"
	"github.com/tamld/g8s/internal/verifier"
	"github.com/tamld/g8s/internal/worker"
)

// runVerify runs verifier-class checks on a task (issue #515).
func runVerify(args []string) {
	code := runVerifyWithIO(args, os.Stdout, os.Stderr, "")
	if code != 0 {
		os.Exit(code)
	}
}

// runVerifyWithIO executes the verify command and writes output to stdout/stderr.
func runVerifyWithIO(args []string, stdout, stderr io.Writer, dbPathOverride string, verifierOpts ...verifier.Option) int {
	var claimFenceCheck func() error
	var claim *receipt.ClaimBinding
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	fs.SetOutput(stderr)
	actor, traceID, jsonl, jsonMode := cli.AddCommonFlagsWithDefaults(fs, true)
	_ = actor
	_ = jsonMode

	taskFlag := fs.String("task", "", "task ID to verify")
	fs.StringVar(taskFlag, "task-id", "", "alias for --task")
	asTaskFlag := fs.String("as-task", "", "caller task ID (self-grade guard)")
	overrideReasonFlag := fs.String("override-reason", "", "F0 override rationale for advisory diff-guard signals (#595)")
	briefFlag := fs.String("brief", "", "brief ID to load Definition of Done items from")
	featureFlag := fs.String("feature", "", "feature ID from .g8s/feature-map.yml to verify (includes blast_radius.direct_consumers)")
	repoFlag := fs.String("repo", "", "repository or worktree root directory")
	worktreeFlag := fs.String("worktree", "", "explicit worktree directory for verification")
	holdoutDirFlag := fs.String("holdout-dir", "", "out-of-worktree holdout test directory")
	blindPacketFlag := fs.Bool("blind-packet", false, "generate sanitized Double-Blind Review Packet")
	canaryMutantFlag := fs.Bool("canary-mutant", false, "run Seeded Mutant Canary sensitivity check")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		exitUsageWithWriter(stderr, "verify", "", *traceID, err.Error(), "", *jsonl)
		return 2
	}

	taskID := *taskFlag
	if taskID == "" && fs.NArg() > 0 {
		taskID = fs.Arg(0)
	}

	isStandaloneFeature := false
	if taskID == "" {
		if strings.TrimSpace(*featureFlag) != "" {
			taskID = "feature-" + strings.TrimSpace(*featureFlag)
			isStandaloneFeature = true
		} else {
			exitUsageWithWriter(stderr, "verify", "", *traceID, "usage: g8s verify --task <id> [--as-task <id>] [--brief <brief-id>] [--override-reason <text>]", "Provide a task ID", *jsonl)
			return 2
		}
	}

	var target verifier.TaskRef
	var targetRepoDir string
	var verifiedTask *controlplane.Task
	var cpStore *controlplane.Store

	if isStandaloneFeature {
		target = verifier.TaskRef{
			ID:             taskID,
			OverrideReason: strings.TrimSpace(*overrideReasonFlag),
		}
		if *briefFlag != "" {
			dbPath := dbPathOverride
			if dbPath == "" {
				var err error
				dbPath, err = databasePath()
				if err != nil {
					exitRuntimeWithWriter(stderr, "verify", "", *traceID, cli.CodeIO, err, "", *jsonl)
					return 1
				}
			}

			store, err := controlplane.NewControlPlane(dbPath, nil)
			if err != nil {
				exitRuntimeWithWriter(stderr, "verify", "", *traceID, cli.CodeRuntime, err, "", *jsonl)
				return 1
			}
			defer store.Close()

			ctx := context.Background()
			b, err := store.GetBrief(ctx, *briefFlag)
			if err != nil {
				exitRuntimeWithWriter(stderr, "verify", "", *traceID, cli.CodeNotFound, fmt.Errorf("brief %q not found: %w", *briefFlag, err), "Check brief ID with 'g8s brief show'", *jsonl)
				return 1
			}
			target.DoDItems = verifier.ParseBriefDoDItems(b.DodMD)
		}
	} else {
		dbPath := dbPathOverride
		if dbPath == "" {
			var err error
			dbPath, err = databasePath()
			if err != nil {
				exitRuntimeWithWriter(stderr, "verify", "", *traceID, cli.CodeIO, err, "", *jsonl)
				return 1
			}
		}

		store, err := controlplane.NewControlPlane(dbPath, nil)
		if err != nil {
			exitRuntimeWithWriter(stderr, "verify", "", *traceID, cli.CodeRuntime, err, "", *jsonl)
			return 1
		}
		defer store.Close()
		cpStore = store

		ctx := context.Background()
		task, err := store.GetTask(ctx, taskID)
		if err != nil {
			exitRuntimeWithWriter(stderr, "verify", "", *traceID, cli.CodeRuntime, err, "", *jsonl)
			return 1
		}
		if task == nil {
			exitRuntimeWithWriter(stderr, "verify", "", *traceID, cli.CodeNotFound, fmt.Errorf("task %q not found", taskID), "Verify the task ID with 'g8s tasks'", *jsonl)
			return 1
		}
		verifiedTask = task

		target = verifier.TaskRef{
			ID:             taskID,
			OverrideReason: strings.TrimSpace(*overrideReasonFlag),
		}

		// Extract receipt_id and allowed_paths from task payload/request
		var reqPayload struct {
			ClaimBinding *receipt.ClaimBinding `json:"claim_binding"`
			Permission   string                `json:"permission"`
			ReceiptID    string                `json:"receipt_id"`
			AllowedPaths []string              `json:"allowed_paths"`
			ScopeRoot    string                `json:"scope_root"`
			AddDirs      []string              `json:"add_dirs"`
		}
		if len(task.Request) > 0 {
			_ = json.Unmarshal(task.Request, &reqPayload)
		}

		target.ReceiptID = reqPayload.ReceiptID
		target.AllowedPaths = reqPayload.AllowedPaths

		if target.ReceiptID != "" {
			rcPath := filepath.Join(filepath.Dir(dbPath), "receipts.db")
			paths, binding, err := verifyProjection(ctx, rcPath, target.ReceiptID)
			if err != nil || (reqPayload.ClaimBinding != nil && !reqPayload.ClaimBinding.SameScope(binding)) {
				if err == nil {
					err = errors.New("claim differs from request")
				}
				exitRuntimeWithWriter(stderr, "verify", "claim-fence", *traceID, cli.CodeDenied, fmt.Errorf("%w: verify refused receipt %s: %v", receipt.ErrClaimFenceStale, target.ReceiptID, err), "Inspect with g8s receipt show "+target.ReceiptID, *jsonl)
				return 1
			}
			target.AllowedPaths = paths
			reqPayload.ClaimBinding = binding
		}

		targetRepoDir = strings.TrimSpace(reqPayload.ScopeRoot)
		if targetRepoDir == "" && len(reqPayload.AddDirs) > 0 {
			targetRepoDir = strings.TrimSpace(reqPayload.AddDirs[0])
		}

		// Fix L3: Inspect task.Result for deliverable pointer or dod_matrix
		var taskRes struct {
			Deliverable *struct {
				Mode string `json:"mode"`
				Dir  string `json:"dir"`
			} `json:"deliverable"`
			DoDMatrix []verifier.DoDItemStatus `json:"dod_matrix"`
		}
		if len(task.Result) > 0 {
			_ = json.Unmarshal(task.Result, &taskRes)
		}
		if len(taskRes.DoDMatrix) > 0 {
			target.ReportedDoD = taskRes.DoDMatrix
		}
		if taskRes.Deliverable != nil && taskRes.Deliverable.Mode == "worktree" && strings.TrimSpace(taskRes.Deliverable.Dir) != "" {
			wtDir := strings.TrimSpace(taskRes.Deliverable.Dir)
			if fi, err := os.Stat(wtDir); err == nil && fi.IsDir() {
				target.WorktreeDir = wtDir
				targetRepoDir = wtDir
			}
		}

		claimFenceCheck = func() error {
			if reqPayload.ClaimBinding == nil {
				return nil
			}
			if tier := strings.ToUpper(os.Getenv("G8S_TIER")); tier == "F1" || tier == "F2" {
				return receipt.ErrClaimFenceStale
			}
			binding, err := worker.LoadClaimFence(ctx, filepath.Join(filepath.Dir(dbPath), "receipts.db"), target.ReceiptID)
			if err != nil {
				return err
			}
			if !reqPayload.ClaimBinding.SameScope(binding) {
				return receipt.ErrClaimFenceStale
			}
			claim = binding
			_, err = worker.VerifyWorktreeDiffScope(target.WorktreeDir, reqPayload.Permission, target.AllowedPaths, binding)
			return err
		}
		if *briefFlag != "" {
			b, err := store.GetBrief(ctx, *briefFlag)
			if err != nil {
				exitRuntimeWithWriter(stderr, "verify", "", *traceID, cli.CodeNotFound, fmt.Errorf("brief %q not found: %w", *briefFlag, err), "Check brief ID with 'g8s brief show'", *jsonl)
				return 1
			}
			target.DoDItems = verifier.ParseBriefDoDItems(b.DodMD)
		}
	}

	caller := verifier.TaskRef{}
	if *asTaskFlag != "" {
		caller.ID = *asTaskFlag
	}

	// Self-grade guard normalization (issue #517 D-01)
	normCaller := strings.TrimSpace(caller.ID)
	normTarget := strings.TrimSpace(target.ID)
	if normCaller != "" && normTarget != "" && strings.EqualFold(normCaller, normTarget) {
		exitRuntimeWithWriter(stderr, "verify", "", *traceID, cli.CodeInvalid, verifier.ErrSelfGrade, "", *jsonl)
		return 1
	}

	if strings.TrimSpace(*repoFlag) != "" && targetRepoDir == "" {
		targetRepoDir = strings.TrimSpace(*repoFlag)
		if target.WorktreeDir == "" {
			target.WorktreeDir = targetRepoDir
		}

	}
	if wt := strings.TrimSpace(*worktreeFlag); wt != "" {
		if fi, err := os.Stat(wt); err == nil && fi.IsDir() {
			target.WorktreeDir = wt
			targetRepoDir = wt
		}
	}

	readLock, err := lockReader(targetRepoDir, verifyWait)
	if err != nil {
		exitRuntimeWithWriter(stderr, "verify", "workspace", *traceID, cli.CodeConflict, fmt.Errorf("verify %s refused: %w", taskID, err), "After delivery run g8s verify --task "+taskID, *jsonl)
		return 1
	}
	if readLock != nil {
		defer giveBack(readLock)
	}
	if claimFenceCheck != nil {
		if err := claimFenceCheck(); err != nil {
			exitRuntimeWithWriter(stderr, "verify", "claim-fence", *traceID, cli.CodeDenied, err, "Inspect with g8s receipt show "+target.ReceiptID, *jsonl)
			return 1
		}
	}
	if featureFlagVal := strings.TrimSpace(*featureFlag); featureFlagVal != "" {
		fmRoot := targetRepoDir
		if fmRoot == "" {
			fmRoot = "."
		}
		fmPath := filepath.Join(fmRoot, featuremap.DefaultFeatureMapPath)
		fm, err := featuremap.Load(fmPath)
		if err != nil {
			exitRuntimeWithWriter(stderr, "verify", "", *traceID, cli.CodeNotFound, err, "Ensure .g8s/feature-map.yml exists", *jsonl)
			return 1
		}

		nodes, err := fm.ResolveTransitiveFeatures(featureFlagVal)
		if err != nil {
			exitRuntimeWithWriter(stderr, "verify", "", *traceID, cli.CodeNotFound, err, "Check feature ID with 'g8s feature list'", *jsonl)
			return 1
		}

		target.FeatureID = featureFlagVal
		target.SpecContract = fmt.Sprintf("%s (%s) SRS:%s Delta:%s", nodes[0].Title, nodes[0].PersonaStory, strings.Join(nodes[0].SRSReqs, ","), nodes[0].OpenSpecDelta)

		if len(target.AllowedPaths) == 0 {
			if derivedPaths, err := fm.DeriveAllowedPaths(target.FeatureID); err == nil {
				target.AllowedPaths = derivedPaths
			}
		}

		var invariants []string
		seenInvariants := make(map[string]bool)
		var visibleTests []string
		seenVisibleTests := make(map[string]bool)

		for _, node := range nodes {
			for _, inv := range node.Invariants {
				inv = strings.TrimSpace(inv)
				if inv != "" && !seenInvariants[inv] {
					seenInvariants[inv] = true
					invariants = append(invariants, inv)
				}
			}
			for _, vt := range node.VisibleTests {
				vt = strings.TrimSpace(vt)
				if vt != "" && !seenVisibleTests[vt] {
					seenVisibleTests[vt] = true
					visibleTests = append(visibleTests, vt)
				}
			}
		}
		target.Invariants = invariants

		var extraChecks []verifier.Check
		for _, vt := range visibleTests {
			if strings.HasPrefix(vt, "go test") {
				fields := strings.Fields(vt)
				var pkgs []string
				if len(fields) > 2 {
					for _, f := range fields[2:] {
						if strings.HasPrefix(f, "-") {
							continue
						}
						pkgs = append(pkgs, f)
					}
				}
				if len(pkgs) > 0 {
					extraChecks = append(extraChecks, verifier.Check{
						Type:     verifier.CheckTypeGoTest,
						Packages: pkgs,
					})
				}
			} else if strings.HasSuffix(vt, "_test.go") {
				dir := filepath.ToSlash(filepath.Dir(vt))
				pkgDir := "./" + dir
				if dir == "." {
					pkgDir = "."
				} else if strings.HasPrefix(dir, "./") {
					pkgDir = dir
				}
				extraChecks = append(extraChecks, verifier.Check{
					Type:     verifier.CheckTypeGoTest,
					Packages: []string{pkgDir},
				})
			} else {
				extraChecks = append(extraChecks, verifier.Check{
					Type: verifier.CheckTypeScript,
					Run:  vt,
				})
			}
		}
		target.ExtraChecks = extraChecks

		if strings.TrimSpace(*holdoutDirFlag) == "" && os.Getenv("G8S_STATE_DIR") != "" {
			cand := filepath.Join(os.Getenv("G8S_STATE_DIR"), "holdout", target.FeatureID)
			if fi, err := os.Stat(cand); err == nil && fi.IsDir() {
				*holdoutDirFlag = cand
			}
		}
	}

	target.HoldoutDir = strings.TrimSpace(*holdoutDirFlag)
	target.GenerateBlindPacket = *blindPacketFlag
	target.RunCanaryMutant = *canaryMutantFlag

	// Run Verify
	finalOpts := make([]verifier.Option, 0, len(verifierOpts)+2)
	if targetRepoDir != "" && targetRepoDir != "." {
		finalOpts = append(finalOpts, verifier.WithRepoRoot(targetRepoDir))
		if regPath := filepath.Join(targetRepoDir, verifier.DefaultRegistryPath); fileExists(regPath) {
			finalOpts = append(finalOpts, verifier.WithRegistryPath(regPath))
		}
	}
	finalOpts = append(finalOpts, verifierOpts...)
	v := verifier.NewVerifier(finalOpts...)
	deliveryPoint("checks")
	verdict, err := v.Verify(target, caller)
	if err != nil {
		// Self-grade refusal or typed error
		exitRuntimeWithWriter(stderr, "verify", "", *traceID, cli.CodeInvalid, err, "", *jsonl)
		return 1
	}
	isUnregisteredClean := !verdict.Registered && verdict.Outcome == verifier.OutcomeUnregistered && verdict.VetoReason == "" && (verdict.HoldoutChecksOK == nil || *verdict.HoldoutChecksOK)
	passedVerify := verdict.Outcome == verifier.OutcomePass && verdict.VetoReason == "" && (verdict.HoldoutChecksOK == nil || *verdict.HoldoutChecksOK)
	if !isUnregisteredClean {
		recordVerifyTaskTelemetry(verifiedTask, passedVerify, dbPathOverride, target.AllowedPaths)
		if cpStore != nil && verifiedTask != nil && verifiedTask.State == controlplane.StateWorkerCompleted {
			hardFail := verdict.Status == verifier.StatusHard && verdict.Outcome == verifier.OutcomeFail
			verifyAccepted := passedVerify && !hardFail
			if verifyAccepted {
				deliveryPoint("verdict")
				err := underClaim(claim, func(until int64) error {
					return cpStore.AcceptVerifiedResult(context.Background(), verifiedTask.TaskID, "g8s-verify", verifiedTask.Attempts, until)
				})
				if err != nil {
					exitRuntimeWithWriter(stderr, "verify", "accept", *traceID, cli.CodeRuntime, fmt.Errorf("refused acceptance for %s: %w", taskID, err), "Check ownership with g8s get "+taskID, *jsonl)
					return 1
				}
			} else {
				failureSummary := verifyHardFailureSummary(verdict)
				if err := cpStore.RejectResult(context.Background(), verifiedTask.TaskID, "g8s-verify", "verification failed", failureSummary); err != nil {
					exitRuntimeWithWriter(stderr, "verify", "", *traceID, cli.CodeRuntime, err, "", *jsonl)
					return 1
				}
			}
		}
	}
	if os.Getenv("G8S_JIT_WHISPER") != "0" {
		if passedVerify {
			if isStandaloneFeature {
				verdict.JITBaton = "[jit:baton:VERIFIED] Next step: ./bin/g8s feature audit"
			} else {
				verdict.JITBaton = fmt.Sprintf("[jit:baton:VERIFIED] Next step: ./bin/g8s deliver %s --prune-worktree", taskID)
			}
		} else if isUnregisteredClean {
			verdict.JITBaton = fmt.Sprintf("[jit:baton:UNREGISTERED] No verifier class matched task %s (read_only or unscoped); pass --feature <id> for mechanical verification.", taskID)
		} else {
			verdict.JITBaton = fmt.Sprintf("[jit:baton:IMPASSE] Verification failed; experiential autopsy recorded. Next step: ./bin/g8s resubmit %s --prompt \"...\"", taskID)
		}
	}

	env := cli.NewEnvelope("verdict", "verify", taskID, verdict)
	env.TraceID = *traceID
	if err := cli.WriteResponse(stdout, env, *jsonl); err != nil {
		exitRuntimeWithWriter(stderr, "verify", "", *traceID, cli.CodeIO, err, "", *jsonl)
		return 1
	}

	// Hard failure exits 1
	if verdict.Status == verifier.StatusHard && verdict.Outcome == verifier.OutcomeFail {
		return 1
	}
	if verdict.VetoReason != "" || (verdict.HoldoutChecksOK != nil && !*verdict.HoldoutChecksOK) {
		return 1
	}

	return 0
}

func exitUsageWithWriter(w io.Writer, cmd, sub, traceID, msg, hint string, jsonl bool) {
	if traceID == "" {
		traceID = cli.GenerateTraceID()
	}
	env := cli.NewErrorEnvelope(cmd, sub, traceID, cli.CodeUsage, msg, hint, "")
	_ = cli.WriteResponse(w, env, jsonl)
}

func exitRuntimeWithWriter(w io.Writer, cmd, sub, traceID, code string, err error, hint string, jsonl bool) {
	if traceID == "" {
		traceID = cli.GenerateTraceID()
	}
	if code == "" {
		code = cli.CodeRuntime
	}
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	env := cli.NewErrorEnvelope(cmd, sub, traceID, code, msg, hint, "")
	_ = cli.WriteResponse(w, env, jsonl)
}

func fileExists(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && !fi.IsDir()
}

func verifyHardFailureSummary(v verifier.Verdict) string {
	if v.Status != verifier.StatusHard || v.Outcome != verifier.OutcomeFail {
		return ""
	}
	var parts []string
	if v.Class != "" {
		parts = append(parts, "class="+v.Class)
	}
	for _, c := range v.Checks {
		if c.OK {
			continue
		}
		detail := strings.TrimSpace(c.Detail)
		if detail == "" {
			detail = "failed"
		}
		target := strings.TrimSpace(c.Target)
		if target == "" {
			target = c.Type
		}
		parts = append(parts, fmt.Sprintf("%s: %s", target, detail))
		if len(parts) >= 3 {
			break
		}
	}
	if len(parts) == 0 {
		return "hard verification failed"
	}
	return strings.Join(parts, "; ")
}

// Read both projections in one row. Only a genuinely pre-claim schema
// may omit the binding column. A missing row never grants authority.
func verifyProjection(ctx context.Context, path, id string) ([]string, *receipt.ClaimBinding, error) {
	db, err := sql.Open("sqlite", pathutil.SQLiteURI(path, "mode=ro"))
	if err != nil {
		return nil, nil, err
	}
	defer db.Close()
	var hasBinding bool
	if err = db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pragma_table_info('write_receipts') WHERE name='claim_binding_json')").Scan(&hasBinding); err != nil {
		return nil, nil, err
	}
	field := "NULL"
	if hasBinding {
		field = "claim_binding_json"
	}
	deliveryPoint("projection")
	var raw string
	var data sql.NullString
	if err = db.QueryRowContext(ctx, "SELECT allowed_paths_json,"+field+" FROM write_receipts WHERE receipt_id=?", id).Scan(&raw, &data); err != nil {
		return nil, nil, err
	}
	var paths []string
	if err = json.Unmarshal([]byte(raw), &paths); err != nil || len(paths) == 0 {
		return nil, nil, errors.New("invalid receipt scope")
	}
	if !data.Valid {
		return paths, nil, nil
	}
	var b receipt.ClaimBinding
	if err = json.Unmarshal([]byte(data.String), &b); err != nil {
		return nil, nil, err
	}
	return paths, &b, nil
}
