package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/tamld/g8s/internal/controlplane"
	"github.com/tamld/g8s/internal/dispatch"
	"github.com/tamld/g8s/internal/provider"
)

// agyUsage carries token usage metrics reported by the agy tool wrapper.

type agyUsage struct {
	InputTokens     int `json:"input_tokens"`
	OutputTokens    int `json:"output_tokens"`
	ThinkingTokens  int `json:"thinking_tokens"`
	CacheReadTokens int `json:"cache_read_tokens"`
	TotalTokens     int `json:"total_tokens"`
}

// agyResult represents the AGY tool's JSONL result format.
// The AGY tool outputs a stream of JSON objects, with the final one containing
// the result status. We parse the last valid JSON object with a "result" field.
type agyResult struct {
	Result struct {
		Status          string    `json:"status"`
		Error           string    `json:"error,omitempty"`
		Response        string    `json:"response,omitempty"`
		DurationSeconds float64   `json:"duration_seconds,omitempty"`
		Usage           *agyUsage `json:"usage,omitempty"`
	} `json:"result"`
}

// agyStreamErrorTail reports whether the captured stdout stream ends with an
// error_message step_update event without a result event after it (#331):
// the agent hit its ceiling or crashed mid-task, so "exit code 0" from the
// wrapper must not be promoted to a successful result.
func agyStreamErrorTail(stdoutText string) bool {
	lastWasError := false
	remText := stdoutText
	for len(remText) > 0 {
		var line string
		idx := strings.IndexByte(remText, '\n')
		if idx >= 0 {
			line = remText[:idx]
			remText = remText[idx+1:]
		} else {
			line = remText
			remText = ""
		}
		line = strings.TrimSpace(line)
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var probe struct {
			Event string `json:"event"`
			Step  *struct {
				StepType string `json:"step_type"`
			} `json:"step_update"`
		}
		if json.Unmarshal([]byte(line), &probe) != nil {
			continue
		}
		switch probe.Event {
		case "result":
			lastWasError = false // a result event supersedes any earlier error
		case "step_update":
			if probe.Step != nil && probe.Step.StepType != "" {
				lastWasError = probe.Step.StepType == "error_message"
			}
		}
	}
	return lastWasError
}

// parseAGYResult scans the captured stdout for AGY JSONL result format.
// Returns the last AGY result found, or nil if none.
func parseAGYResult(stdoutText string) *agyResult {
	remText := stdoutText
	for len(remText) > 0 {
		var line string
		idx := strings.LastIndexByte(remText, '\n')
		if idx >= 0 {
			line = remText[idx+1:]
			remText = remText[:idx]
		} else {
			line = remText
			remText = ""
		}

		line = strings.TrimSpace(line)
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var ar agyResult
		if json.Unmarshal([]byte(line), &ar) == nil && ar.Result.Status != "" {
			return &ar
		}
	}
	return nil
}

// extractAGYUsage scans captured stdout for token usage reported by AGY in
// result or step_update events. When a terminal result event is present, its
// cumulative usage is returned directly; when the stream ends early (e.g. on
// timeout) without a terminal result event, per-step step_update usage records
// are summed so partial runs report accurate cumulative token consumption.
func extractAGYUsage(stdoutText string) *agyUsage {
	var (
		terminalUsage  *agyUsage
		sum            agyUsage
		foundStepUsage bool
	)
	remText := stdoutText
	for len(remText) > 0 {
		var line string
		idx := strings.IndexByte(remText, '\n')
		if idx >= 0 {
			line = remText[:idx]
			remText = remText[idx+1:]
		} else {
			line = remText
			remText = ""
		}

		line = strings.TrimSpace(line)
		if len(line) == 0 || line[0] != '{' {
			continue
		}

		var ar agyResult
		if json.Unmarshal([]byte(line), &ar) == nil && ar.Result.Usage != nil {
			terminalUsage = ar.Result.Usage
		}
		var topProbe struct {
			Usage *agyUsage `json:"usage"`
		}
		if json.Unmarshal([]byte(line), &topProbe) == nil && topProbe.Usage != nil {
			terminalUsage = topProbe.Usage
		}

		var stepProbe struct {
			Step *struct {
				Usage *agyUsage `json:"usage"`
			} `json:"step_update"`
		}
		if json.Unmarshal([]byte(line), &stepProbe) == nil && stepProbe.Step != nil && stepProbe.Step.Usage != nil {
			u := stepProbe.Step.Usage
			sum.InputTokens += u.InputTokens
			sum.OutputTokens += u.OutputTokens
			sum.ThinkingTokens += u.ThinkingTokens
			sum.CacheReadTokens += u.CacheReadTokens
			sum.TotalTokens += u.TotalTokens
			foundStepUsage = true
		}
	}

	if terminalUsage != nil {
		return terminalUsage
	}
	if foundStepUsage {
		return &sum
	}
	return nil
}

