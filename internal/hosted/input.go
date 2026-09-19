package hosted

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/deployment"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
)

const storedInputRetry = time.Second

// EncodeExecution freezes the complete configuration in S3. ECS receives only
// an immutable reference, not a growing settings document in its 8 KiB overrides.
// The workflow retains the compact scheduling list; no reviewer is truncated.
func EncodeExecution(ctx context.Context, input ExecutionInput, store artifacts.Store) ([]byte, error) {
	if store != nil {
		if input.Deployment != nil {
			if _, err := deployment.Load(ctx, store, input.Bucket, *input.Deployment); err != nil {
				return nil, err
			}
		}
		body, err := json.Marshal(input)
		if err != nil {
			return nil, err
		}
		if int64(len(body)) > artifacts.MaxManifestBytes {
			return nil, fmt.Errorf("execution configuration exceeds immutable manifest storage limit")
		}
		key, err := artifacts.RunKey(input.RunID, cloudstage.StoredInputPath)
		if err != nil {
			return nil, err
		}
		size, sum := artifacts.HashBytes(body)
		err = store.PutImmutable(ctx, input.Bucket, key, bytes.NewReader(body), size, sum, "application/json")
		if errors.Is(err, artifacts.ErrAlreadyExists) || errors.Is(err, artifacts.ErrConditionalConflict) {
			stored, ident, err := readStoredExecution(ctx, store, input.Bucket, key)
			if err != nil {
				return nil, err
			}
			if err := sameStoredOrigin(stored, input); err != nil {
				return nil, err
			}
			return compactExecution(stored, ident)
		}
		if err != nil {
			return nil, err
		}
		return compactExecution(input, manifests.FixedObjectIdentity{SizeBytes: size, SHA256: sum})
	}
	if input.Deployment != nil || (input.Settings != nil && input.Settings.Settings.Instances != nil) {
		return nil, fmt.Errorf("reviewer-list execution requires immutable input storage")
	}
	raw, err := json.Marshal(input)
	if len(raw)+6*len(input.Providers)+100 > 256<<10 {
		return nil, fmt.Errorf("reviewer schedule exceeds the Step Functions input payload quota; no reviewers were started")
	}
	return raw, err
}

// ReuseStoredExecution returns the compact workflow payload for an already
// stored delivery input. ok is false when the object is absent.
func ReuseStoredExecution(ctx context.Context, store artifacts.Store, want ExecutionInput) ([]byte, bool, error) {
	if store == nil {
		return nil, false, nil
	}
	key, err := artifacts.RunKey(want.RunID, cloudstage.StoredInputPath)
	if err != nil {
		return nil, false, err
	}
	// GetObject alone cannot distinguish an absent key from AccessDenied
	// without bucket-list authority. Use the existing exact-prefix probe.
	existence, ok := store.(interface {
		ExactObjectExists(context.Context, string, string) (bool, error)
	})
	if !ok {
		return nil, false, fmt.Errorf("execution storage does not support exact existence checks")
	}
	found, err := existence.ExactObjectExists(ctx, want.Bucket, key)
	if err != nil || !found {
		return nil, false, err
	}
	var buf bytes.Buffer
	size, sum, err := store.GetExact(ctx, want.Bucket, key, &buf, artifacts.MaxManifestBytes)
	if err != nil {
		return nil, false, err
	}
	var stored ExecutionInput
	if manifests.DecodeJSON(buf.Bytes(), &stored) != nil {
		return nil, false, fmt.Errorf("existing execution input is invalid")
	}
	if err := sameStoredOrigin(stored, want); err != nil {
		return nil, false, err
	}
	if stored.Deployment != nil {
		if _, err := deployment.Load(ctx, store, stored.Bucket, *stored.Deployment); err != nil {
			return nil, false, err
		}
	}
	raw, err := compactExecution(stored, manifests.FixedObjectIdentity{SizeBytes: size, SHA256: sum})
	return raw, true, err
}

func readStoredExecution(ctx context.Context, store artifacts.Store, bucket, key string) (ExecutionInput, manifests.FixedObjectIdentity, error) {
	ctx, cancel := context.WithTimeout(ctx, storedInputRetry)
	defer cancel()
	delay := 20 * time.Millisecond
	for {
		if err := ctx.Err(); err != nil {
			return ExecutionInput{}, manifests.FixedObjectIdentity{}, err
		}
		var buf bytes.Buffer
		size, sum, err := store.GetExact(ctx, bucket, key, &buf, artifacts.MaxManifestBytes)
		if err == nil {
			var stored ExecutionInput
			if manifests.DecodeJSON(buf.Bytes(), &stored) != nil {
				return ExecutionInput{}, manifests.FixedObjectIdentity{}, fmt.Errorf("existing execution input is invalid")
			}
			if stored.Deployment != nil {
				if _, err := deployment.Load(ctx, store, stored.Bucket, *stored.Deployment); err != nil {
					return ExecutionInput{}, manifests.FixedObjectIdentity{}, err
				}
			}
			return stored, manifests.FixedObjectIdentity{SizeBytes: size, SHA256: sum}, nil
		}
		if !artifacts.IsNotFound(err) {
			return ExecutionInput{}, manifests.FixedObjectIdentity{}, err
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ExecutionInput{}, manifests.FixedObjectIdentity{}, ctx.Err()
		case <-timer.C:
		}
		if delay < 200*time.Millisecond {
			delay *= 2
		}
	}
}

func sameStoredOrigin(stored, want ExecutionInput) error {
	if stored.StoredInput != nil || stored.RunID != want.RunID || stored.Repository != want.Repository || stored.PullNumber != want.PullNumber || stored.Bucket != want.Bucket || stored.Automatic != want.Automatic {
		return fmt.Errorf("existing execution input is invalid")
	}
	return nil
}

func compactExecution(input ExecutionInput, ident manifests.FixedObjectIdentity) ([]byte, error) {
	input.StoredInput = &ident
	input.Settings = nil
	input.Deployment = nil
	raw, err := json.Marshal(input)
	if len(raw)+6*len(input.Providers)+100 > 256<<10 {
		return nil, fmt.Errorf("reviewer schedule exceeds the Step Functions input payload quota; no reviewers were started")
	}
	return raw, err
}
