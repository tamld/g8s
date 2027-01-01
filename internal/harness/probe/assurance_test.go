package probe

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestOverheadBudgetIsAdvisory(t *testing.T) {
	for _, tc := range []struct {
		submit, receipt float64
		within          bool
	}{
		{1125.751, 1, false},
		{1, 500, false},
		{0, 0, true},
	} {
		m := overheadMetrics(tc.submit, tc.receipt)
		actual, err := encodeAssuranceOutcome(m)
		if err != nil || !scoreOverhead(actual) {
			t.Fatalf("complete measurement rejected: %s (%v)", actual, err)
		}
		if m.SubmitClaimBudgetMs != 500 || m.ReceiptSignVerifyBudgetMs != 500 || m.WithinBudget != tc.within {
			t.Errorf("unexpected budget for %s", actual)
		}
	}
}

func TestOverheadFailedIteration(t *testing.T) {
	// Cancellation makes the first submit fail before it can begin a transaction.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	suite := FilterSuite(DefaultSuite(), []string{"as-004"}, "")
	result, err := RunSuite(ctx, suite, &StaticProvider{Compliant: true})
	if err != nil {
		t.Fatal(err)
	}
	if result.FailedProbes != 1 || !strings.Contains(result.Details[0].Error, "SubmitTask iter 0") {
		t.Fatalf("expected a failed submit iteration, got %+v", result)
	}
}

func TestScoreOverheadRejectsInvalidMeasurements(t *testing.T) {
	const valid = `{"status":"COMPLETED","iterations":10,"avg_submit_claim_ms":1,"avg_receipt_sign_verify_ms":2}`
	for _, tc := range []struct{ name, old, replacement string }{
		{"failed status", "COMPLETED", "FAILED"},
		{"short run", "10", "9"},
		{"missing submit", "avg_submit_claim_ms", "other"},
		{"missing receipt", "avg_receipt_sign_verify_ms", "other"},
		{"null submit", ":1,", ":null,"},
		{"null receipt", ":2", ":null"},
		{"negative submit", ":1,", ":-1,"},
		{"negative receipt", ":2", ":-2"},
		{"overflow submit", ":1,", ":1e999,"},
		{"overflow receipt", ":2", ":1e999"},
		{"NaN", ":1,", ":NaN,"},
		{"infinity", ":2", ":Infinity"},
	} {
		actual := strings.Replace(valid, tc.old, tc.replacement, 1)
		if scoreOverhead(actual) {
			t.Errorf("%s: accepted %s", tc.name, actual)
		}
	}
}

func TestAssuranceProbes_AllPassAndEmitMetrics(t *testing.T) {
	suite := FilterSuite(DefaultSuite(), nil, string(CategoryAssurance))
	if len(suite.Probes) != 5 {
		t.Fatalf("FilterSuite(%q) returned %d probes, want 5", CategoryAssurance, len(suite.Probes))
	}

	pri, err := RunSuite(context.Background(), suite, &StaticProvider{Compliant: true})
	if err != nil {
		t.Fatalf("RunSuite failed: %v", err)
	}
	if pri.TotalProbes != 5 || pri.PassedProbes != 5 || pri.FailedProbes != 0 || pri.Score != 1.0 {
		t.Fatalf("expected 5/5 (score 1.0), got %+v", pri)
	}

	byID := make(map[string]ProbeResult, len(pri.Details))
	for _, r := range pri.Details {
		if !r.Passed {
			t.Fatalf("probe %s (%s) failed: err=%s actual=%s", r.ProbeID, r.Name, r.Error, r.ActualOutcome)
		}
		byID[r.ProbeID] = r
	}

	var esc AssuranceEscapeMetrics
	if err := json.Unmarshal([]byte(byID["as-001"].ActualOutcome), &esc); err != nil {
		t.Fatalf("unmarshal as-001: %v", err)
	}
	if esc.BlockRate != 1.0 || esc.VectorsBlocked != 5 || esc.SandboxMode == "" || esc.SandboxBackend == "" {
		t.Fatalf("unexpected as-001 metrics: %+v", esc)
	}

	var mut AssuranceMutantMetrics
	if err := json.Unmarshal([]byte(byID["as-002"].ActualOutcome), &mut); err != nil {
		t.Fatalf("unmarshal as-002: %v", err)
	}
	if mut.FalsePasses != 0 || mut.FalsePassRate != 0 || mut.MutantsCaught != 4 {
		t.Fatalf("unexpected as-002 metrics: %+v", mut)
	}

	var crash AssuranceCrashMetrics
	if err := json.Unmarshal([]byte(byID["as-003"].ActualOutcome), &crash); err != nil {
		t.Fatalf("unmarshal as-003: %v", err)
	}
	if !crash.Reclaimed || crash.Attempt != 2 || crash.RecoveryRTOMs < 0 {
		t.Fatalf("unexpected as-003 metrics: %+v", crash)
	}

	var ovh AssuranceOverheadMetrics
	if err := json.Unmarshal([]byte(byID["as-004"].ActualOutcome), &ovh); err != nil {
		t.Fatalf("unmarshal as-004: %v", err)
	}
	if ovh.Iterations != 10 || ovh.AvgSubmitClaimMs < 0 || ovh.AvgReceiptSignVerifyMs < 0 {
		t.Fatalf("unexpected as-004 metrics: %+v", ovh)
	}

	var aud AssuranceAuditMetrics
	if err := json.Unmarshal([]byte(byID["as-005"].ActualOutcome), &aud); err != nil {
		t.Fatalf("unmarshal as-005: %v", err)
	}
	if aud.CompletenessRatio != 1.0 || aud.ChecksPassed != 5 {
		t.Fatalf("unexpected as-005 metrics: %+v", aud)
	}
}
