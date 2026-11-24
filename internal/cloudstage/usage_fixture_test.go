package cloudstage

import (
	"testing"
)

func TestFixtureUsageLimitUsesNativeAndNormalizationBoundaries(t *testing.T) {
	store, work := fixtureRun(t, "codex", "claude")
	reviewBranch(t, store, work[0], "usage_limit")
	reviewBranch(t, store, work[1], "success")
	out, err := runStage(t, Normalize, store, NormalizeRequest{RunID: fixtureRunID, Bucket: "test-artifacts", Provider: work[1].Provider, ReviewerID: work[1].ReviewerID, ProviderAttemptID: work[1].ProviderAttemptID, ConsolidationAttemptID: fixtureNorm, Fixture: true, ProductOutcome: "extraction_usage_limit"})
	if err != nil || out.Classification != "usage_limit" {
		t.Fatalf("Normalize=%+v err=%v", out, err)
	}
}
func TestLiveNormalizationRejectsFailureInjection(t *testing.T) {
	_, err := DecodeNormalize([]byte(`{"run_id":"abcdefghijklmnop","bucket":"test-artifacts","provider":"claude","provider_attempt_id":"claudeattempt001","normalization_attempt_id":"normalattempt001","product_outcome":"extraction_usage_limit"}`))
	if err == nil {
		t.Fatal("live Normalize accepted fixture outcome")
	}
}
