package cloudstage

import (
	"bytes"
	"context"
	"fmt"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/deployment"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/stageprogress"
)

const StoredInputPath = "execution-input.json"

// DecodeExecutionInput validates the compact workflow schedule. Unlike a stage
// request it includes both the scheduling list and the immutable descriptor;
// stage containers receive the descriptor alone and hydrate the full settings.
func DecodeExecutionInput(raw []byte) (PrepareRequest, error) {
	var input PrepareRequest
	if err := manifests.DecodeJSON(raw, &input); err != nil {
		return input, failure.Wrap("execution input is invalid", err)
	}
	ref := input.StoredInput
	if ref != nil {
		if err := validateStoredRequest(input.RunID, input.Bucket, ref, input.Settings == nil); err != nil {
			return input, err
		}
	}
	input.StoredInput = nil
	err := validatePrepare(input)
	input.StoredInput = ref
	return input, err
}

func validateStoredRequest(run, bucket string, ref *manifests.FixedObjectIdentity, exclusive bool) error {
	if !exclusive || !artifacts.ValidID(run) || !artifacts.ValidBucket(bucket) || ref.SizeBytes < 1 || ref.SizeBytes > artifacts.MaxManifestBytes || !artifacts.ValidSHA256(ref.SHA256) {
		return failure.New("stored execution input identity is invalid")
	}
	return nil
}

func loadStoredInput(ctx context.Context, store artifacts.Store, run, bucket string, ref *manifests.FixedObjectIdentity, paths ...string) (PrepareRequest, error) {
	if err := validateStoredRequest(run, bucket, ref, true); err != nil {
		return PrepareRequest{}, err
	}
	path := StoredInputPath
	if len(paths) > 0 && paths[0] != "" {
		path = paths[0]
	}
	key, err := artifacts.RunKey(run, path)
	if err != nil {
		return PrepareRequest{}, err
	}
	var body bytes.Buffer
	if err := store.GetVerified(ctx, bucket, key, &body, ref.SizeBytes, ref.SHA256); err != nil {
		return PrepareRequest{}, failure.Wrap("stored execution input could not be verified", err)
	}
	var input PrepareRequest
	if err := manifests.DecodeJSON(body.Bytes(), &input); err != nil {
		return input, failure.Wrap("stored execution input is invalid", err)
	}
	if input.StoredInput != nil || input.RunID != run || input.Bucket != bucket {
		return input, failure.New("stored execution input belongs to another run")
	}
	if input.Deployment != nil {
		if _, err := deployment.Load(ctx, store, bucket, *input.Deployment); err != nil {
			return input, err
		}
	}
	if input.Recovery != nil {
		if input.Recovery.Generation < 1 || path != RecoveryInputPath(input.Recovery.Generation) || !artifacts.ValidSHA256(input.Recovery.OriginalInput.SHA256) {
			return input, failure.New("recovery input lineage is invalid")
		}
	} else if path != StoredInputPath {
		return input, failure.New("recovery input lacks lineage")
	}
	return input, validatePrepare(input)
}

func (r *PrepareRequest) hydrate(ctx context.Context, store artifacts.Store) error {
	if r.StoredInput == nil {
		return nil
	}
	input, err := loadStoredInput(ctx, store, r.RunID, r.Bucket, r.StoredInput, r.StoredInputPath)
	if err != nil {
		return err
	}
	if r.Repository != input.Repository || r.PullNumber != input.PullNumber || r.ConsolidationAttemptID != input.ConsolidationAttemptID || r.Automatic != input.Automatic || r.LifecycleEpoch != input.LifecycleEpoch {
		return failure.New("stored preparation identity differs from request")
	}
	if r.StageAgents != nil && *r.StageAgents != *StageAgentsFor(input.Settings) {
		return failure.New("stored stage agent routing differs from frozen settings")
	}
	input.Admission = r.Admission
	*r = input
	return nil
}

func (r *ConsolidateRequest) hydrate(ctx context.Context, store artifacts.Store) error {
	return r.hydrateProviders(ctx, store, "consolidation")
}

func (r *ConsolidateRequest) hydrateProviders(ctx context.Context, store artifacts.Store, stage string) error {
	if r.StoredInput == nil {
		return nil
	}
	input, err := loadStoredInput(ctx, store, r.RunID, r.Bucket, r.StoredInput, r.StoredInputPath)
	if err != nil {
		return err
	}
	if r.Repository != input.Repository || r.PullNumber != input.PullNumber || r.ConsolidationAttemptID != input.ConsolidationAttemptID {
		return failure.New("stored " + stage + " identity differs from request")
	}
	r.Providers, r.Recovery, r.StoredInput = input.Providers, input.Recovery, nil
	return validateConsolidate(*r)
}

func (r *PublishRequest) hydrate(ctx context.Context, store artifacts.Store) error {
	if r.StoredInput == nil {
		return nil
	}
	if err := r.validateRedrive(); err != nil {
		return err
	}
	input := r.consolidationRequest()
	if err := input.hydrateProviders(ctx, store, "publication"); err != nil {
		return err
	}
	r.Providers, r.Recovery, r.StoredInput = input.Providers, input.Recovery, nil
	return nil
}

func RecoveryInputPath(generation int64) string {
	return fmt.Sprintf("recovery/%d/execution-input.json", generation)
}

// HydrateExecution verifies the exact immutable input selected by the schedule.
func HydrateExecution(ctx context.Context, store artifacts.Store, req *PrepareRequest) error {
	return req.hydrate(ctx, store)
}

// withRecoveryGeneration attaches the recovery generation after hydration,
// and only when it came from the request's checked stored input. A Recovery
// carried inline is not checked and the stages do not use it, so it is never
// logged.
func withRecoveryGeneration(ctx context.Context, recovery *RecoveryReference, fromStoredInput bool) context.Context {
	if fromStoredInput && recovery != nil && recovery.Generation > 0 {
		if progress := stageprogress.From(ctx); progress != nil {
			progress.Generation.Store(recovery.Generation)
		}
		return logctx.With(ctx, logctx.Generation, recovery.Generation)
	}
	return ctx
}
