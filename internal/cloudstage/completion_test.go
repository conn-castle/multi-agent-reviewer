package cloudstage

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
)

func TestCompletionVerifiesCommittedSuccessFailureAndSkip(t *testing.T) {
	for _, kind := range []string{"success", "native failure", "extraction usage limit"} {
		t.Run(kind, func(t *testing.T) {
			store, providers := fixtureRun(t, "codex")
			p := providers[0]
			product := ""
			if kind == "native failure" {
				product = "usage_limit"
			}
			reviewBranch(t, store, p, product)
			review := ReviewRequest{RunID: fixtureRunID, Bucket: "mar-dev-bucket", Provider: p.Provider, ReviewerID: p.ReviewerID, ProviderAttemptID: p.ProviderAttemptID, Fixture: true, ProductOutcome: product}
			normalize := normalizeRequest(p)
			if kind == "extraction usage limit" {
				normalize.ProductOutcome = "extraction_usage_limit"
			}
			if _, err := runStage(t, Normalize, store, normalize); err != nil {
				t.Fatal(err)
			}
			norm := ConsolidateRequest{RunID: fixtureRunID, Bucket: "mar-dev-bucket", Providers: providers, ConsolidationAttemptID: fixtureNorm, Fixture: true}
			if _, err := runStage(t, Consolidate, store, norm); err != nil {
				t.Fatal(err)
			}
			for mode, req := range map[string]any{"review": review, "extract": normalize, "normalize": norm} {
				raw, _ := json.Marshal(req)
				if sum, err := CompletionResult(context.Background(), mode, raw, store); err != nil || len(sum) != 64 {
					t.Fatalf("%s completion sum=%s error=%v", mode, sum, err)
				}
			}
			delete(store.objects, "runs/"+fixtureRunID+"/"+manifests.ReviewResultPath(p.Provider, p.ReviewerKey(), p.ProviderAttemptID))
			raw, _ := json.Marshal(review)
			if _, err := CompletionResult(context.Background(), "review", raw, store); err == nil {
				t.Fatal("missing result accepted")
			}
		})
	}
}
