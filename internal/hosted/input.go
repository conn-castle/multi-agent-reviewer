package hosted

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/deployment"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewstatus"
)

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
		// Reject an over-quota schedule before writing its immutable input.
		raw, err := compactExecution(input, manifests.FixedObjectIdentity{SizeBytes: size, SHA256: sum})
		if err != nil {
			return nil, err
		}
		err = store.PutImmutable(ctx, input.Bucket, key, bytes.NewReader(body), size, sum, "application/json")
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
