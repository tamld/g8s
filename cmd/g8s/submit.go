package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/term"

	"github.com/tamld/g8s/internal/charter"
	"github.com/tamld/g8s/internal/cli"
	"github.com/tamld/g8s/internal/config"
	"github.com/tamld/g8s/internal/controlplane"
	"github.com/tamld/g8s/internal/dispatch"
	"github.com/tamld/g8s/internal/harness"
	"github.com/tamld/g8s/internal/lane"
	"github.com/tamld/g8s/internal/policy"
	"github.com/tamld/g8s/internal/premise"
	"github.com/tamld/g8s/internal/quota"
	"github.com/tamld/g8s/internal/receipt"
	"github.com/tamld/g8s/internal/routing"
	"github.com/tamld/g8s/internal/settings"
)

// runSubmit queues one durable task through the control plane after validating
// it against the security harness.
func runSubmit(args []string) {
	fs := flag.NewFlagSet("submit", flag.ExitOnError)
	actor, traceID, jsonl, jsonMode := cli.AddCommonFlags(fs)
	_ = jsonMode
	key := fs.String("idempotency-key", "", "unique idempotency key for this submission")
	model := fs.String("model", "", "target worker model (defaults to provider's configured/catalog default)")
	providerFlag := fs.String("provider", "", "target worker provider (e.g. codex, agy)")
	effortFlag := fs.String("effort", config.EffortMedium, "target worker effort level (none|minimal|low|medium|high|xhigh|max, defaults to medium)")
	priority := fs.Int("priority", 0, "queue priority (-100..100)")
	maxAttempts := fs.Int("max-attempts", 1, "retry budget (1..10)")
	promptFlag := fs.String("prompt", "", "task prompt handed to the worker")
	promptFile := fs.String("prompt-file", "", "path to file containing task prompt")
	role := fs.String("role", "collector", "worker role contract (collector, scout, mcp-mapper, summarizer, verifier, test-runner, researcher, implementer, sec-auditor, analyst)")
	permission := fs.String("permission", "read_only", "permission profile (read_only, automation_read, workspace_write, supplied_text; use --allow-workspace-write to opt in)")
	allowWorkspaceWrite := fs.Bool("allow-workspace-write", false, "temporarily set AGY_MCP_ALLOW_WORKSPACE_WRITE=1 for this invocation")
	allowWorkerCommit := fs.Bool("allow-worker-commit", false, "opt in to the ADR-0041 worker git-commit proxy for this task (commit-only; git fetch/push stay supervisor-owned; requires --permission workspace_write)")
	allowDegradedSandbox := fs.Bool("allow-degraded-sandbox", false, "explicit operator opt-in (issue #971 WP1): let this task run below kernel_enforced containment when the host lacks a sandbox backend — the attempt envelope records sandbox_degraded instead of being refused (E_SANDBOX_DEGRADED_NOT_ALLOWED); relevant to workspace_write")
	toolPolicy := fs.String("tool-policy", "", "model tool policy (default|none)")
	timeout := fs.String("timeout", "30s", "execution window for the worker (e.g. 900s, 15m; bare integer is treated as seconds)")
	policyFlag := fs.String("policy", "", "extra policy file; it is checked in addition to G8S_POLICY and the policy_file setting")
	authorModel := fs.String("author-model", "", "model that produced the work this task reviews")
	authorFamily := fs.String("author-family", "", "vendor family that produced the work this task reviews")
	receiptID := fs.String("receipt-id", "", "write receipt ID (required for workspace_write)")
	parentTaskID := fs.String("parent-task-id", "", "parent task ID for subtask lineage tracking")
	skipPermissions := fs.Bool("skip-permissions", false, "bypass permission checks if permitted by profile")
	var addDirs pathFlags
	fs.Var(&addDirs, "add-dir", "additional allowed directory (repeatable, defaults to cwd; must stay inside scope roots)")
	scopeRootFlag := fs.String("scope-root", "", "comma-separated scope roots extending the jail beyond the working directory (#348)")
	routeFlag := fs.String("route", "manual", "task routing mode (manual|auto, defaults to manual)")
	blastRadiusFlag := fs.String("blast-radius", "", "declared blast radius (low|medium|high)")
	locEstimateFlag := fs.Int("loc-estimate", 0, "declared LOC estimate (positive int)")
	classFlag := fs.String("class", "", "explicit effort class hint (e.g. docs, test, feature, discovery)")
	taskClass := fs.String("task-class", "", "task class for verified outcomes and model floor warnings")
	premiseCheck := fs.Bool("premise-check", false, "run the DELTA-42 premise gate on the brief and refuse contradicted premises (E_PREMISE_CONTRADICTED)")
	premiseRepo := fs.String("premise-repo", "", "repository root for --premise-check probes (defaults to the working directory)")
	overrideReason := fs.String("override-reason", "", "explicit operator reason to dispatch despite contradicted premises (recorded in the event log)")
	enforceConformance := fs.Bool("enforce-conformance", false, "refuse dispatch when the provider FAILed required DELTA-43 conformance probes (.g8s/provider-conformance.yml)")
	profileFlag := fs.String("profile", "", "dispatch preset from .g8s/agent-models.yml profiles (fills provider, model, effort, timeout, role, permission when not overridden)")
	fs.Usage = func() {
		out := fs.Output()
		fmt.Fprintln(out, "Usage: g8s submit [flags]")
		fmt.Fprintln(out, "\nQueue a durable worker task with harness safety checks.")
		fmt.Fprintln(out, "\nExamples:")
		fmt.Fprintln(out, "  g8s submit --profile scout-fast --idempotency-key scout-01 --prompt \"Map provider packages\"")
		fmt.Fprintln(out, "  g8s submit --profile scout-fast --idempotency-key scout-02 --prompt \"...\" --json --select data.task_id")
		fmt.Fprintln(out, "  g8s submit --profile impl-medium --allow-workspace-write --receipt-id \"$RECEIPT_ID\" \\")
		fmt.Fprintln(out, "    --idempotency-key impl-01 --prompt \"Implement bounded change\"")
		fmt.Fprintln(out, "\nFlags:")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(0)
		}
		exitUsage("submit", "", *traceID, err.Error(), "Check 'g8s submit --help'", *jsonl)
	}
	workspaceWriteOptInRestore, workspaceWriteOptInErr := withWorkspaceWriteOptIn(*allowWorkspaceWrite)
	if workspaceWriteOptInErr != nil {
		exitRuntime("submit", "", *traceID, cli.CodeRuntime, workspaceWriteOptInErr, "", *jsonl)
	}
	defer workspaceWriteOptInRestore()

	// Enforce Stratum Adjacency (DELTA-33 / ADR-0035): S1 FederationCoordinator
	// cannot bypass S2 DomainGovernor to submit S3 worker tasks directly.
	callerStratum := charter.CurrentStratum()
	if callerStratum == charter.StratumS1 || callerStratum == charter.StratumOPlane || callerStratum == charter.StratumS3Adjudicator {
		if err := charter.ValidateAdjacency(callerStratum, charter.StratumS3Mutator); err != nil {
			exitRuntime("submit", "stratum", *traceID, cli.CodeDenied, err, "S1 FederationCoordinator must issue an S2 Charter instead of submitting S3 worker tasks directly", *jsonl)
		}
	}

	if *routeFlag != "auto" && *routeFlag != "manual" {
		exitUsage("submit", "route", *traceID, fmt.Sprintf("invalid --route %q: must be 'auto' or 'manual'", *routeFlag), "Specify --route=auto or --route=manual", *jsonl)
	}

	var effortPassed bool
	var providerPassed bool
	var modelPassed bool
	var rolePassed bool
	var permissionPassed bool
	var blastRadiusPassed bool
	var locEstimatePassed bool
	var toolPolicyPassed bool
	var timeoutPassed bool
	var premiseCheckPassed bool
	var enforceConformancePassed bool
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "provider" {
			providerPassed = true
		}
		if f.Name == "model" {
			modelPassed = true
		}
		if f.Name == "effort" {
			effortPassed = true
		}
		if f.Name == "role" {
			rolePassed = true
		}
		if f.Name == "permission" {
			permissionPassed = true
		}
		if f.Name == "blast-radius" {
			blastRadiusPassed = true
		}
		if f.Name == "loc-estimate" {
			locEstimatePassed = true
		}
		if f.Name == "tool-policy" {
			toolPolicyPassed = true
		}
		if f.Name == "timeout" {
			timeoutPassed = true
		}
		if f.Name == "premise-check" {
			premiseCheckPassed = true
		}
		if f.Name == "enforce-conformance" {
			enforceConformancePassed = true
		}
	})

	var appliedProfile string
	var timeoutFromProfile bool
	var effortFromProfile bool
	var modelFromProfile bool
	profileName := strings.TrimSpace(*profileFlag)
	if profileName != "" {
		catalog, catErr := config.LoadDefaultCatalog()
		if catErr != nil {
			exitUsage("submit", "profile", *traceID,
				fmt.Sprintf("load agent-models catalog: %v", catErr),
				"-profile needs .g8s/agent-models.yml discoverable from the working directory (run inside the repo) — or pass explicit -provider/-model/-effort flags",
				*jsonl)
		}
		prof, ok := catalog.Profile(profileName)
		if !ok {
			hint := fmt.Sprintf("Available profiles: %s", strings.Join(catalog.ProfileNames(), ", "))
			exitUsage("submit", "profile", *traceID, fmt.Sprintf("unknown profile %q", profileName), hint, *jsonl)
		}
		appliedProfile = profileName
		if !providerPassed && strings.TrimSpace(prof.Provider) != "" {
			*providerFlag = prof.Provider
		}
		if !modelPassed && strings.TrimSpace(prof.Model) != "" {
			*model = prof.Model
			modelFromProfile = true
		}
		if !effortPassed && strings.TrimSpace(prof.Effort) != "" {
			*effortFlag = prof.Effort
			effortFromProfile = true
		}
		if !rolePassed && strings.TrimSpace(prof.Role) != "" {
			*role = prof.Role
		}
		if !permissionPassed && strings.TrimSpace(prof.Permission) != "" {
			*permission = prof.Permission
		}
		if !timeoutPassed && strings.TrimSpace(prof.Timeout) != "" {
			*timeout = prof.Timeout
			timeoutFromProfile = true
		}
	}

	if !config.IsValidEffortLevel(*effortFlag) {
		exitUsage("submit", "effort", *traceID, fmt.Sprintf("invalid --effort %q: allowed ladder is [%s]", *effortFlag, strings.Join(config.EffortLadder, ", ")), fmt.Sprintf("Specify an effort level from [%s]", strings.Join(config.EffortLadder, ", ")), *jsonl)
	}

	var timeoutDuration time.Duration
	if timeoutPassed || timeoutFromProfile {
		d, eff, err := cli.ParseTimeoutDuration(*timeout)
		if err != nil {
			exitUsage("submit", "timeout", *traceID, err.Error(), "Specify a positive duration such as '900s' or '15m' (bare integer is treated as seconds)", *jsonl)
		}
		timeoutDuration = d
		*timeout = eff
	}

	if toolPolicyPassed {
		trimmed := strings.ToLower(strings.TrimSpace(*toolPolicy))
		if trimmed != "default" && trimmed != "none" {
			exitUsage("submit", "tool-policy", *traceID, fmt.Sprintf("invalid --tool-policy %q: allowed values are default, none", *toolPolicy), "Specify --tool-policy=default or --tool-policy=none", *jsonl)
		}
		*toolPolicy = trimmed
	}

	if blastRadiusPassed {
		trimmed := strings.ToLower(strings.TrimSpace(*blastRadiusFlag))
		if !lane.IsValidBlastRadius(trimmed) {
			exitUsage("submit", "blast-radius", *traceID, fmt.Sprintf("invalid --blast-radius %q: allowed values are low, medium, high", *blastRadiusFlag), "Specify --blast-radius=low, medium, or high", *jsonl)
		}
		*blastRadiusFlag = trimmed
	}

	if locEstimatePassed && *locEstimateFlag <= 0 {
		exitUsage("submit", "loc-estimate", *traceID, fmt.Sprintf("invalid --loc-estimate %d: must be a positive integer", *locEstimateFlag), "Specify a positive integer for --loc-estimate", *jsonl)
	}

	var effectiveProvider string
	if providerPassed {
		trimmed := strings.TrimSpace(*providerFlag)
		if trimmed == "" {
			exitUsage("submit", "provider", *traceID, "--provider must be a non-empty string when specified", "Provide a non-empty provider name", *jsonl)
		}
		effectiveProvider = trimmed
	} else if trimmed := strings.TrimSpace(*providerFlag); trimmed != "" {
		effectiveProvider = trimmed
	} else {
		if mgr, err := settings.NewManager(""); err == nil {
			if val, ok := mgr.Get("default_provider"); ok && val != nil {
				if s, ok := val.(string); ok {
					s = strings.TrimSpace(s)
					if s != "" {
						effectiveProvider = s
					}
				}
			}
		}
	}

	var prompt string
	if *promptFile != "" {
		// #348: the prompt file is task input and must pass the same
		// denied-path gate as the task itself before it is read.
		if err := harness.ValidateScopePath(*promptFile); err != nil {
			exitRuntime("submit", "", *traceID, cli.CodeHarness, fmt.Errorf("prompt file rejected: %w", err), "Choose a prompt file outside denied/sensitive paths", *jsonl)
		}
		content, err := os.ReadFile(*promptFile)
		if err != nil {
			exitRuntime("submit", "", *traceID, cli.CodeIO, err, "Ensure the prompt file exists and is readable", *jsonl)
		}
		prompt = string(content)
	} else if *promptFlag != "" {
		prompt = *promptFlag
	} else if !term.IsTerminal(int(os.Stdin.Fd())) {
		content, err := io.ReadAll(os.Stdin)
		if err != nil {
			exitRuntime("submit", "", *traceID, cli.CodeIO, err, "Failed to read prompt from stdin", *jsonl)
		}
		prompt = string(content)
	}

	if *key == "" || prompt == "" {
		exitUsage("submit", "", *traceID, "submit requires --idempotency-key and prompt (via --prompt, --prompt-file, or stdin)", "Provide both --idempotency-key and prompt", *jsonl)
	}
	cwd, err := os.Getwd()
	if err != nil {
		exitRuntime("submit", "", *traceID, cli.CodeIO, err, "Failed to resolve working directory", *jsonl)
	}

	// Honor declarative env/settings for --premise-check and --enforce-conformance
	// when those flags are NOT explicitly passed on CLI.
	if !premiseCheckPassed {
		envVal := os.Getenv("G8S_PREMISE_CHECK")
		if envVal == "1" || strings.EqualFold(envVal, "true") {
			*premiseCheck = true
		} else if mgr, err := settings.NewManager(""); err == nil {
			if val, ok := mgr.Get("premise_check"); ok && val != nil {
				if b, ok := val.(bool); ok && b {
					*premiseCheck = true
				}
			}
		}
	}
	if !enforceConformancePassed {
		envVal := os.Getenv("G8S_ENFORCE_CONFORMANCE")
		if envVal == "1" || strings.EqualFold(envVal, "true") {
			*enforceConformance = true
		} else if mgr, err := settings.NewManager(""); err == nil {
			if val, ok := mgr.Get("enforce_conformance"); ok && val != nil {
				if b, ok := val.(bool); ok && b {
					*enforceConformance = true
				}
			}
		}
	}

	dirs := []string(addDirs)
	if len(dirs) == 0 {
		dirs = []string{cwd}
	}

	// #348 workspace jail (operator-approved design): scope dirs must resolve
	// inside the declared roots — cwd by default, extended with repeatable
	// --scope-root. Cross-root workflows stay supported by explicit opt-in.
	scopeRoots := []string{cwd}
	if *scopeRootFlag != "" {
		scopeRoots = append(scopeRoots, splitComma(*scopeRootFlag)...)
	}
	if err := harness.ValidateScopeJail(dirs, scopeRoots); err != nil {
		exitRuntime("submit", "", *traceID, cli.CodeHarness, fmt.Errorf("scope jail: %w", err), "Add --scope-root for legitimate directories outside the working directory", *jsonl)
	}

	var warnings []string
	if *permission == "workspace_write" {
		seenRoots := make(map[string]bool)
		for _, root := range scopeRoots {
			absRoot, err := filepath.Abs(root)
			if err != nil {
				absRoot = root
			}
			if seenRoots[absRoot] {
				continue
			}
			seenRoots[absRoot] = true
			if !isInsideGitWorkTree(absRoot) {
				warnings = append(warnings, fmt.Sprintf("scope root %s is not a git repository: worker worktree isolation requires a git repository", absRoot))
			}
		}
	}

	effectiveModel := *model
	effectiveRole := *role

	var routeDecision *routing.Decision
	var manifest *config.File
	providersPath := config.ProvidersPath()
	if providersPath != "" {
		if _, statErr := os.Stat(providersPath); statErr == nil {
			cfgFile, loadErr := config.Load(providersPath)
			if loadErr != nil {
				if *routeFlag == "auto" {
					exitRuntime("submit", "", *traceID, cli.CodeRuntime, loadErr, "Failed to load providers config", *jsonl)
				}
			} else {
				manifest = cfgFile
			}
		}
	}

	if !modelPassed && !modelFromProfile && *routeFlag != "auto" {
		cat, _ := config.LoadDefaultCatalog()
		var resolved string
		if effectiveProvider != "" {
			// #1066: a named provider uses only its own configured/catalog
			// default. A model id from another provider is never inherited:
			// with no default of its own, refuse here instead of failing
			// (or silently mis-running) after a worker slot is spent.
			resolved = config.ResolveProviderDefaultModel(manifest, cat, effectiveProvider)
			if resolved == "" {
				exitUsage("submit", "model", *traceID,
					fmt.Sprintf("provider %q has no configured or catalog default model", effectiveProvider),
					"Pass --model explicitly, or add a default for this provider in providers.json", *jsonl)
			}
		}
		if resolved == "" && manifest != nil && len(manifest.Providers) > 0 {
			resolved = config.ResolveProviderDefaultModel(manifest, cat, manifest.Providers[0].Name)
		}
		if resolved == "" {
			resolved = config.ResolveProviderDefaultModel(manifest, cat, "agy")
		}
		if resolved == "" {
			resolved = "gemini-4-hydrogen-high"
		}
		effectiveModel = resolved
	}

	var classPaths []string
	for _, p := range addDirs {
		clean := filepath.Clean(p)
		if rel, err := filepath.Rel(cwd, clean); err == nil && !strings.HasPrefix(rel, "..") {
			classPaths = append(classPaths, filepath.ToSlash(rel))
		} else {
			classPaths = append(classPaths, filepath.ToSlash(clean))
		}
	}
	// #567: When no explicit --add-dir was passed, fall back to receipt allowed_paths
	// for workspace_write tasks so repo-root dispatches with bounded receipts resolve class.
	var (
		claimBinding *receipt.ClaimBinding
		receiptTTL   time.Duration
		receiptBound bool
	)
	if *receiptID != "" {
		rcDBPath, rdbErr := receiptDatabasePath()
		if rdbErr != nil {
			exitRuntime("submit", "receipt-id", *traceID, cli.CodeIO, rdbErr, "Failed to resolve receipt database path", *jsonl)
		}
		rm, rmErr := receipt.NewReceiptManager(rcDBPath, nil)
		if rmErr != nil {
			exitRuntime("submit", "receipt-id", *traceID, cli.CodeRuntime, rmErr, "Failed to open receipt database", *jsonl)
		}
		defer rm.Close()
		rc, vErr := rm.VerifyReceipt(*receiptID)
		if vErr != nil {
			exitUsage("submit", "receipt-id", *traceID, fmt.Sprintf("invalid --receipt-id %q: %v", *receiptID, vErr), "Verify receipt is active and not expired", *jsonl)
		}
		receiptBound = true
		claimBinding = rc.ClaimBinding
		receiptTTL = rc.ExpiresAt.Sub(rc.CreatedAt)

		if len(classPaths) == 0 {
			for _, ap := range rc.AllowedPaths {
				classPaths = append(classPaths, filepath.ToSlash(filepath.Clean(ap)))
			}
		}
	}

	// #921: Route through Lane router once classPaths (from --add-dir / --receipt-id)
	// are known; any Lane S (trust boundary) dispatch automatically enables
	// premise verification and provider conformance enforcement unless explicitly
	// disabled via env.
	var laneOpts []lane.RouterOption
	if tbPath := findUpwardRepoFile(cwd, lane.DefaultTrustBoundariesPath); tbPath != "" {
		laneOpts = append(laneOpts, lane.WithTrustBoundariesPath(tbPath))
	}
	if lbPath := findUpwardRepoFile(cwd, lane.DefaultLaneBundlesPath); lbPath != "" {
		laneOpts = append(laneOpts, lane.WithBundlesPath(lbPath))
	}
	laneRouter := lane.NewRouter(laneOpts...)
	routedLane := laneRouter.Route(lane.Input{
		Paths:   classPaths,
		Summary: prompt,
	})
	if routedLane == lane.LaneSecurity {
		if !premiseCheckPassed && !isExplicitlyDisabledEnv("G8S_PREMISE_CHECK") {
			*premiseCheck = true
		}
		if !enforceConformancePassed && !isExplicitlyDisabledEnv("G8S_ENFORCE_CONFORMANCE") {
			*enforceConformance = true
		}
	}

	// DELTA-42 / #921: pre-dispatch premise gate (explicit or auto-escalated for Lane S).
	if strings.TrimSpace(*overrideReason) != "" && !*premiseCheck && !*enforceConformance {
		exitUsage("submit", "override-reason", *traceID, "--override-reason requires --premise-check or --enforce-conformance", "Add --premise-check / --enforce-conformance or drop --override-reason", *jsonl)
	}
	var premiseResult *premiseGateResult
	if *premiseCheck {
		repoRoot := *premiseRepo
		if repoRoot == "" {
			if tb := findUpwardRepoFile(cwd, lane.DefaultTrustBoundariesPath); tb != "" {
				repoRoot = filepath.Dir(filepath.Dir(tb))
			} else if gm := findUpwardRepoFile(cwd, "go.mod"); gm != "" {
				repoRoot = filepath.Dir(gm)
			} else {
				repoRoot = cwd
			}
		}
		res, gateErr := evaluatePremiseGate(context.Background(), prompt, repoRoot, *overrideReason)
		if gateErr != nil {
			exitRuntime("submit", "premise-check", *traceID, cli.CodeInvalid, fmt.Errorf("premise check failed: %w", gateErr), "Check --premise-repo", *jsonl)
		}
		if res.Blocked {
			exitRuntime("submit", "premise-check", *traceID, premise.ErrorCodePremiseContradicted, errors.New(contradictionMessage(res.Report)), "Correct the brief, or pass --override-reason \"<why>\" to dispatch anyway (recorded in the event log)", *jsonl)
		}
		premiseResult = res
	}

	className, defaultEffort, ecErr := lane.ResolveClassForRoots(classPaths, scopeRoots)
	if ecErr != nil {
		exitRuntime("submit", "", *traceID, cli.CodeRuntime, ecErr, "Failed to load effort classes", *jsonl)
	}
	if explicitClass := strings.TrimSpace(*classFlag); explicitClass != "" {
		className = explicitClass
		if ec, loadErr := lane.LoadEffortClasses(); loadErr == nil && ec != nil {
			for _, c := range ec.Classes {
				if strings.EqualFold(c.Name, explicitClass) && c.DefaultEffort != "" {
					defaultEffort = c.DefaultEffort
					break
				}
			}
		}
	}

	hasSignals := blastRadiusPassed || locEstimatePassed
	var sigRes lane.SignalResult
	var explicitEffort string
	if effortPassed || effortFromProfile {
		explicitEffort = *effortFlag
	}

	requestedEffort := defaultEffort
	var effortOverride bool
	var effortOverrideDown bool
	if hasSignals {
		sigRes = lane.ResolveEffortSignals(
			explicitEffort,
			*blastRadiusFlag,
			*locEstimateFlag,
			className,
			defaultEffort,
		)
		requestedEffort = sigRes.Effort
		if effortPassed || effortFromProfile {
			effortOverride = true
			if sigRes.OverrideDown {
				effortOverrideDown = true
			}
		}
	} else {
		if effortPassed || effortFromProfile {
			requestedEffort = *effortFlag
			effortOverride = true
			if lane.IsOverrideDown(*effortFlag, defaultEffort) {
				effortOverrideDown = true
			}
		}
	}

	ceiling := settings.DefaultRouteQuotaCeiling
	if *routeFlag == "auto" {
		if mgr, err := settings.NewManager(""); err == nil {
			ceiling = mgr.RouteQuotaCeiling()
		}
	}
	exclude, quotaWarnings := submitQuota(context.Background(), quota.HostEnv(), manifest, *routeFlag, effectiveProvider, ceiling)
	warnings = append(warnings, quotaWarnings...)
	if *routeFlag == "auto" {
		var routePaths []string
		if len(addDirs) > 0 {
			routePaths = append(routePaths, addDirs...)
		}

		dec, routeErr := routing.Route(context.Background(), routing.RouteRequest{
			Exclude:     exclude,
			Prompt:      prompt,
			Paths:       routePaths,
			TimeoutHint: *timeout,
			Manifest:    manifest,
			Effort:      requestedEffort,
		})
		if routeErr != nil {
			var mandErr *routing.MandatoryEffortError
			if errors.As(routeErr, &mandErr) {
				exitUsage("submit", "effort", *traceID, routeErr.Error(), "Reasoning cannot be disabled for this model", *jsonl)
			}
			exitUsage("submit", "route", *traceID, fmt.Sprintf("auto-routing failed: %v", routeErr), "Verify provider manifest and task parameters or use --route=manual", *jsonl)
		}
		if dec.Provider == "" || dec.Model == "" || dec.Role == "" {
			exitUsage("submit", "route", *traceID, "auto-routing could not determine provider, model, or role", "Check providers manifest or specify --route=manual", *jsonl)
		}
		routeDecision = &dec
		effectiveProvider = dec.Provider
		effectiveModel = dec.Model
		effectiveRole = dec.Role
	}

	if *permission == "read_only" && dispatch.SupportsWorktreeReadOnlyFirewall(effectiveProvider, "") {
		seenRoots := make(map[string]bool)
		for _, root := range scopeRoots {
			absRoot, absErr := filepath.Abs(root)
			if absErr != nil {
				absRoot = root
			}
			if seenRoots[absRoot] {
				continue
			}
			seenRoots[absRoot] = true
			if !isInsideGitWorkTree(absRoot) {
				warnings = append(warnings, fmt.Sprintf("scope root %s is not a git repository: read_only external CLI firewall (%s) requires a git repository", absRoot, effectiveProvider))
			}
		}
	}

	// Resolve effort for the effective provider and model across both manual and auto routes
	effortRes, effortErr := routing.ResolveEffort(manifest, effectiveProvider, effectiveModel, requestedEffort)
	if effortErr != nil {
		var mandErr *routing.MandatoryEffortError
		if errors.As(effortErr, &mandErr) {
			exitUsage("submit", "effort", *traceID, effortErr.Error(), "Reasoning cannot be disabled for this model", *jsonl)
		}
		exitRuntime("submit", "", *traceID, cli.CodeRuntime, effortErr, "Failed to resolve effort", *jsonl)
	}

	if !timeoutPassed && !timeoutFromProfile {
		// Profile timeout inheritance on explicit triple (--provider + --model without --profile + --timeout)
		// Only applies when effectiveProvider != "" (i.e., caller passed explicit --provider)
		var matchedTimeout string
		if effectiveProvider != "" {
			cat, _ := config.LoadDefaultCatalog()
			// Search catalog profiles for matching (provider, model) with non-empty timeout
			type profileMatch struct {
				name     string
				prof     config.Profile
				priority int // 0=best, higher=worse
			}
			var matches []profileMatch
			for _, profName := range cat.ProfileNames() {
				prof, _ := cat.Profile(profName)
				if strings.EqualFold(prof.Provider, effectiveProvider) && strings.EqualFold(prof.Model, effectiveModel) && strings.TrimSpace(prof.Timeout) != "" {
					priority := 3 // default: unique match on (provider, model)
					if effectiveRole != "" && strings.EqualFold(prof.Role, effectiveRole) && strings.EqualFold(prof.Permission, *permission) && (prof.Effort == "" || strings.EqualFold(prof.Effort, effortRes.Applied)) {
						priority = 0 // (a) exact match on (role == effectiveRole && permission == *permission && effort matches)
					} else if strings.EqualFold(prof.Permission, *permission) && (prof.Effort == "" || strings.EqualFold(prof.Effort, effortRes.Applied)) {
						if priority > 1 {
							priority = 1 // (b) unique match on (permission && effort matches)
						}
					} else if strings.EqualFold(prof.Permission, *permission) {
						if priority > 2 {
							priority = 2 // (c) unique match on (permission)
						}
					}
					matches = append(matches, profileMatch{name: profName, prof: prof, priority: priority})
				}
			}
			if len(matches) == 1 {
				matchedTimeout = matches[0].prof.Timeout
			} else if len(matches) > 1 {
				// Disambiguate by priority
				bestPriority := matches[0].priority
				for _, m := range matches[1:] {
					if m.priority < bestPriority {
						bestPriority = m.priority
					}
				}
				var bestMatches []profileMatch
				for _, m := range matches {
					if m.priority == bestPriority {
						bestMatches = append(bestMatches, m)
					}
				}
				if len(bestMatches) == 1 {
					matchedTimeout = bestMatches[0].prof.Timeout
				}
			}
		}
		if matchedTimeout != "" {
			*timeout = matchedTimeout
		} else {
			effTimeout := defaultTimeoutForEffort(effortRes.Applied)
			if effTimeout != "" {
				*timeout = effTimeout
			}
			// Advisory warning for explicit-provider workspace_write with effort-derived default timeout
			if effectiveProvider != "" && *permission == "workspace_write" {
				d, _, err := cli.ParseTimeoutDuration(*timeout)
				if err == nil && d <= 240*time.Second {
					warnings = append(warnings, fmt.Sprintf("workspace_write task using effort-derived default timeout (%s); pass --timeout or --profile for multi-file authoring tasks", *timeout))
				}
			}
		}
		d, eff, err := cli.ParseTimeoutDuration(*timeout)
		if err != nil {
			exitUsage("submit", "timeout", *traceID, err.Error(), "Specify a positive duration such as '900s' or '15m'", *jsonl)
		}
		timeoutDuration = d
		*timeout = eff
	}

	// Clocks cross-check (timeout < receipt.ttl, #723):
	// Enforced here at the post-effort-resolution gate because when --timeout is omitted,
	// the effective timeout is derived from the resolved effort class via defaultTimeoutForEffort
	// (e.g. 90s for medium, 240s for high) which only becomes known after provider/model/effort
	// resolution, while receipt TTL is determined at receipt verification. Both explicit --timeout
	// and effort-derived default timeouts are strictly validated against receipt TTL here before
	// proceeding to task database persistence or worker dispatch.
	var clocks *controlplane.TaskClocks
	if receiptBound {
		// Claim-bound receipts are renewed by the harness heartbeat, within each lease.
		if err := cli.ValidateClocks(timeoutDuration, receiptTTL); err != nil && claimBinding == nil {
			exitUsage("submit", "timeout", *traceID,
				fmt.Sprintf("invalid --timeout %s: timeout must be strictly less than receipt TTL %s (%s >= %s)", *timeout, receiptTTL, timeoutDuration, receiptTTL),
				fmt.Sprintf("Specify a --timeout shorter than receipt TTL of %s", receiptTTL),
				*jsonl)
		}
		clocks = &controlplane.TaskClocks{
			TimeoutSeconds:    timeoutDuration.Seconds(),
			ReceiptTTLSeconds: receiptTTL.Seconds(),
		}
	}

	// Baked-name model/effort alignment:
	// When effective model matches baked-name pattern (-<level>) for a baked-name provider
	// and differs from effort_applied, rewrite model to -{effort_applied}, record model_requested
	// and model_realigned=true. Plain pass-through when they already agree or model is not baked-name.
	var modelRequested string
	var modelRealigned bool
	if isBakedNameProvider(manifest, effectiveProvider, effectiveModel) {
		if baseName, suffixLvl, ok := parseBakedModelSuffix(effectiveModel); ok {
			if effortRes.Applied != "" && !strings.EqualFold(suffixLvl, effortRes.Applied) {
				modelRequested = effectiveModel
				effectiveModel = baseName + "-" + effortRes.Applied
				modelRealigned = true
			}
		}
	}

	effectiveToolPolicy := *toolPolicy
	if effectiveToolPolicy == "" {
		if prof, pErr := harness.GetPermission(*permission); pErr == nil && prof.ToolPolicy != "" {
			effectiveToolPolicy = prof.ToolPolicy
		}
	}
	if *permission == "supplied_text" {
		effectiveToolPolicy = "none"
	}

	if effectiveToolPolicy == "none" {
		isAPICall := strings.EqualFold(effectiveProvider, "9router")
		if !isAPICall && manifest != nil {
			for _, p := range manifest.Providers {
				if strings.EqualFold(p.Name, effectiveProvider) && p.Class == "api_call" {
					isAPICall = true
					break
				}
			}
		}
		if !isAPICall && !dispatch.SupportsNoModelToolsPolicy(effectiveProvider, "agy") {
			exitUsage("submit", "provider", *traceID, fmt.Sprintf("provider %q does not support tool_policy=none (only agy supports runtime-enforced supplied_text)", effectiveProvider), "Use a provider that supports tool_policy=none (e.g. agy)", *jsonl)
		}
	}

	if *allowWorkerCommit && *permission != "workspace_write" {
		exitRuntime(
			"submit",
			"allow-worker-commit",
			*traceID,
			"E_COMMIT_REQUEST_FORBIDDEN_READ_ONLY",
			errors.New("E_COMMIT_REQUEST_FORBIDDEN_READ_ONLY: --allow-worker-commit requires workspace_write permission"),
			"Use --permission workspace_write with a valid --receipt-id, or omit --allow-worker-commit",
			*jsonl,
		)
	}

	// Validate request against security harness gatekeeper
	if err := harness.ValidateRequest(prompt, effectiveRole, *permission, dirs, *skipPermissions, *receiptID); err != nil {
		exitRuntime("submit", "", *traceID, cli.CodeHarness, fmt.Errorf("harness validation failed: %w", err), "Ensure role and permissions allow the requested action", *jsonl)
	}

	// DELTA-43 / #921: consult provider conformance ground truth (warn; refuse
	// when --enforce-conformance or auto-escalated Lane S unless --override-reason is given).
	var (
		conformanceOverride        map[string]any
		conformanceOverrideWarning string
	)
	if warning, refuse := conformanceGate(effectiveProvider, *enforceConformance); warning != "" {
		if refuse {
			if strings.TrimSpace(*overrideReason) == "" {
				exitRuntime("submit", "conformance", *traceID, "E_PROVIDER_CONFORMANCE_FAIL", errors.New(warning), "Choose a conformant provider, re-run 'g8s providers conformance --live', or pass --override-reason \"<why>\" to record an audited override", *jsonl)
			}
			conformanceOverride = conformanceOverridePayload(effectiveProvider, warning, *overrideReason)
			conformanceOverrideWarning = warning
			warnings = append(warnings, warning+" (overridden: "+strings.TrimSpace(*overrideReason)+")")
		} else {
			fmt.Fprintf(os.Stderr, "[warn] submit: %s\n", warning)
		}
	}

	dbPath, err := databasePath()
	if err != nil {
		exitRuntime("submit", "", *traceID, cli.CodeIO, err, "Failed to resolve database path", *jsonl)
	}
	store, err := controlplane.NewControlPlane(dbPath, nil)
	if err != nil {
		exitRuntime("submit", "", *traceID, cli.CodeRuntime, err, "Failed to open control plane database", *jsonl)
	}
	defer store.Close()

	payloadMap := map[string]any{
		"prompt":       prompt,
		"model":        effectiveModel,
		"role":         effectiveRole,
		"permission":   *permission,
		"timeout":      *timeout,
		"add_dirs":     dirs,
		"actor":        *actor,
		"effort_class": className,
		"routed_lane":  string(routedLane),
	}
	if class := strings.TrimSpace(*taskClass); class != "" {
		payloadMap["task_class"] = class
		warnings = appendOutcomeWarning(warnings, class, effectiveProvider, effectiveModel)
	}
	if effectiveToolPolicy != "" {
		payloadMap["tool_policy"] = effectiveToolPolicy
	}
	if modelRealigned {
		payloadMap["model_requested"] = modelRequested
		payloadMap["model_realigned"] = true
	}
	if effortOverride {
		payloadMap["effort_override"] = true
	}
	if effortOverrideDown {
		payloadMap["effort_override_down"] = true
	}
	if hasSignals {
		payloadMap["effort_source"] = sigRes.Source
		payloadMap["effort_signals"] = sigRes.EffortSignals()
	}
	if effectiveProvider != "" {
		payloadMap["provider"] = effectiveProvider
	}
	if appliedProfile != "" {
		payloadMap["profile"] = appliedProfile
	}
	if modelFromProfile {
		payloadMap["model_from_profile"] = true
	}
	if *receiptID != "" {
		payloadMap["receipt_id"] = *receiptID
		if claimBinding != nil {
			payloadMap["claim_binding"] = claimBinding
		}
	}
	if *skipPermissions {
		payloadMap["skip_permissions"] = true
	}
	if *allowWorkerCommit {
		payloadMap["allow_worker_commit"] = true
	}
	// #971 WP1: persisted into request_json so the W-layer sandbox gate reads
	// taskRequest.AllowDegradedSandbox for this task (fail-closed by default).
	if *allowDegradedSandbox {
		payloadMap["allow_degraded_sandbox"] = true
	}
	if routeDecision != nil {
		payloadMap["provider"] = routeDecision.Provider
		payloadMap["model"] = effectiveModel
		payloadMap["role"] = routeDecision.Role
		payloadMap["route_source"] = routeDecision.Source
		payloadMap["route_reason"] = routeDecision.Reason
	}
	if effortRes.Applied != "" {
		payloadMap["effort"] = effortRes.Applied
	}
	payloadMap["effort_requested"] = effortRes.Requested
	payloadMap["effort_applied"] = effortRes.Applied
	if effortRes.Mismatch {
		payloadMap["effort_mismatch"] = true
	}
	if effortRes.BudgetTokens > 0 {
		payloadMap["effort_budget_tokens"] = effortRes.BudgetTokens
	}
	if clocks != nil {
		payloadMap["clocks"] = clocks
	}
	if premiseResult != nil {
		payloadMap["premise_check"] = premisePayload(premiseResult, *overrideReason)
	}
	if conformanceOverride != nil {
		payloadMap["conformance_override"] = conformanceOverride
	}
	if *authorModel != "" {
		payloadMap["author_model"] = *authorModel
	}
	if *authorFamily != "" {
		payloadMap["author_family"] = *authorFamily
	}
	payload, err := json.Marshal(payloadMap)
	if err != nil {
		exitRuntime("submit", "", *traceID, cli.CodeRuntime, err, "Failed to serialize task payload", *jsonl)
	}

	var parentIDPtr *string
	if *parentTaskID != "" {
		parentTask, pErr := store.GetTask(context.Background(), *parentTaskID)
		if pErr == nil && parentTask != nil {
			if parentTask.ParentTaskID != nil && strings.TrimSpace(*parentTask.ParentTaskID) != "" {
				exitRuntime(
					"submit",
					"parent-task-id",
					*traceID,
					cli.CodeHarness,
					fmt.Errorf("containment depth exceeded: parent task %s is already an F2 subtask (ADR-0032 forbids F3+)", *parentTaskID),
					"Only F0 or F1 tasks may spawn subtasks (depth <= 2)",
					*jsonl,
				)
			}
			var parentReq struct {
				AddDirs []string `json:"add_dirs"`
			}
			if len(parentTask.Request) > 0 {
				_ = json.Unmarshal(parentTask.Request, &parentReq)
			}
			if len(parentReq.AddDirs) > 0 {
				if jErr := harness.ValidateScopeJail(dirs, parentReq.AddDirs); jErr != nil {
					exitRuntime(
						"submit",
						"add-dir",
						*traceID,
						cli.CodeHarness,
						fmt.Errorf("subtask scope escape: child add-dir must stay within parent task %s scope: %w", *parentTaskID, jErr),
						"Constrain subtask --add-dir within parent task's allowed directories",
						*jsonl,
					)
				}
			}
		}
		parentIDPtr = parentTaskID
	}

	task, err := store.SubmitTask(policy.WithFile(context.Background(), *policyFlag), controlplane.SubmitTaskRequest{
		IdempotencyKey: *key,
		ParentTaskID:   parentIDPtr,
		Priority:       *priority,
		MaxAttempts:    *maxAttempts,
		Model:          effectiveModel,
		Payload:        payload,
		Role:           effectiveRole,
		Permission:     *permission,
		Timeout:        *timeout,
		AddDirs:        dirs,
	})
	if err != nil {
		exitSubmitError("submit", *traceID, err, "Failed to submit task", *jsonl)
	}
	if premiseResult != nil && premiseResult.Overridden {
		if logErr := recordPremiseOverride(context.Background(), store, task.TaskID, *actor, premiseResult, *overrideReason); logErr != nil {
			exitRuntime("submit", "premise-check", *traceID, cli.CodeRuntime, logErr, "Premise override could not be recorded in the event log", *jsonl)
		}
	}
	if conformanceOverride != nil {
		if logErr := recordConformanceOverride(context.Background(), store, task.TaskID, *actor, effectiveProvider, conformanceOverrideWarning, *overrideReason); logErr != nil {
			exitRuntime("submit", "conformance", *traceID, cli.CodeRuntime, logErr, "Conformance override could not be recorded in the event log", *jsonl)
		}
	}

	if len(warnings) > 0 {
		task.Warnings = warnings
	}
	if clocks != nil {
		task.Clocks = clocks
	}

	env := cli.NewEnvelope("task", "submit", "", task)
	env.TraceID = *traceID
	if err := cli.WriteResponse(os.Stdout, env, *jsonl); err != nil {
		exitRuntime("submit", "", *traceID, cli.CodeIO, err, "", *jsonl)
	}
}

