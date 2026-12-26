// Package recovery resumes one immutable review snapshot after a usage limit.
package recovery

import (
	"bytes"
	"context"
	"errors"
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
	Run            stage.LoadedRun
	Providers      []stage.LoadedProviderAttempt
	LicenseBlocked *cloudstage.LicenseBlock
	ReuseNative    []bool
}

// Inspect rejects missing/corrupt success evidence rather than rerunning it. All
// unfinished stages must have committed usage-limit outcomes; missing evidence
// is never interpreted as downstream blocking.
func Inspect(ctx context.Context, store artifacts.Store, req cloudstage.PrepareRequest) (Evidence, error) {
	var out Evidence
	// Recovery needs the stored input to verify the execution identity.
	if req.StoredInput == nil {
		return out, ErrIneligible
	}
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
	run, err := stage.LoadPreparedRun(ctx, store, req.Bucket, req.RunID)
	if err != nil {
		return out, err
	}
	out.Run = run
	if run.Manifest.SchemaVersion != manifests.RunManifestSchema || run.Manifest.Repository.Owner+"/"+run.Manifest.Repository.Name != req.Repository || run.Manifest.PullRequest != req.PullNumber || !reflect.DeepEqual(run.Manifest.Settings, req.Settings) || len(run.Manifest.ReviewerIDs()) != len(req.Providers) {
		return out, failure.New("recovery input differs from original snapshot")
	}
	if err := run.VerifyArtifacts(ctx, store, req.Bucket); err != nil {
		if errors.Is(err, stage.ErrSnapshotUnavailable) {
			return out, err
		}
		return out, failure.Wrap("original prepared input could not be verified", err)
	}
	gen := int64(0)
	if req.Recovery != nil {
		gen = req.Recovery.Generation
	}
	blocked, err := loadLicenseBlockEvidence(ctx, store, req.Bucket, req.RunID, gen)
	if err != nil {
		return out, err
	}
	if blocked != nil {
		out.LicenseBlocked = blocked
		out.ReuseNative = make([]bool, len(req.Providers))
		for i, p := range req.Providers {
			if !p.ReuseNative {
				continue
			}
			id := stage.ProviderAttemptIdentity{ReviewerID: p.ReviewerID, Provider: p.Provider, AttemptID: p.ProviderAttemptID}
			loaded, err := stage.LoadProviderManifest(ctx, store, req.Bucket, req.RunID, id)
			if err != nil {
				return out, err
			}
			m := loaded.Manifest
			if !slices.Contains(run.Manifest.ReviewerIDs(), m.ReviewerKey()) {
				return out, failure.New("native reviewer was not selected")
			}
			if run.Manifest.Settings != nil {
				if selected, ok := run.Manifest.Settings.Settings.FindInstance(m.ReviewerKey()); ok && m.Outcome == "success" && (selected.Provider != m.Provider || selected.Model != m.Model || selected.Reasoning != m.Reasoning || selected.ReviewIntensity != m.ReviewIntensity) {
					return out, failure.New("native model differs from frozen selection")
				}
			}
			if m.SchemaVersion != manifests.ProviderAttemptSchema || m.Outcome != "success" {
				return out, ErrIneligible
			}
			if m.Input.RunManifestSHA256 != run.SHA256 || m.Input.RunManifestSizeBytes != run.Size {
				return out, failure.New("native attempt differs from pinned run")
			}
			out.ReuseNative[i] = true
		}
		return out, nil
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
			e, ok := errors.AsType[*stage.NormalizationLoadError](err)
			if !ok || e.Reason == stage.NormalizationTransfer {
				return out, err
			}
			if e.Reason != stage.NormalizationNotOK || e.Classification != reviewer.UsageLimit {
				return out, ErrIneligible
			}
			limited = true
		}
	}
	if successes > 0 {
		commit, _, err := stage.LoadConsolidateResult(ctx, store, req.Bucket, req.RunID, req.ConsolidationAttemptID, nil)
		if err != nil {
			return out, failure.Wrap("Consolidate result could not be verified", err)
		}
		m := commit.Manifest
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

func loadLicenseBlockEvidence(ctx context.Context, store artifacts.Store, bucket, runID string, gen int64) (*cloudstage.LicenseBlock, error) {
	key, err := artifacts.RunKey(runID, cloudstage.LicenseBlockPath(gen))
	if err != nil {
		return nil, err
	}
	found, probed, err := artifacts.ProbeExists(ctx, store, bucket, key)
	if err != nil {
		return nil, err
	}
	if probed && !found {
		return nil, nil
	}
	var body bytes.Buffer
	if _, _, err := store.GetExact(ctx, bucket, key, &body, artifacts.MaxManifestBytes); err != nil {
		if !probed && artifacts.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	block, err := cloudstage.DecodeLicenseBlock(body.Bytes(), runID, gen)
	if err != nil {
		return nil, err
	}
	return &block, nil
}