// WorkerControlPlane is the narrow control-plane surface the supervisor needs.
// *controlplane.Store satisfies it directly.

var providerRefusalPhrases = []string{
	"this request was blocked by",
	"blocked by gemini's filters",
	"occasionally trigger by mistake on safe coding",
	"read more about [our policies here]",
}

func init() {
	for i, phrase := range providerRefusalPhrases {
		providerRefusalPhrases[i] = strings.ToLower(phrase)
	}
	for i, phrase := range unproductiveHelpPhrases {
		unproductiveHelpPhrases[i] = strings.ToLower(phrase)
	}
}

const (
	unproductiveMaxLines = 6
	unproductiveMaxBytes = 400
)

var unproductiveHelpPhrases = []string{
	"i don't have",
	"please paste",
	"i can't",
	"i'm unable",
	"cannot access",
}

// unproductiveSuccessResponse reports whether a non-empty SUCCESS response is
// ask-for-help or prompt echo without task evidence (#840). Deliberately
// conservative: above the line/byte floor, or without matching patterns, passes.
func unproductiveSuccessResponse(response string, markers []string) bool {
	response = strings.TrimSpace(response)
	if response == "" {
		return false
	}
	if responseLineCount(response) >= unproductiveMaxLines || len(response) >= unproductiveMaxBytes {
		return false
	}
	lower := strings.ToLower(response)
	for _, phrase := range unproductiveHelpPhrases {
		if strings.Contains(lower, phrase) {
			return true
		}
	}
	for _, marker := range markers {
		marker = strings.TrimSpace(marker)
		if marker == "" {
			continue
		}
		if responseDominantEcho(response, marker) {
			return true
		}
	}
	return false
}

func responseLineCount(s string) int {
	if s == "" {
		return 0
	}
	return strings.Count(s, "\n") + 1
}

// responseDominantEcho is true when the marker verbatim dominates the payload
// (exact-line echo of brief path / prompt marker), allowing one trailing
// "brief:" / "scout:" status line without the path (#840 live fixture).
func responseDominantEcho(response, marker string) bool {
	if !strings.Contains(response, marker) {
		return false
	}
	var lines []string
	for _, line := range strings.Split(response, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			lines = append(lines, trimmed)
		}
	}
	if len(lines) == 0 {
		return false
	}
	withMarker := 0
	for _, line := range lines {
		if strings.Contains(line, marker) {
			withMarker++
		}
	}
	if withMarker == len(lines) {
		return true
	}
	if withMarker < len(lines)-1 {
		return false
	}
	for _, line := range lines {
		if strings.Contains(line, marker) {
			continue
		}
		lower := strings.ToLower(line)
		if strings.HasPrefix(lower, "brief:") || strings.HasPrefix(lower, "scout:") {
			continue
		}
		return false
	}
	return len(lines) <= 5
}

