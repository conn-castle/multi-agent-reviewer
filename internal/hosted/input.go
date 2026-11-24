package hosted

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/deployment"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewstatus"
)

const storedInputRetry = time.Second

// workflowStateQuota is the Step Functions payload limit for execution input
// and for every state the workflow later holds.
const workflowStateQuota = 256 << 10

// workflowStateAllowance bounds the fields the review workflow merges beside
// provider_results: admission_result, admission and review_result, with keys.
const workflowStateAllowance = 1024

// maxBranchErrorName is the longest Step Functions error name the join accepts
// in extraction_report_error or unreconciled_error.
const maxBranchErrorName = 128

// EncodeExecution freezes the complete configuration in S3. ECS receives only
// an immutable reference, not a growing settings document in its 8 KiB overrides.
// The workflow retains the compact scheduling list; no reviewer is truncated.
func EncodeExecution(ctx context.Context, input ExecutionInput, store artifacts.Store) ([]byte, error) {
	if err := validateRoster(input); err != nil {
		return nil, err
	}
	if store != nil {
		if input.Deployment != nil {
			if _, err := deployment.Load(ctx, store, input.Bucket, *input.Deployment); err != nil {
				return nil, err
			}
		}
		body, err := json.Marshal(input)
		if err != nil {
			return nil, failure.Wrap("execution input could not be encoded", err)
		}
		if int64(len(body)) > artifacts.MaxManifestBytes {
			return nil, failure.New("execution configuration exceeds immutable manifest storage limit")
		}
		key, err := artifacts.RunKey(input.RunID, cloudstage.StoredInputPath)
		if err != nil {
			return nil, failure.Wrap("execution input run identity is invalid", err)
		}
		size, sum := artifacts.HashBytes(body)
		// Reject an over-quota schedule before freezing it, so a redelivery
		// after the roster shrinks is not bound to the rejected input.
		raw, err := compactExecution(input, manifests.FixedObjectIdentity{SizeBytes: size, SHA256: sum})
		if err != nil {
			return nil, err
		}
		err = store.PutImmutable(ctx, input.Bucket, key, bytes.NewReader(body), size, sum, "application/json")
		if errors.Is(err, artifacts.ErrAlreadyExists) || errors.Is(err, artifacts.ErrConditionalConflict) {
			stored, ident, err := readStoredExecution(ctx, store, input.Bucket, key)
			if err != nil {
				return nil, err
			}
			return reuseStored(ctx, store, stored, input, ident)
		}
		if err != nil {
			return nil, failure.Wrap("execution input could not be stored", err)
		}
		return raw, nil
	}
	if input.Deployment != nil || (input.Settings != nil && input.Settings.Settings.Instances != nil) {
		return nil, failure.New("reviewer-list execution requires immutable input storage")
	}
	return workflowPayload(input)
}

// ReuseStoredExecution returns the compact workflow payload for an already
// stored delivery input. ok is false when the object is absent.
func ReuseStoredExecution(ctx context.Context, store artifacts.Store, want ExecutionInput) ([]byte, bool, error) {
	if store == nil {
		return nil, false, nil
	}
	key, err := artifacts.RunKey(want.RunID, cloudstage.StoredInputPath)
	if err != nil {
		return nil, false, failure.Wrap("execution input run identity is invalid", err)
	}
	// GetObject alone cannot distinguish an absent key from AccessDenied
	// without bucket-list authority. Require the exact-prefix probe.
	if _, ok := store.(exactExistence); !ok {
		return nil, false, failure.New("execution storage does not support exact existence checks")
	}
	stored, ident, absent, err := readStoredOnce(ctx, store, want.Bucket, key)
	if err != nil || absent {
		return nil, false, err
	}
	raw, err := reuseStored(ctx, store, stored, want, ident)
	return raw, true, err
}

type exactExistence interface {
	ExactObjectExists(context.Context, string, string) (bool, error)
}

// readStoredExecution waits briefly for a concurrent writer's input.
func readStoredExecution(ctx context.Context, store artifacts.Store, bucket, key string) (ExecutionInput, manifests.FixedObjectIdentity, error) {
	ctx, cancel := context.WithTimeout(ctx, storedInputRetry)
	defer cancel()
	delay := 20 * time.Millisecond
	for {
		if err := ctx.Err(); err != nil {
			return ExecutionInput{}, manifests.FixedObjectIdentity{}, failure.Wrap("existing execution input did not become readable", err)
		}
		stored, ident, absent, err := readStoredOnce(ctx, store, bucket, key)
		if !absent {
			return stored, ident, err
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ExecutionInput{}, manifests.FixedObjectIdentity{}, failure.Wrap("existing execution input did not become readable", ctx.Err())
		case <-timer.C:
		}
		if delay < 200*time.Millisecond {
			delay *= 2
		}
	}
}