func defaultTimeoutForEffort(effort string) string {
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "none", "minimal", "low":
		return "45s"
	case "medium", "adaptive", "dynamic":
		return "90s"
	case "high", "xhigh", "max":
		return "240s"
	default:
		return "30s"
	}
}

func parseBakedModelSuffix(modelID string) (string, string, bool) {
	for _, lvl := range config.EffortLadder {
		suffix := "-" + lvl
		if len(modelID) >= len(suffix) && strings.EqualFold(modelID[len(modelID)-len(suffix):], suffix) {
			base := modelID[:len(modelID)-len(suffix)]
			return base, lvl, true
		}
	}
	return "", "", false
}

func matchModelID(candID, targetID string) bool {
	if strings.EqualFold(candID, targetID) {
		return true
	}
	candTrimmed := strings.TrimSuffix(candID, "-{effort}")
	targetTrimmed := strings.TrimSuffix(targetID, "-{effort}")
	if strings.EqualFold(candTrimmed, targetTrimmed) {
		return true
	}
	for _, lvl := range config.EffortLadder {
		if strings.EqualFold(candTrimmed, strings.TrimSuffix(targetTrimmed, "-"+lvl)) {
			return true
		}
		if strings.EqualFold(strings.TrimSuffix(candTrimmed, "-"+lvl), targetTrimmed) {
			return true
		}
	}
	return false
}

