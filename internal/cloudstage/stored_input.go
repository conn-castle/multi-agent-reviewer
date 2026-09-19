package cloudstage

import (
	"bytes"
	"context"
	"fmt"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/deployment"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
)

const StoredInputPath = "execution-input.json"

// DecodeExecutionInput validates the compact workflow schedule. Unlike a stage
// request it includes both the scheduling list and the immutable descriptor;
// stage containers receive the descriptor alone and hydrate the full settings.
func DecodeExecutionInput(raw []byte) (PrepareRequest, error) {
	var input PrepareRequest
	if err := manifests.DecodeJSON(raw, &input); err != nil {
		return input, err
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
		return fmt.Errorf("stored execution input identity is invalid")
	}
	return nil
}

func loadStoredInput(ctx context.Context, store artifacts.Store, run, bucket string, ref *manifests.FixedObjectIdentity) (PrepareRequest, error) {
	if err := validateStoredRequest(run, bucket, ref, true); err != nil {
		return PrepareRequest{}, err
	}
	key, _ := artifacts.RunKey(run, StoredInputPath)
	var body bytes.Buffer
	if err := store.GetVerified(ctx, bucket, key, &body, ref.SizeBytes, ref.SHA256); err != nil {
		return PrepareRequest{}, fmt.Errorf("stored execution input could not be verified: %w", err)
	}
	var input PrepareRequest
	if err := manifests.DecodeJSON(body.Bytes(), &input); err != nil {
		return input, err
	}
	if input.StoredInput != nil || input.RunID != run || input.Bucket != bucket {
		return input, fmt.Errorf("stored execution input belongs to another run")
	}
	if input.Deployment != nil {
		if _, err := deployment.Load(ctx, store, bucket, *input.Deployment); err != nil {
			return input, err
		}
	}
	return input, validatePrepare(input)
}

func (r *PrepareRequest) hydrate(ctx context.Context, store artifacts.Store) error {
	if r.StoredInput == nil {
		return nil
	}
	input, err := loadStoredInput(ctx, store, r.RunID, r.Bucket, r.StoredInput)
	if err != nil {
		return err
	}
	if r.Repository != input.Repository || r.PullNumber != input.PullNumber || r.NormalizationAttemptID != input.NormalizationAttemptID || r.Automatic != input.Automatic {
		return fmt.Errorf("stored preparation identity differs from request")
	}
	input.Admission = r.Admission
	*r = input
	return nil
}
func (r *NormalizeRequest) hydrate(ctx context.Context, store artifacts.Store) error {
	if r.StoredInput == nil {
		return nil
	}
	input, err := loadStoredInput(ctx, store, r.RunID, r.Bucket, r.StoredInput)
	if err != nil {
		return err
	}
	if r.Repository != input.Repository || r.PullNumber != input.PullNumber || r.NormalizationAttemptID != input.NormalizationAttemptID {
		return fmt.Errorf("stored normalization identity differs from request")
	}
	r.Providers, r.StoredInput = input.Providers, nil
	return validateNormalize(*r)
}
func (r *FinalizeRequest) hydrate(ctx context.Context, store artifacts.Store) error {
	if r.StoredInput == nil {
		return nil
	}
	input, err := loadStoredInput(ctx, store, r.RunID, r.Bucket, r.StoredInput)
	if err != nil {
		return err
	}
	if r.Repository != input.Repository || r.PullNumber != input.PullNumber || r.NormalizationAttemptID != input.NormalizationAttemptID {
		return fmt.Errorf("stored finalization identity differs from request")
	}
	r.Providers, r.StoredInput = input.Providers, nil
	return validateFinalize(*r)
}