// productivityEchoMarkers returns prompt-path hints for echo detection (#840).
func productivityEchoMarkers(promptPath string) []string {
	var markers []string
	if p := strings.TrimSpace(promptPath); p != "" {
		markers = append(markers, p)
	}
	data, err := os.ReadFile(promptPath)
	if err != nil {
		return markers
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.Contains(line, "/briefs/") || strings.HasSuffix(line, ".md") {
			markers = append(markers, line)
		}
	}
	return markers
}

// applyUnproductiveSuccessGate maps tiny ask-for-help/echo SUCCESS payloads to
// ok=false (#840).
func applyUnproductiveSuccessGate(wr workerResult, markers ...string) workerResult {
	if !wr.OK {
		return wr
	}
	resp := strings.TrimSpace(wr.Response)
	if resp == "" {
		return wr
	}
	if !unproductiveSuccessResponse(resp, markers) {
		return wr
	}
	wr.OK = false
	wr.Status = "failed"
	wr.Reason = "E_WORKER_UNPRODUCTIVE_SUCCESS: worker reported SUCCESS with ask-for-help or echo response (no task evidence)"
	wr.Summary = "worker response is unproductive (no task evidence produced)"
	return wr
}

func finalizeSuccessWorkerResult(wr workerResult, markers []string) workerResult {
	if wr.OK {
		wr = applyUnproductiveSuccessGate(wr, markers...)
	}
	return ensureFailureReason(wr)
}

// providerRefusalDetected reports whether the captured output is a provider
// content-filter refusal rather than task evidence. A refusal is not a
// result: classifying it as succeeded poisons the control plane with
// non-evidence (#344).
func providerRefusalDetected(stdoutText string) bool {
	lower := strings.ToLower(stdoutText)
	for _, phrase := range providerRefusalPhrases {
		if strings.Contains(lower, phrase) {
			return true
		}
	}
	return false
}

// maxFailureOutputTail is how much of a provider's error output a failure
// reason carries, so the operator sees the cause without digging in logs.
const maxFailureOutputTail = 500

// failureOutputTail returns the last maxFailureOutputTail bytes of a
// provider's output, secrets removed by the same redactor used for stored
// output. It returns "" when the output printed nothing.
func failureOutputTail(output string) string {
	clean := strings.TrimSpace(dispatch.SanitizeOutput(output))
	if clean == "" {
		return ""
	}
	if len(clean) > maxFailureOutputTail {
		clean = clean[len(clean)-maxFailureOutputTail:]
		clean = strings.TrimSpace(clean)
	}
	return strings.ToValidUTF8(clean, "")
}

// applyProviderStderrRefusal maps provider CLI refusals on stderr to ok=false (#825).
// A generic process-exit failure also gets the last 500 characters of the
// provider's error output in its reason.
func applyProviderStderrRefusal(wr workerResult, stderr string) workerResult {
	refusal, ok := provider.ClassifyProviderStderrRefusal(stderr)
	if !ok {
		return appendProcessExitOutput(wr, stderr)
	}
	wr.OK = false
	wr.Status = "failed"
	wr.Reason = refusal.Reason()
	wr.Summary = "provider refused the dispatch (typed refusal on stderr)"
	wr.Response = ""
	return wr
}

// appendProcessExitOutput adds the provider's error output to a generic
// process-exit reason, so a typed provider error is not lost in "exit code N".
func appendProcessExitOutput(wr workerResult, stderr string) workerResult {
	if wr.OK || !strings.HasPrefix(wr.Reason, "E_WORKER_PROCESS_EXIT") {
		return wr
	}
	tail := failureOutputTail(stderr)
	if tail == "" || strings.Contains(wr.Reason, tail) {
		return wr
	}
	wr.Reason += ": " + tail
	return wr
}

