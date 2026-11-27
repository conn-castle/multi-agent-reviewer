package launchreconcile

import (
	"context"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
)

func TestReconcilePreservesPreInputFailureWithoutInventingSnapshotIdentity(t *testing.T) {
	for _, mismatch := range []bool{false, true} {
		name := "unverified input"
		if mismatch {
			name = "mismatched verified input"
		}
		t.Run(name, func(t *testing.T) {
			store, event := fixture(t)
			m := manifests.ProviderAttempt{CheckoutIntegrity: "unknown", SchemaVersion: manifests.ProviderAttemptSchema, RunID: event.RunID, Provider: event.Provider, ProviderAttemptID: event.ProviderAttemptID, Input: manifests.InputIdentity{RunManifestPath: "run-manifest.json"}, Model: "pre-input-default", Reasoning: "high", Outcome: "failed", Classification: "artifact_transfer_failed", StartedAt: "2026-09-12T03:46:00Z", CompletedAt: "2026-09-12T03:47:00Z", ElapsedMS: 60000}
			if mismatch {
				m.Input.RunManifestSHA256, m.Input.RunManifestSizeBytes = strings.Repeat("f", 64), 12
			}
			raw, err := manifests.EncodeReviewResult(manifests.ReviewResult{Manifest: m, Measurements: telemetry.UnstartedMeasurements()})
			if err != nil {
				t.Fatal(err)
			}
			key, _ := artifacts.RunKey(event.RunID, manifests.ReviewResultPath(event.Provider, event.Provider, event.ProviderAttemptID))
			store.objects[key] = raw
			got, err := (Reconciler{Store: store}).Handle(context.Background(), event)
			if mismatch {
				if err == nil {
					t.Fatal("mismatched verified identity accepted")
				}
				return
			}
			_, sum := artifacts.HashBytes(raw)
			if err != nil || got.Status != "recorded" || got.ManifestSHA256 != sum || string(store.objects[key]) != string(raw) || len(store.objects) != 2 {
				t.Fatalf("completion changed or rejected: %+v %v", got, err)
			}
		})
	}
}

// Early host failures record model and reasoning "unresolved" because the
// frozen selection was never consumed; such a completion is still canonical.
func TestReconcileAcceptsUnresolvedEarlyFailureCompletion(t *testing.T) {
	store, event := fixture(t)
	m := manifests.ProviderAttempt{CheckoutIntegrity: "unknown", SchemaVersion: manifests.ProviderAttemptSchema, RunID: event.RunID, Provider: event.Provider, ProviderAttemptID: event.ProviderAttemptID, Input: manifests.InputIdentity{RunManifestPath: "run-manifest.json"}, Model: "unresolved", Reasoning: "unresolved", Outcome: "failed", Classification: "artifact_transfer_failed", StartedAt: "2026-09-12T03:46:00Z", CompletedAt: "2026-09-12T03:46:01Z", ElapsedMS: 1000}
	if !m.UnverifiedInput() {
		t.Fatal("fixture is not an unverified-input completion")
	}
	raw, err := manifests.EncodeReviewResult(manifests.ReviewResult{Manifest: m, Measurements: telemetry.UnstartedMeasurements()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manifests.DecodeReviewResult(raw); err != nil {
		t.Fatalf("unresolved early-failure manifest violates the contract: %v", err)
	}
	key, _ := artifacts.RunKey(event.RunID, manifests.ReviewResultPath(event.Provider, event.Provider, event.ProviderAttemptID))
	store.objects[key] = raw
	got, err := (Reconciler{Store: store, ECR: fakeECR{}}).Handle(context.Background(), event)
	_, sum := artifacts.HashBytes(raw)
	if err != nil || got.Status != "recorded" || got.ManifestSHA256 != sum || len(store.objects) != 2 {
		t.Fatalf("unresolved early-failure completion was rejected or replaced: %+v %v", got, err)
	}
}
