package cloudstage

import (
	"testing"
)

func TestFixtureUsageLimitUsesNativeAndExtractionBoundaries(t *testing.T) {
	store, work := fixtureRun(t, "codex", "claude")
	reviewBranch(t, store, work[0], "usage_limit")
	reviewBranch(t, store, work[1], "success")
	out, err := runStage(t, Extract, store, ExtractRequest{RunID: fixtureRunID, Bucket: "test-artifacts", Provider: work[1].Provider, ReviewerID: work[1].ReviewerID, ProviderAttemptID: work[1].ProviderAttemptID, NormalizationAttemptID: fixtureNorm, Fixture: true, ProductOutcome: "extraction_usage_limit"})
	if err != nil || out.Classification != "usage_limit" {
		t.Fatalf("extraction=%+v err=%v", out, err)
	}
}
func TestLiveExtractionRejectsFailureInjection(t *testing.T) {
	_, err := DecodeExtract([]byte(`{"run_id":"abcdefghijklmnop","bucket":"test-artifacts","provider":"claude","provider_attempt_id":"claudeattempt001","normalization_attempt_id":"normalattempt001","product_outcome":"extraction_usage_limit"}`))
	if err == nil {
		t.Fatal("live extraction accepted fixture outcome")
	}
}