// applyEmptyOutputGate rejects a success that rests on exit code 0 alone while
// stdout is blank: some provider CLIs print a fatal error on stderr and still
// exit 0 (#1067). A workspace_write attempt is exempt because its deliverable
// is the worktree diff, which the diff firewall judges.
func applyEmptyOutputGate(wr workerResult, stdout, stderr, permission string) workerResult {
	if !wr.OK || strings.TrimSpace(stdout) != "" {
		return wr
	}
	if apiErr := extractWorkerAPIErrorLine(stderr); apiErr != "" {
		wr.OK = false
		wr.Status = "failed"
		wr.Reason = apiErr
		wr.Summary = "CLI agent reported API error on stderr with empty output"
		return wr
	}
	if !wr.inferred || permission == "workspace_write" {
		return wr
	}
	wr.OK = false
	wr.Status = "failed"
	wr.Reason = "E_WORKER_EMPTY_OUTPUT: provider exited 0 without any output (see stderr)"
	wr.Summary = "no task evidence produced by the provider process"
	return wr
}

// providerExitCode returns the exit code of the provider itself. In wrapper
// mode the observed code belongs to wrap-exec, whose envelope holds the real one.
func providerExitCode(rawResult []byte, processCode int) int {
	if childCode, ok := wrapperEnvelopeExitCode(rawResult); ok {
		return childCode
	}
	return processCode
}

// ensureFailureReason is the backstop for provider-controlled and dynamically
// constructed failures. Keep the verdict; explicitly identify missing evidence.
func ensureFailureReason(wr workerResult) workerResult {
	if !wr.OK && strings.TrimSpace(wr.Reason) == "" {
		wr.Reason = fmt.Sprintf("E_WORKER_FAILURE_REASON_MISSING: worker reported ok=false (status=%q) without a reason", wr.Status)
	}
	return wr
}

func readWorkerResult(rawResult []byte, stdoutText string, code int) (wrResult workerResult) {
	return readWorkerResultWithMarkers(rawResult, stdoutText, code, nil)
}

