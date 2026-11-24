// Package recovery resumes one immutable review snapshot after a usage limit.
package recovery

import (
	"bytes"
	"context"
	"errors"
	"io"
	"reflect"
	"slices"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
)

var ErrIneligible = failure.New("resume requires only usage-limit failures and no publication; investigate other failures or start a new review")

type Evidence struct {
	Run       stage.LoadedRun
	Providers []stage.LoadedProviderAttempt
}

// Inspect rejects missing/corrupt success evidence rather than rerunning it. All
// unfinished stages must have committed usage-limit outcomes; missing evidence
// is never interpreted as downstream blocking.
func Inspect(ctx context.Context, store artifacts.Store, req cloudstage.PrepareRequest) (Evidence, error) {
	var out Evidence
	if req.StoredInput == nil {
		return out, ErrIneligible
	} // no migration of historical inputs
	if err := cloudstage.HydrateExecution(ctx, store, &req); err != nil {
		return out, err
	}
	if req.Recovery != nil {
		var original bytes.Buffer
		ref := req.Recovery.OriginalInput
		if err := store.GetVerified(ctx, req.Bucket, artifacts.RunPrefix(req.RunID)+"/"+cloudstage.StoredInputPath, &original, ref.SizeBytes, ref.SHA256); err != nil {
			return out, failure.Wrap("original execution input cannot be verified", err)
		}
		var root cloudstage.PrepareRequest
		if err := manifests.DecodeJSON(original.Bytes(), &root); err != nil {
			return out, err
		}
		if root.RunID != req.RunID || root.Recovery != nil || !reflect.DeepEqual(root.Settings, req.Settings) {
			return out, failure.New("recovery differs from original execution input")
		}
		previous := req.Recovery.PreviousInput
		key, err := artifacts.RunKey(req.RunID, previous.Path)
		if err != nil {
			return out, err
		}
		var before bytes.Buffer
		if err := store.GetVerified(ctx, req.Bucket, key, &before, previous.SizeBytes, previous.SHA256); err != nil {
			return out, failure.Wrap("previous recovery input cannot be verified", err)
		}
		var parent cloudstage.PrepareRequest
		if err := manifests.DecodeJSON(before.Bytes(), &parent); err != nil {
			return out, err
		}
		generation := int64(0)
		if parent.Recovery != nil {
			generation = parent.Recovery.Generation
		}
		if generation+1 != req.Recovery.Generation || parent.RunID != req.RunID || len(parent.Providers) != len(req.Providers) {
			return out, failure.New("recovery generation lineage is invalid")
		}
		for i, p := range req.Providers {
			old := parent.Providers[i]
			if p.Provider != old.Provider || p.ReviewerKey() != old.ReviewerKey() || (p.ReuseNative && p.ProviderAttemptID != old.ProviderAttemptID) || (!p.ReuseNative && p.ProviderAttemptID != attemptID(req.RunID, req.Recovery.Generation, p.ReviewerKey())) {
				return out, failure.New("native attempt lineage is invalid")
			}
		}
	}
	run, err := stage.LoadRunManifest(ctx, store, req.Bucket, req.RunID)
	if err != nil {
		return out, err
	}
	out.Run = run
	if run.Manifest.SchemaVersion != manifests.RunManifestSchema || run.Manifest.Repository.Owner+"/"+run.Manifest.Repository.Name != req.Repository || run.Manifest.PullRequest != req.PullNumber || !reflect.DeepEqual(run.Manifest.Settings, req.Settings) || len(run.Manifest.ReviewerIDs()) != len(req.Providers) {
		return out, failure.New("recovery input differs from original snapshot")
	}
	for _, a := range run.Manifest.Artifacts {
		key, err := artifacts.RunKey(req.RunID, a.Path)
		if err != nil {
			return out, err
		}
		if err = store.GetVerified(ctx, req.Bucket, key, io.Discard, a.SizeBytes, a.SHA256); err != nil {
			return out, failure.Wrap("original prepared input could not be verified", err)
		}
	}
	ids := make([]stage.ProviderAttemptIdentity, len(req.Providers))
	for i, p := range req.Providers {
		ids[i] = stage.ProviderAttemptIdentity{ReviewerID: p.ReviewerID, Provider: p.Provider, AttemptID: p.ProviderAttemptID}
	}
	out.Providers, err = stage.LoadProviderAttempts(ctx, store, req.Bucket, req.RunID, ids)
	if err != nil {
		return out, err
	}
	limited, successes := false, 0
	for _, p := range out.Providers {
		m := p.Manifest
		if !slices.Contains(run.Manifest.ReviewerIDs(), m.ReviewerKey()) {
			return out, failure.New("native reviewer was not selected")
		}
		if run.Manifest.Settings != nil {
			if selected, ok := run.Manifest.Settings.Settings.FindInstance(m.ReviewerKey()); ok && m.Outcome == "success" && (selected.Provider != m.Provider || selected.Model != m.Model || selected.Reasoning != m.Reasoning || selected.ReviewIntensity != m.ReviewIntensity) {
				return out, failure.New("native model differs from frozen selection")
			}
		}
		if m.SchemaVersion != manifests.ProviderAttemptSchema {
			return out, ErrIneligible
		}
		if m.Input.RunManifestSHA256 != run.SHA256 || m.Input.RunManifestSizeBytes != run.Size {
			return out, failure.New("native attempt differs from pinned run")
		}
		if m.Outcome != "success" {
			if m.Classification != "usage_limit" {
				return out, ErrIneligible
			}
			limited = true
			continue
		}
		successes++
		id := stage.NormalizationIdentity{RunID: req.RunID, ReviewerID: m.ReviewerID, Provider: m.Provider, ProviderAttemptID: m.ProviderAttemptID, ConsolidationAttemptID: req.ConsolidationAttemptID}
		if _, err := stage.PrepareNormalization(ctx, store, req.Bucket, id); err != nil {
			return out, err
		}
		_, err := stage.LoadNormalization(ctx, store, req.Bucket, run, p, req.ConsolidationAttemptID)
		if err != nil {
			var e *stage.NormalizationLoadError
			if !errors.As(err, &e) || e.Reason != stage.NormalizationNotOK || e.Classification != reviewer.UsageLimit {
				return out, ErrIneligible
			}
			limited = true
		}
	}
	if successes > 0 {
		var b bytes.Buffer
		key, _ := artifacts.RunKey(req.RunID, manifests.ConsolidationAttemptPath(req.ConsolidationAttemptID))
		if _, _, err := store.GetExact(ctx, req.Bucket, key, &b, artifacts.MaxManifestBytes); err != nil {
			absent, probeErr := artifacts.Absent(ctx, store, req.Bucket, key, err)
			if probeErr != nil {
				return out, failure.Wrap("consolidation attempt manifest could not be read", errors.Join(err, probeErr))
			}
			if absent {
				return out, failure.Wrap("consolidation attempt manifest is missing", errors.Join(stage.ErrMissing, err))
			}
			return out, err
		}
		m, err := manifests.DecodeConsolidationAttempt(b.Bytes())
		if err != nil {
			return out, err
		}
		if m.SchemaVersion != manifests.ConsolidationAttemptSchema || m.RunID != req.RunID || m.ConsolidationAttemptID != req.ConsolidationAttemptID || m.Outcome != "failed" || m.Classification != "usage_limit" {
			return out, ErrIneligible
		}
		if m.Input == nil || m.Input.RunManifest.Path != "run-manifest.json" || m.Input.RunManifest.SizeBytes != run.Size || m.Input.RunManifest.SHA256 != run.SHA256 || len(m.Input.Providers) != len(out.Providers) {
			return out, failure.New("consolidation input does not match recovery lineage")
		}
		for i, p := range out.Providers {
			linked := m.Input.Providers[i]
			if linked.ReviewerKey() != p.Manifest.ReviewerKey() || linked.ProviderAttemptID != p.AttemptID || linked.AttemptManifest.Path != p.ManifestPath || linked.AttemptManifest.SHA256 != p.ManifestSHA256 || linked.AttemptManifest.SizeBytes != p.ManifestSize {
				return out, failure.New("consolidation selected different native evidence")
			}
		}
		limited = true
	}
	if !limited {
		return out, ErrIneligible
	}
	return out, nil
}