func isBakedNameProvider(manifest *config.File, provider, modelID string) bool {
	// 0. Manual submits may omit --provider entirely; the model id alone must
	// decide. Manifest ownership first — if any manifest provider declares this id,
	// that pairing decides (the realignment must never move a model onto a provider
	// that does not declare the target variant). Otherwise the catalog decides.
	if provider == "" {
		if manifest != nil {
			for _, p := range manifest.Providers {
				for _, m := range p.Models {
					if matchModelID(m.ID, modelID) {
						return m.EffortStyle == config.EffortStyleBakedName
					}
				}
			}
		}
		if cat, err := config.LoadDefaultCatalog(); err == nil && cat != nil {
			for _, cp := range cat.Providers {
				if cp.EffortStyle != config.EffortStyleBakedName {
					continue
				}
				for _, m := range cp.Models {
					if matchModelID(m.ID, modelID) {
						return true
					}
				}
			}
		}
		return false
	}

	if verdict, decided := manifestBakedNameVerdict(manifest, provider, modelID); decided {
		return verdict
	}
	// Undeclared style on the matched manifest model, or the manifest knows the
	// provider but not this id: fall through to the catalog, the effort-style
	// SSoT. (Issue #568: platform manifests declare model ids without styles and
	// shadowed the catalog's baked-name verdict, so mismatched (model, effort)
	// combos reached the worker CLI and died.)

	// 2. Check default catalog for the provider (model-level effort_style takes
	// precedence over provider-level style so fixed-reasoning orchestrators with
	// effort_style: none are never suffixed).
	cat, err := config.LoadDefaultCatalog()
	if err == nil && cat != nil {
		if cp, ok := cat.FindProvider(provider); ok {
			for _, m := range cp.Models {
				if matchModelID(m.ID, modelID) && m.EffortStyle != "" {
					return m.EffortStyle == config.EffortStyleBakedName
				}
			}
			if cp.EffortStyle == config.EffortStyleBakedName {
				return true
			}
		}
	}

	return false
}