func readWorkerResultWithMarkers(rawResult []byte, stdoutText string, code int, markers []string) (wrResult workerResult) {
	defer func() { wrResult = finalizeSuccessWorkerResult(wrResult, markers) }()
	if envErr := dispatch.ParseWorkerEnvelope([]byte(stdoutText)); envErr != nil {
		var envE *dispatch.WorkerEnvelopeError
		reason := envErr.Error()
		if errors.As(envErr, &envE) && envE.Message != "" {
			reason = envE.Message
		}
		return workerResult{
			OK:      false,
			Status:  "failed",
			Reason:  reason,
			Summary: fmt.Sprintf("child process returned error envelope: %s", reason),
			Usage:   extractAGYUsage(stdoutText),
		}
	}

	// Check for AGY result format (JSONL with result.status field)
	agyRes := parseAGYResult(stdoutText)
	if agyRes != nil {
		if agyRes.Result.Status == "ERROR" {
			usage := agyRes.Result.Usage
			if usage == nil {
				usage = extractAGYUsage(stdoutText)
			}
			res := workerResult{
				OK:      false,
				Status:  "failed",
				Reason:  firstNonEmpty(strings.TrimSpace(agyRes.Result.Error), "E_PROVIDER_ERROR_REASON_MISSING: AGY returned ERROR without error details"),
				Summary: fmt.Sprintf("AGY returned error result: %s", agyRes.Result.Error),
				Usage:   usage,
			}
			if agyRes.Result.DurationSeconds > 0 {
				res.ProviderDurationSeconds = agyRes.Result.DurationSeconds
			}
			return res
		}
		if agyRes.Result.Status == "SUCCESS" {
			// #344: a content-filter refusal is never task evidence, even
			// when the provider stream reports SUCCESS around it. #443: the
			// scan is scoped to the final response — the stream routinely
			// echoes boilerplate (tool output, diffs of our own fixtures;
			// TestReadWorkerResultProviderRefusal embeds the phrase), and a
			// mid-stream echo must not outweigh a completed run.
			if providerRefusalDetected(agyRes.Result.Response) {
				return workerResult{
					OK:      false,
					Status:  "blocked",
					Reason:  "E_WORKER_PROVIDER_REFUSAL: provider content filter refused the prompt (no task evidence produced)",
					Summary: "worker response is a provider refusal, not a result",
				}
			}
			// #383: the model's response text IS the deliverable. A SUCCESS
			// stream with an empty or empty-object response produced no
			// evidence — reject it instead of sealing a hollow completion.
			if degenerateResponse(agyRes.Result.Response) {
				return workerResult{
					OK:      false,
					Status:  "failed",
					Reason:  "E_WORKER_EMPTY_SUCCESS_RESPONSE: worker stream reported SUCCESS without deliverable content (empty response)",
					Summary: "no task evidence produced by the worker response",
				}
			}
			usage := agyRes.Result.Usage
			if usage == nil {
				usage = extractAGYUsage(stdoutText)
			}
			res := workerResult{
				OK:       true,
				Status:   "succeeded",
				Response: agyRes.Result.Response,
				Summary:  "AGY completed successfully",
				Usage:    usage,
			}
			if agyRes.Result.DurationSeconds > 0 {
				res.ProviderDurationSeconds = agyRes.Result.DurationSeconds
			}
			return res
		}
	}

	// #344/#443: no final result event — the stream is the only evidence, so
	// the whole-stream refusal scan still applies there (true prompt-level
	// refusals emit no result event).
	if providerRefusalDetected(stdoutText) {
		return workerResult{
			OK:      false,
			Status:  "blocked",
			Reason:  "E_WORKER_PROVIDER_REFUSAL: provider content filter refused the prompt (no task evidence produced)",
			Summary: "worker response is a provider refusal, not a result",
		}
	}

	if len(rawResult) > 0 {
		var wr workerResult
		if json.Unmarshal(rawResult, &wr) == nil && wr.Status != "" {
			if wr.Usage == nil {
				wr.Usage = extractAGYUsage(stdoutText)
			}
			return wr
		}
		// #1067: wrap-exec records the child's real exit code in its
		// envelope and then exits 0 itself, so the process code seen here
		// is the wrapper's. The envelope is authoritative for the child.
		if childCode, ok := wrapperEnvelopeExitCode(rawResult); ok {
			code = childCode
		}
	}
	// Fallback 1: Extract fenced JSON from captured stdout
	for _, raw := range fencedJSONPattern.FindAllStringSubmatch(stdoutText, -1) {
		var fenced workerResult
		if json.Unmarshal([]byte(raw[1]), &fenced) == nil && fenced.Status != "" {
			if fenced.Usage == nil {
				fenced.Usage = extractAGYUsage(stdoutText)
			}
			return fenced
		}
	}
	// Fallback 2: Exit code based synthesis for CLI worker compatibility.
	// Guard (#331): an agent stream that terminates in error_message without
	// a result event must be classified as a (retryable) failure even when
	// the wrapper process exited 0 — otherwise ceiling-death runs are
	// silently reported as WORKER_COMPLETED with no deliverable.
	if code == 0 {
		if agyStreamErrorTail(stdoutText) {
			return workerResult{
				OK:      false,
				Status:  "failed",
				Reason:  "E_WORKER_STREAM_ERROR_TAIL: agent stream ended in error_message without a result event",
				Summary: "worker stream terminated mid-task before producing a result (likely context/step ceiling)",
				Usage:   extractAGYUsage(stdoutText),
			}
		}
		return workerResult{
			OK:       true,
			Status:   "succeeded",
			Summary:  "worker completed execution successfully",
			Usage:    extractAGYUsage(stdoutText),
			inferred: true,
		}
	}
	// Non-zero exit with an error tail: classify precisely for retry policy.
	if agyStreamErrorTail(stdoutText) {
		return workerResult{
			OK:      false,
			Status:  "failed",
			Reason:  fmt.Sprintf("E_WORKER_STREAM_ERROR_EXIT: worker stream ended in error_message (exit code %d)", code),
			Summary: "worker terminated mid-task before producing a result",
			Usage:   extractAGYUsage(stdoutText),
		}
	}
	return workerResult{
		OK:     false,
		Status: "failed",
		Reason: fmt.Sprintf("E_WORKER_PROCESS_EXIT: worker process exited with code %d", code),
		Usage:  extractAGYUsage(stdoutText),
	}
}

