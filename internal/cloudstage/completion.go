package cloudstage

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/publish"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
)

// Completion is a validated task request reused for schedule and result checks.
// Its private fields keep decoding/hydration at the trusted request boundary.
type Completion struct {
	mode          string
	review        ReviewRequest
	normalization NormalizeRequest
	consolidate   ConsolidateRequest
}

func DecodeCompletion(ctx context.Context, mode string, raw []byte, store artifacts.Store) (Completion, error) {
	c := Completion{mode: mode}
	var err error
	switch mode {
	case "review":
		c.review, err = DecodeReview(raw)
	case "extract":
		c.normalization, err = DecodeNormalize(raw)
	case "normalize":
		c.consolidate, err = DecodeConsolidate(raw)
		if err == nil {
			err = c.consolidate.hydrate(ctx, store)
		}
	default:
		err = errors.New("unsupported completion stage")
	}
	return c, err
}

// CompletionResult is a digest of exact immutable result identities, never
// native text. Failure and skip are committed outcomes too; absence is not.
func CompletionResult(ctx context.Context, mode string, raw []byte, store artifacts.Store) (string, error) {
	c, err := DecodeCompletion(ctx, mode, raw, store)
	if err != nil {
		return "", err
	}
	return c.Result(ctx, store)
}

func (c Completion) Result(ctx context.Context, store artifacts.Store) (string, error) {
	mode := c.mode
	var refs []manifests.ObjectIdentity
	var runID, bucket, norm string
	var selected stage.ProviderAttemptIdentity
	switch mode {
	case "review":
		r := c.review
		runID, bucket = r.RunID, r.Bucket
		selected = stage.ProviderAttemptIdentity{Provider: r.Provider, ReviewerID: r.ReviewerID, AttemptID: r.ProviderAttemptID}
	case "extract":
		r := c.normalization
		runID, bucket, norm = r.RunID, r.Bucket, r.ConsolidationAttemptID
		selected = stage.ProviderAttemptIdentity{Provider: r.Provider, ReviewerID: r.ReviewerID, AttemptID: r.ProviderAttemptID}
	case "normalize":
		r := c.consolidate
		f, err := RequestFromExactKeys(ctx, store, PublishRequest{RunID: r.RunID, Bucket: r.Bucket, Providers: r.Providers, ConsolidationAttemptID: r.ConsolidationAttemptID})
		if err != nil {
			return "", err
		}
		err = publish.VerifyArtifacts(ctx, f, store)
		if err != nil {
			return "", err
		}
		refs = append(refs, f.RunManifest)
		for _, p := range f.ProviderAttempts {
			refs = append(refs, p.Attempt)
		}
		if f.ConsolidationAttempt != nil {
			refs = append(refs, *f.ConsolidationAttempt)
		}
	default:
		return "", errors.New("unsupported completion stage")
	}
	if mode != "normalize" {
		run, err := stage.LoadRunManifest(ctx, store, bucket, runID)
		if err != nil {
			return "", err
		}
		providers, err := stage.LoadProviderAttempts(ctx, store, bucket, runID, []stage.ProviderAttemptIdentity{selected})
		if err != nil {
			return "", err
		}
		p := providers[0]
		if p.Manifest.RecordedBy == "orchestration" || p.Manifest.Input.RunManifestSHA256 != run.SHA256 || p.Manifest.Input.RunManifestSizeBytes != run.Size {
			return "", errors.New("completion is not linked to root's committed native attempt")
		}
		sel, err := runSelection(run.Manifest, p.Manifest.ReviewerKey(), p.Provider)
		if err != nil {
			return "", err
		}
		if p.Manifest.Model != sel.Model || p.Manifest.Reasoning != sel.Reasoning || p.Manifest.ReviewIntensity != sel.ReviewIntensity {
			return "", errors.New("completion model differs from frozen selection")
		}
		refs = append(refs, manifests.ObjectIdentity{Path: "run-manifest.json", SizeBytes: run.Size, SHA256: run.SHA256}, manifests.ObjectIdentity{Path: p.ManifestPath, SizeBytes: p.ManifestSize, SHA256: p.ManifestSHA256})
		if mode == "extract" && p.Manifest.Outcome == "success" {
			e, err := stage.LoadNormalizationCompletion(ctx, store, bucket, run, p, norm)
			if err != nil {
				return "", err
			}
			refs = append(refs, manifests.ObjectIdentity{Path: e.ManifestPath, SizeBytes: e.ManifestSize, SHA256: e.ManifestSHA256})
		}
	}
	return CompletionResultDigest(refs)
}

// CompletionResultDigest hashes the ordered committed object identities.
func CompletionResultDigest(refs []manifests.ObjectIdentity) (string, error) {
	body, err := json.Marshal(refs)
	if err != nil {
		return "", err
	}
	_, sum := artifacts.HashBytes(body)
	return sum, nil
}

// Match binds canonical ECS overrides to the execution's verified schedule.
// Recovery attempt matching continues to use that schedule.
func (c Completion) Match(ctx context.Context, fixture, canary bool, input PrepareRequest, store artifacts.Store) error {
	if err := HydrateExecution(ctx, store, &input); err != nil {
		return err
	}
	var run, bucket, norm string
	var work []ProviderWork
	mode := c.mode
	switch mode {
	case "review":
		r := c.review
		if r.Fixture != fixture {
			return errors.New("completion fixture mismatch")
		}
		run, bucket = r.RunID, r.Bucket
		work = []ProviderWork{{ReviewerID: r.ReviewerKey(), Provider: r.Provider, ProviderAttemptID: r.ProviderAttemptID, ProductOutcome: r.ProductOutcome}}
	case "extract":
		r := c.normalization
		if r.Fixture != fixture {
			return errors.New("completion fixture mismatch")
		}
		run, bucket, norm = r.RunID, r.Bucket, r.ConsolidationAttemptID
		work = []ProviderWork{{ReviewerID: r.Identity().ReviewerKey(), Provider: r.Provider, ProviderAttemptID: r.ProviderAttemptID, ProductOutcome: r.ProductOutcome}}
	case "normalize":
		r := c.consolidate
		if r.Fixture != fixture {
			return errors.New("completion fixture mismatch")
		}
		run, bucket, norm, work = r.RunID, r.Bucket, r.ConsolidationAttemptID, r.Providers
		if len(work) != len(input.Providers) || r.Repository != input.Repository || r.PullNumber != input.PullNumber {
			return errors.New("completion schedule mismatch")
		}
	default:
		return errors.New("unsupported completion stage")
	}
	if run != input.RunID || bucket != input.Bucket || (norm != "" && norm != input.ConsolidationAttemptID) {
		return errors.New("completion execution identity mismatch")
	}
	for _, p := range work {
		found := false
		for _, q := range input.Providers {
			if mode != "normalize" {
				// Match the workflow's branch item selector, not the stored
				// injected outcome. Consolidation still receives the original list.
				if !fixture {
					q.ProductOutcome = ""
				} else if q.ProductOutcome == "" || (canary && input.Recovery != nil && input.Recovery.Generation > 0) {
					q.ProductOutcome = "success"
				}
			}
			// ReuseNative is scheduling policy, not part of a task request.
			p.ReviewerID, q.ReviewerID = p.ReviewerKey(), q.ReviewerKey()
			p.ReuseNative, q.ReuseNative = false, false
			if reflect.DeepEqual(p, q) {
				found = true
				break
			}
		}
		if !found {
			return errors.New("completion attempt differs from execution schedule")
		}
	}
	return nil
}
