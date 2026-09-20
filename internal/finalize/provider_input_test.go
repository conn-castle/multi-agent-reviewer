package finalize

import (
	"context"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

func TestFinalizeRecordsPreInputFailureButRejectsMismatchedVerifiedInput(t *testing.T) {
	for _, unverified := range []bool{true, false} {
		name := "mismatched verified input"
		if unverified {
			name = "failure before snapshot"
		}
		t.Run(name, func(t *testing.T) {
			fx := newFixture(t)
			fx.provider.Outcome = "failed"
			fx.provider.Classification = string(reviewer.ArtifactTransfer)
			fx.provider.NativeOutput = nil
			if unverified {
				fx.provider.Input = manifests.InputIdentity{RunManifestPath: "run-manifest.json"}
			} else {
				fx.provider.Input.RunManifestSHA256 = strings.Repeat("f", 64)
			}
			fx.putJSON(manifests.ProviderAttemptPath(reviewer.Codex, fx.providerID), fx.provider)
			pub := &FakePublisher{}
			result, err := Run(context.Background(), fx.request(false), Deps{Store: fx.store, DB: NewMemoryDB(), Publisher: pub})
			if unverified {
				if err != nil || result.Outcome != "failed" || result.Classification != string(reviewer.ArtifactTransfer) {
					t.Fatalf("result=%+v err=%v", result, err)
				}
			} else if err == nil {
				t.Fatal("mismatched verified input accepted")
			}
			if pub.Creates != 0 || result.Publication != nil {
				t.Fatal("failed input produced a review publication")
			}
		})
	}
}