// validateResult performs schema and content validation on the worker result
// before finishing the attempt. Returns the validation result and any error calls to record.
func (s *Supervisor) validateResult(
	ctx context.Context,
	taskID, workerID string,
	attempt int,
	wr workerResult,
	resultJSON json.RawMessage,
	rawResult []byte,
	rawOversize bool,
	stdoutText, stderrText string,
) (controlplane.ResultValidation, []controlplane.ErrorCallRecord) {
	validation := controlplane.ResultValidation{
		Valid:         true,
		SchemaErrors:  []string{},
		ContentErrors: []string{},
		ValidatedBy:   workerID,
		Details:       map[string]string{},
	}
	var errorCalls []controlplane.ErrorCallRecord

	schemaError := func(msg string) {
		validation.Valid = false
		validation.SchemaErrors = append(validation.SchemaErrors, msg)
		errorCalls = append(errorCalls, controlplane.ErrorCallRecord{
			Timestamp:  float64(s.clock().UnixNano()) / 1e9,
			WorkerID:   workerID,
			Attempt:    attempt,
			ErrorType:  "schema_error",
			ErrorMsg:   msg,
			StackTrace: "",
		})
	}

	// #383: the worker-authored result file is constrained to the envelope
	// schema — whitelisted keys, boolean `ok`, non-empty string `status`,
	// object-typed `contract_violation`. The wrap-exec adapter's own
	// synthetic envelope (exactly {ok, exit_code}) is trusted infrastructure
	// and exempt; wrapper mode overwrites resultPath after the child exits,
	// so this gate is live for worker-authored files (stdout mode, fake
	// runners, wrapper failure).
	switch {
	case rawOversize:
		schemaError(fmt.Sprintf("worker result file exceeds %d bytes", maxResultFileBytes))
	case len(rawResult) > 0:
		var rawMap map[string]any
		if err := json.Unmarshal(rawResult, &rawMap); err != nil {
			schemaError(fmt.Sprintf("worker result file is not a JSON object: %v", err))
		} else if isWrapperEnvelopeMap(rawMap) {
			// trusted wrap-exec synthetic envelope — not worker-authored
		} else {
			allowed := map[string]bool{
				"ok": true, "status": true, "reason": true, "summary": true,
				"response": true, "contract_violation": true, "usage": true,
				"provider_duration_seconds": true,
			}
			for k := range rawMap {
				if !allowed[k] {
					schemaError(fmt.Sprintf("worker result file has unexpected field %q", k))
				}
			}
			if okVal, present := rawMap["ok"]; !present {
				schemaError(`worker result file missing required boolean field "ok"`)
			} else if _, isBool := okVal.(bool); !isBool {
				schemaError(`worker result file field "ok" is not a boolean`)
			}
			if statusVal, present := rawMap["status"]; !present {
				schemaError(`worker result file missing required string field "status"`)
			} else if statusStr, isStr := statusVal.(string); !isStr || statusStr == "" {
				schemaError(`worker result file field "status" must be a non-empty string`)
			}
			if cv, present := rawMap["contract_violation"]; present {
				if _, isObj := cv.(map[string]any); !isObj {
					schemaError(`worker result file field "contract_violation" must be a JSON object`)
				}
			}
		}
	}

	// Schema validation: check result has required structure
	if len(resultJSON) == 0 {
		validation.Valid = false
		validation.SchemaErrors = append(validation.SchemaErrors, "result is empty")
		errorCalls = append(errorCalls, controlplane.ErrorCallRecord{
			Timestamp:  float64(s.clock().UnixNano()) / 1e9,
			WorkerID:   workerID,
			Attempt:    attempt,
			ErrorType:  "schema_error",
			ErrorMsg:   "result is empty",
			StackTrace: "",
		})
	} else {
		var resultMap map[string]any
		if err := json.Unmarshal(resultJSON, &resultMap); err != nil {
			validation.Valid = false
			validation.SchemaErrors = append(validation.SchemaErrors, fmt.Sprintf("result is not valid JSON: %v", err))
			errorCalls = append(errorCalls, controlplane.ErrorCallRecord{
				Timestamp:  float64(s.clock().UnixNano()) / 1e9,
				WorkerID:   workerID,
				Attempt:    attempt,
				ErrorType:  "schema_error",
				ErrorMsg:   fmt.Sprintf("result is not valid JSON: %v", err),
				StackTrace: "",
			})
		} else {
			// Check for error envelope
			if okVal, ok := resultMap["ok"]; ok {
				if okBool, ok := okVal.(bool); ok && !okBool {
					validation.Valid = false
					validation.ContentErrors = append(validation.ContentErrors, "result.ok is false")
					errorCalls = append(errorCalls, controlplane.ErrorCallRecord{
						Timestamp:  float64(s.clock().UnixNano()) / 1e9,
						WorkerID:   workerID,
						Attempt:    attempt,
						ErrorType:  "content_error",
						ErrorMsg:   "result.ok is false",
						StackTrace: "",
					})
				}
			}
			// Check for AGY error status
			if resultVal, ok := resultMap["result"]; ok {
				if resultMapObj, ok := resultVal.(map[string]any); ok {
					if status, ok := resultMapObj["status"].(string); ok && status == "ERROR" {
						validation.Valid = false
						validation.ContentErrors = append(validation.ContentErrors, "AGY result status is ERROR")
						if errMsg, ok := resultMapObj["error"].(string); ok {
							errorCalls = append(errorCalls, controlplane.ErrorCallRecord{
								Timestamp:  float64(s.clock().UnixNano()) / 1e9,
								WorkerID:   workerID,
								Attempt:    attempt,
								ErrorType:  "content_error",
								ErrorMsg:   fmt.Sprintf("AGY error: %s", errMsg),
								StackTrace: "",
							})
						}
					}
				}
			}
		}
	}

	// Content validation: check workerResult status
	if !wr.OK {
		validation.Valid = false
		validation.ContentErrors = append(validation.ContentErrors, fmt.Sprintf("worker result not OK: %s", wr.Status))
		if wr.Reason != "" {
			errorCalls = append(errorCalls, controlplane.ErrorCallRecord{
				Timestamp:  float64(s.clock().UnixNano()) / 1e9,
				WorkerID:   workerID,
				Attempt:    attempt,
				ErrorType:  "execution_error",
				ErrorMsg:   wr.Reason,
				StackTrace: stderrText,
			})
		}
	}

	// Store validation details
	validation.Details["worker_status"] = wr.Status
	validation.Details["worker_ok"] = fmt.Sprintf("%v", wr.OK)
	if wr.Summary != "" {
		validation.Details["summary"] = wr.Summary
	}

	return validation, errorCalls
}

