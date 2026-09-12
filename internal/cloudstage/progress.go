package cloudstage

import (
	"context"
	"encoding/json"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/finalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
)

// Coverage is committed only after publication and history have both succeeded.
func completeCoverage(ctx context.Context, host Host, store artifacts.Store, req finalize.Request) error {
	raw, err := getObject(ctx, store, req.Bucket, req.RunID, req.RunManifest)
	if err != nil {
		return err
	}
	var run prepare.Manifest
	if err = json.Unmarshal(raw, &run); err != nil {
		return err
	}
	if run.Admission == nil {
		return nil
	}
	completed := map[string]reviewprogress.Coverage{}
	for _, ref := range req.ProviderAttempts {
		raw, err := getObject(ctx, store, req.Bucket, req.RunID, ref.Attempt)
		if err != nil {
			return err
		}
		p, err := manifests.DecodeProviderAttempt(raw)
		if err != nil {
			return err
		}
		if p.Outcome == "success" {
			completed[ref.Provider] = reviewprogress.Coverage{Ordinal: run.Admission.Ordinal, Head: run.HeadCommit, Base: run.BaseCommit, Fingerprint: reviewprogress.Fingerprint(run.Settings, ref.Provider)}
		}
	}
	progress, err := host.loadProgress(ctx)
	if err != nil {
		return err
	}
	return progress.Complete(ctx, run.Repository.ID, run.PullRequest, *run.Admission, completed)
}