// manifestBakedNameVerdict reports whether the user manifest itself decides the
// baked-name question for (provider, modelID). decided=false means the catalog
// must be consulted: either the matched model entry declares no effort style, or
// the manifest knows the provider but not this model id — platform manifests list
// one variant of a family while the catalog is the id+style SSoT for the rest
func manifestBakedNameVerdict(manifest *config.File, provider, modelID string) (baked bool, decided bool) {
	if manifest == nil {
		return false, false
	}
	for _, p := range manifest.Providers {
		if !strings.EqualFold(p.Name, provider) {
			continue
		}
		for _, m := range p.Models {
			if matchModelID(m.ID, modelID) {
				if m.EffortStyle == "" {
					return false, false
				}
				return m.EffortStyle == config.EffortStyleBakedName, true
			}
		}
		return false, false
	}
	return false, false
}

// isInsideGitWorkTree checks whether dir is inside a git work tree (#722).
func isInsideGitWorkTree(dir string) bool {
	cmd := exec.Command("git", "rev-parse", "--is-inside-work-tree")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(out)) == "true"
}

func isExplicitlyDisabledEnv(key string) bool {
	val := strings.TrimSpace(os.Getenv(key))
	return val == "0" || strings.EqualFold(val, "false")
}

func findUpwardRepoFile(startDir, relPath string) string {
	dir := startDir
	for {
		cand := filepath.Join(dir, relPath)
		if info, err := os.Stat(cand); err == nil && !info.IsDir() {
			return cand
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}
