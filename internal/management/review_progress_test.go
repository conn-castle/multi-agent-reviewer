package management

import (
	"context"
	"errors"
	"github.com/conn-castle/multi-agent-reviewer/internal/testevidence"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

func TestProviderProgressReportsOnlyVerifiedReviewerResults(t *testing.T) {
	ctx := context.Background()
	req := cloudstage.PrepareRequest{RunID: "abcdefghijklmnop"}
	work := cloudstage.ProviderWork{Provider: reviewer.Codex, ProviderAttemptID: "codexattempt0001"}
	waiting := reviewAgent{ID: "codex", State: "Awaiting result", Model: "Pending", Reasoning: "Pending"}
	key, err := artifacts.RunKey(req.RunID, manifests.ReviewResultPath(work.Provider, work.ReviewerKey(), work.ProviderAttemptID))
	if err != nil {
		t.Fatal(err)
	}
	attempt := manifests.ProviderAttempt{
		CheckoutIntegrity: "unknown",
		SchemaVersion:     manifests.ProviderAttemptSchema, RunID: req.RunID, Provider: reviewer.Codex, ProviderAttemptID: work.ProviderAttemptID,
		Input: manifests.InputIdentity{RunManifestPath: "run-manifest.json", RunManifestSHA256: strings.Repeat("a", 64), RunManifestSizeBytes: 1},
		Model: "gpt-5", Reasoning: "low", Outcome: "failed", Classification: string(reviewer.LaunchFailed),
		StartedAt: "2026-09-04T04:00:00Z", CompletedAt: "2026-09-04T04:01:00Z", ElapsedMS: 60000,
		RecordedBy: "orchestration", LaunchEvidence: &manifests.LinkedObject{Path: "review/codex/codex/codexattempt0001/evidence/launch/2.json", SizeBytes: 1, SHA256: strings.Repeat("b", 64)},
	}
	valid := testevidence.ManifestPrefix(t, manifests.ReviewResultSchema, attempt)
	other := attempt
	other.ProviderAttemptID = "codexattempt0002"
	other.LaunchEvidence = &manifests.LinkedObject{Path: "review/codex/codex/codexattempt0002/evidence/launch/2.json", SizeBytes: 1, SHA256: strings.Repeat("b", 64)}
	mismatched := testevidence.ManifestPrefix(t, manifests.ReviewResultSchema, other)
	for _, tc := range []struct {
		name     string
		store    artifacts.Store
		object   []byte
		probeErr error
		state    string
		message  string
	}{
		{name: "no result yet", store: &memoryArtifacts{}, state: "Awaiting result"},
		{name: "store cannot probe", store: struct{ artifacts.Store }{&memoryArtifacts{}}, state: "Status unavailable", message: "could not be read"},
		{name: "probe fails", store: &memoryArtifacts{}, probeErr: errors.New("denied"), state: "Status unavailable", message: "could not be read"},
		{name: "unparseable result", store: &memoryArtifacts{}, object: []byte(`{"schema_version":`), state: "Status unavailable", message: "could not be verified"},
		{name: "result for another attempt", store: &memoryArtifacts{}, object: mismatched, state: "Status unavailable", message: "could not be verified"},
		{name: "verified result", store: &memoryArtifacts{}, object: valid, state: "failed", message: string(reviewer.LaunchFailed)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if store, ok := tc.store.(*memoryArtifacts); ok {
				store.probeErr = tc.probeErr
				if tc.object != nil {
					store.objects = map[string][]byte{key: tc.object}
				}
			}
			got := (&ReviewService{Artifacts: tc.store, Bucket: "mar-artifacts"}).providerProgress(ctx, req, work, waiting)
			if got.State != tc.state || !strings.Contains(got.Message, tc.message) {
				t.Fatalf("progress: %+v", got)
			}
			if tc.state == "failed" && (got.Model != "gpt-5" || got.Reasoning != "low" || got.Duration != "1m0s") {
				t.Fatalf("verified result details: %+v", got)
			}
			if tc.state != "failed" && got.Model != "Pending" {
				t.Fatalf("unverified result changed the frozen display: %+v", got)
			}
		})
	}
}