// validateContract performs contract validation (paths, tools, output size, schema)
// on the task result before finishing the attempt.
func (s *Supervisor) validateContract(
	ctx context.Context,
	taskID, workerID string,
	attempt int,
	resultJSON json.RawMessage,
) (controlplane.ContractValidation, []controlplane.ErrorCallRecord) {
	validation := controlplane.ContractValidation{
		Valid:          true,
		PathViolations: []string{},
		ToolViolations: []string{},
		ValidatedBy:    workerID,
		Details:        map[string]string{},
	}
	var errorCalls []controlplane.ErrorCallRecord

	// Get task to read contract fields
	task, err := s.cp.GetTask(ctx, taskID)
	if err != nil || task == nil {
		return validation, errorCalls
	}

	// Parse contract fields from request JSON
	var requestMap map[string]any
	if err := json.Unmarshal(task.Request, &requestMap); err != nil {
		return validation, errorCalls
	}

	// 1. Validate output size
	maxOutputSize := int64(1024 * 1024) // default 1MB
	if v, ok := requestMap["max_output_size"].(float64); ok {
		maxOutputSize = int64(v)
	}
	resultSize := int64(len(resultJSON))
	if resultSize > maxOutputSize {
		validation.Valid = false
		validation.OutputSizeViolated = true
		validation.Details["output_size_bytes"] = fmt.Sprintf("%d", resultSize)
		validation.Details["max_output_size_bytes"] = fmt.Sprintf("%d", maxOutputSize)
		errorCalls = append(errorCalls, controlplane.ErrorCallRecord{
			Timestamp:  float64(s.clock().UnixNano()) / 1e9,
			WorkerID:   workerID,
			Attempt:    attempt,
			ErrorType:  "contract_violation",
			ErrorMsg:   fmt.Sprintf("output size %d bytes exceeds max %d bytes", resultSize, maxOutputSize),
			StackTrace: "",
		})
	}

	// 2. Validate output schema if provided
	if outputSchemaRaw, ok := requestMap["output_schema"]; ok {
		outcome := validateOutputSchema(outputSchemaRaw, resultJSON)
		if outcome.Evaluated {
			if outcome.Valid {
				validation.Details["schema_validated"] = "true"
			} else {
				validation.Valid = false
				validation.SchemaErrors = append(validation.SchemaErrors, outcome.SchemaErrors...)
				for _, msg := range outcome.SchemaErrors {
					errorCalls = append(errorCalls, controlplane.ErrorCallRecord{
						Timestamp:  float64(s.clock().UnixNano()) / 1e9,
						WorkerID:   workerID,
						Attempt:    attempt,
						ErrorType:  "contract_violation",
						ErrorMsg:   msg,
						StackTrace: "",
					})
				}
			}
		}
	}

	// 3. Path and tool violations would be tracked during execution
	// These are typically detected by the runtime sandbox, not here
	// We store them for visibility

	return validation, errorCalls
}