// readStoredOnce reports absent only on authoritative evidence: the exact-key
// probe where the store has one (with ListBucket scoped to a prefix, S3
// answers GetObject for an absent key with 403, not 404), otherwise a 404.
func readStoredOnce(ctx context.Context, store artifacts.Store, bucket, key string) (ExecutionInput, manifests.FixedObjectIdentity, bool, error) {
	if existence, ok := store.(exactExistence); ok {
		found, err := existence.ExactObjectExists(ctx, bucket, key)
		if err != nil {
			return ExecutionInput{}, manifests.FixedObjectIdentity{}, false, failure.Wrap("existing execution input could not be checked", err)
		}
		if !found {
			return ExecutionInput{}, manifests.FixedObjectIdentity{}, true, nil
		}
	}
	var buf bytes.Buffer
	size, sum, err := store.GetExact(ctx, bucket, key, &buf, artifacts.MaxManifestBytes)
	if artifacts.IsNotFound(err) {
		return ExecutionInput{}, manifests.FixedObjectIdentity{}, true, nil
	}
	if err != nil {
		return ExecutionInput{}, manifests.FixedObjectIdentity{}, false, failure.Wrap("existing execution input could not be read", err)
	}
	var stored ExecutionInput
	if manifests.DecodeJSON(buf.Bytes(), &stored) != nil {
		return ExecutionInput{}, manifests.FixedObjectIdentity{}, false, failure.New("existing execution input could not be decoded")
	}
	return stored, manifests.FixedObjectIdentity{SizeBytes: size, SHA256: sum}, false, nil
}

// reuseStored admits a stored input only for this delivery and only while its
// deployment snapshot is still loadable.
func reuseStored(ctx context.Context, store artifacts.Store, stored, want ExecutionInput, ident manifests.FixedObjectIdentity) ([]byte, error) {
	if stored.StoredInput != nil {
		return nil, failure.New("existing execution input nests a stored input reference")
	}
	if stored.RunID != want.RunID || stored.Repository != want.Repository || stored.PullNumber != want.PullNumber || stored.Bucket != want.Bucket || stored.Automatic != want.Automatic {
		return nil, failure.New("existing execution input does not match this delivery")
	}
	// An input stored before the roster limit is refused like a new one.
	if err := validateRoster(stored); err != nil {
		return nil, err
	}
	if stored.Deployment != nil {
		if _, err := deployment.Load(ctx, store, stored.Bucket, *stored.Deployment); err != nil {
			return nil, err
		}
	}
	return compactExecution(stored, ident)
}

// validateRoster refuses settings that enable more reviewers than
// reviewsettings.MaxEnabledReviewers before anything is stored or started, so
// the workflow Map always runs every reviewer in one wave. The error matches
// reviewsettings.ErrTooManyReviewers and names the count and the limit.
func validateRoster(input ExecutionInput) error {
	if input.Settings == nil {
		return nil
	}
	return input.Settings.Settings.ValidateRoster()
}

func compactExecution(input ExecutionInput, ident manifests.FixedObjectIdentity) ([]byte, error) {
	input.StoredInput = &ident
	input.StageAgents = cloudstage.StageAgentsFor(input.Settings)
	input.Settings = nil
	input.Deployment = nil
	return workflowPayload(input)
}

// workflowPayload admits a schedule only if the largest state the workflow
// can reach still fits: the Map merges one typed result per provider into
// this input, and the join runs only after every reviewer has finished.
func workflowPayload(input ExecutionInput) ([]byte, error) {
	if input.StageAgents == nil {
		input.StageAgents = cloudstage.StageAgentsFor(input.Settings)
	}
	raw, err := json.Marshal(input)
	if err != nil {
		return nil, failure.Wrap("execution input could not be encoded", err)
	}
	if workflowStateBytes(len(raw), input.Providers) > workflowStateQuota {
		return nil, failure.New("reviewer schedule exceeds the Step Functions input payload quota; no reviewers were started")
	}
	return raw, nil
}

func workflowStateBytes(inputBytes int, providers []cloudstage.ProviderWork) int {
	total := inputBytes + len(`,"provider_results":[]`) + workflowStateAllowance
	for _, p := range providers {
		total += branchResultBytes(p) + len(",")
	}
	return total
}

// branchResultBytes bounds one Map iteration's typed result (the reporting
// BranchResult) for this provider, with every optional field at its maximum.
func branchResultBytes(p cloudstage.ProviderWork) int {
	name := strings.Repeat("x", maxBranchErrorName)
	body, _ := json.Marshal(reviewstatus.BranchResult{
		ReviewerID:        p.ReviewerKey(),
		Provider:          p.Provider,
		ProviderAttemptID: p.ProviderAttemptID,
		Reconciliation:    "unreconciled",
		Normalization:     manifests.NormalizationSkippedNativeFailure,
		ReportError:       name,
		UnreconciledError: name,
	})
	return len(body)
}
