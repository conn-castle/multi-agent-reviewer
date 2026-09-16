package finalize

import (
	"context"
	"encoding/json"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
)

// CompleteCoverage durably advances only provider attempts whose verified
// completion manifests report success. Callers invoke it after publication and
// history persistence have succeeded.
func CompleteCoverage(ctx context.Context, progress reviewprogress.Store, store artifacts.Store, req Request) error {
	raw, err := getBytes(ctx, store, req.Bucket, req.RunID, req.RunManifest, maxManifestBytes)
	if err != nil {
		return err
	}
	var run prepare.Manifest
	if err := json.Unmarshal(raw, &run); err != nil {
		return err
	}
	if run.Admission == nil {
		return nil
	}
	completed := map[string]reviewprogress.Coverage{}
	for _, ref := range req.ProviderAttempts {
		raw, err := getBytes(ctx, store, req.Bucket, req.RunID, ref.Attempt, maxManifestBytes)
		if err != nil {
			return err
		}
		provider, err := manifests.DecodeProviderAttempt(raw)
		if err != nil {
			return err
		}
		if provider.RunID != req.RunID || provider.Provider != ref.Provider || provider.ReviewerKey() != ref.ReviewerKey() || provider.ProviderAttemptID == "" || ref.Attempt.Path != manifests.ProviderAttemptPath(provider.Provider, provider.ProviderAttemptID) {
			return fail("verify", "provider attempt does not match coverage identity")
		}
		if provider.RecordedBy == "orchestration" {
			launchRaw, err := getBytes(ctx, store, req.Bucket, req.RunID, manifests.ObjectIdentity{Path: provider.LaunchEvidence.Path, SizeBytes: provider.LaunchEvidence.SizeBytes, SHA256: provider.LaunchEvidence.SHA256}, maxManifestBytes)
			if err != nil {
				return err
			}
			if err := manifests.VerifyProviderLaunchEvidence(launchRaw, provider); err != nil {
				return err
			}
		}
		if provider.Outcome == "success" {
			completed[ref.ReviewerKey()] = reviewprogress.Coverage{Ordinal: run.Admission.Ordinal, Head: run.HeadCommit, Base: run.BaseCommit, Fingerprint: reviewprogress.Fingerprint(run.Settings, ref.ReviewerKey())}
		}
	}
	return progress.Complete(ctx, run.Repository.ID, run.PullRequest, *run.Admission, completed)
}