// buildArgv assembles the worker invocation mirroring the baseline contract:
// prompt file in, structured result file out, explicit scope roots attached.
func (s *Supervisor) buildArgv(req taskRequest, promptPath, resultPath string) []string {
	noSandbox := req.NoSandbox
	switch req.Permission {
	case "workspace_write":
		noSandbox = true
	case "read_only", "automation_read":
		noSandbox = false
	}
	return dispatch.BuildWorkerArgv(dispatch.BuildWorkerArgvOptions{
		Binary:          s.binaryPath,
		PromptFile:      promptPath,
		Model:           req.Model,
		Role:            req.Role,
		Permission:      req.Permission,
		Timeout:         req.Timeout,
		ResultPath:      resultPath,
		AddDirs:         req.AddDirs,
		SkipPermissions: req.SkipPermiss,
		NoSandbox:       noSandbox,
		Effort:          req.Effort,
		ToolPolicy:      req.ToolPolicy,
	})
}

// snapshot removes leftover artifacts, exports the sealed receipt, and
// returns the freshest task view. Post-run it also re-checks the #988
// envelope invariant on the stored result — a terminal ok=false envelope
// without a typed {code, error} pair leaves a loud stderr breadcrumb (the
// mechanical guarantee lives in (*Supervisor).finishAttempt; this is the
// probe-style backstop so a leaky call site can never fail silently).
func (s *Supervisor) snapshot(ctx context.Context, taskID, runDir string, leftovers ...string) (*controlplane.Task, error) {
	for _, path := range leftovers {
		os.Remove(path)
	}
	s.ExportReceipt(ctx, taskID, runDir)
	task, err := s.cp.GetTask(ctx, taskID)
	if err == nil && task != nil && len(task.Result) > 0 {
		if verr := ValidateResultEnvelope(task.Result); verr != nil {
			fmt.Fprintf(os.Stderr, "[warn] worker: post-run envelope invariant check failed for %s: %v\n", taskID, verr)
		}
	}
	return task, err
}
