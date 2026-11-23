package cloudstage

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

const admissionPath = "admission.json"

// admissionDeadlineReserve ends admission work this long before the Lambda
// deadline, so a stalled dependency (SSM, GitHub, DynamoDB, S3) still ends in
// an admission_decision record naming the operation instead of a Lambda
// timeout with no record. The launch reconciler reserves the same margin.
const admissionDeadlineReserve = 5 * time.Second

// AdmissionHandoff is immutable, run-bound, and consumed by preparation only
// after its byte identity has been verified. Coverage stays outside SFN payloads.
type AdmissionHandoff struct {
	Schema       string                   `json:"schema_version"`
	InputSHA256  string                   `json:"input_sha256"`
	RepositoryID int64                    `json:"repository_id"`
	Admission    reviewprogress.Admission `json:"admission"`
}

type AdmissionResult struct {
	Decision string                        `json:"decision"`
	Handoff  manifests.FixedObjectIdentity `json:"handoff"`
}

// AdmissionFailure gives the Lambda a stable operation-specific error name
// while retaining the original cause for local classification and diagnostics.
// Error never copies an unauthored dependency message into execution history.
type AdmissionFailure struct {
	Reason string
	Cause  error
}

func (e *AdmissionFailure) Error() string    { return reviewer.FailureMessage(e.Cause) }
func (e *AdmissionFailure) Unwrap() error    { return e.Cause }
func (e *AdmissionFailure) AuthoredFailure() {}

func admissionInputHash(req PrepareRequest) string {
	req.Admission = nil
	raw, _ := json.Marshal(req)
	_, sum := artifacts.HashBytes(raw)
	return sum
}

// Admit runs in Lambda for both webhook and manual live workflow starts.
func Admit(ctx context.Context, raw []byte, host Host) (result AdmissionResult, retErr error) {
	started := time.Now()
	validatedRunID := StageRunID(raw)
	ctx = telemetry.Local(ctx, "admission", validatedRunID)
	ctx = logctx.With(ctx, logctx.RunID, validatedRunID)
	if deadline, ok := ctx.Deadline(); ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadlineCause(ctx, deadline.Add(-admissionDeadlineReserve), errStageDeadline)
		defer cancel()
	}
	operation := "decode_input"
	phase := telemetry.Start(ctx, operation)
	step := func(name string) {
		phase(nil)
		operation = name
		phase = telemetry.Start(ctx, operation)
	}
	var identity prepare.PullIdentity
	var a reviewprogress.Admission
	req, err := DecodeExecutionInput(raw)
	if err != nil {
		// DecodeExecutionInput may return partially decoded, unvalidated JSON.
		req = PrepareRequest{RunID: validatedRunID}
	}
	defer func() {
		// Work ended by admission's own deadline is named, not reported as an
		// opaque context error; the record's operation names the stalled step.
		stageDeadline := retErr != nil && errors.Is(context.Cause(ctx), errStageDeadline)
		if stageDeadline {
			retErr = failure.Wrap("admission did not finish before its deadline", retErr)
		}
		phase(retErr)
		decision := result.Decision
		if retErr != nil {
			decision = "failed"
		}
		level := slog.LevelInfo
		if retErr != nil {
			level = slog.LevelError
		}
		attrs := []any{"run_id", req.RunID, "repository", req.Repository, "repository_id", identity.RepositoryID, "pull_number", req.PullNumber, "automatic", req.Automatic, "decision", decision, "operation", operation, "resolved_head", identity.Head, "resolved_base", identity.Base, "admitted_head", a.Head, "admitted_base", a.Base, "ordinal", a.Ordinal, "followups", a.Followups, "duration_ms", time.Since(started).Milliseconds()}
		if result.Handoff.SHA256 != "" {
			attrs = append(attrs, "handoff_sha256", result.Handoff.SHA256, "handoff_bytes", result.Handoff.SizeBytes)
		}
		if retErr != nil {
			attrs = append(attrs, "reason", operation+"_failed", "detail", reviewer.FailureMessage(retErr), "error_type", fmt.Sprintf("%T", retErr), "error_types", artifacts.CauseTypes(retErr),
				"deadline_exceeded", errors.Is(retErr, context.DeadlineExceeded), "cancelled", errors.Is(retErr, context.Canceled))
			if stageDeadline {
				attrs = append(attrs, "deadline", "stage_deadline")
			}
			if detail, ok := artifacts.ServiceMessage(retErr); ok {
				attrs = append(attrs, "service_failure", detail)
			}
			var request *githubcli.RequestError
			if errors.As(retErr, &request) {
				attrs = append(attrs, "github_failure", request.Error())
			}
		}
		slog.Log(ctx, level, "admission_decision", attrs...)
		if retErr != nil {
			retErr = &AdmissionFailure{Reason: operation + "_failed", Cause: retErr}
		}
	}()
	if err != nil {
		return result, err
	}
	host = host.defaults()
	step("load_store")
	store, err := host.loadStore(ctx)
	if err != nil {
		return result, err
	}
	logctx.Phase(ctx, "hydrate_pinned_input")
	step("hydrate_input")
	if err := req.hydrate(ctx, store); err != nil {
		return result, err
	}
	step("validate_repository")
	owner, name, err := prepare.ParseRepository(req.Repository)
	if err != nil {
		return result, err
	}
	logctx.Phase(ctx, "mint_github_token")
	step("mint_github_token")
	token, err := host.mintToken(ctx, owner, name, false)
	if err != nil {
		return result, err
	}
	resolve := host.ResolveIdentity
	if resolve == nil {
		resolve = func(ctx context.Context, token, repository string, number int) (prepare.PullIdentity, error) {
			return prepare.ResolveIdentity(ctx, nil, "", token, repository, number)
		}
	}
	step("resolve_pull_request")
	identity, err = resolve(ctx, token, req.Repository, req.PullNumber)
	if err != nil {
		return result, err
	}
	step("validate_settings")
	if req.Settings != nil && req.Settings.RepositoryID != 0 && req.Settings.RepositoryID != identity.RepositoryID {
		return result, failure.New("admission repository differs from settings")
	}
	settings := reviewsettings.Defaults()
	if req.Settings != nil {
		settings = req.Settings.Settings
	}
	step("load_progress")
	progress, err := host.loadProgress(ctx)
	if err != nil {
		return result, err
	}
	compare := host.CompareChanges
	if compare == nil {
		compare = func(ctx context.Context, token, repository, previous, head string) (bool, error) {
			return prepare.NoChanges(ctx, nil, "", token, repository, previous, head)
		}
	}
	logctx.Phase(ctx, "claim_admission")
	step("claim_admission")
	a, err = progress.Admit(ctx, reviewprogress.Request{LifecycleEpoch: req.LifecycleEpoch, RepositoryID: identity.RepositoryID, PullNumber: req.PullNumber, RunID: req.RunID, Head: identity.Head, Base: identity.Base, Automatic: req.Automatic, Limit: settings.FollowupLimit(), NoChanges: func(ctx context.Context, previous, head string) (bool, error) {
		return compare(ctx, token, req.Repository, previous, head)
	}})
	result.Decision = "accepted"
	switch {
	case errors.Is(err, reviewprogress.ErrDuplicate):
		result.Decision = "duplicate_head"
	case errors.Is(err, reviewprogress.ErrLimit):
		result.Decision = "review_limit_reached"
	case errors.Is(err, reviewprogress.ErrNoChanges):
		result.Decision = "no_changes"
	case err != nil:
		return result, err
	}
	step("validate_handoff")
	handoff := AdmissionHandoff{Schema: "admission.v1", InputSHA256: admissionInputHash(req), RepositoryID: identity.RepositoryID, Admission: a}
	if err := validateHandoff(handoff, req, false); err != nil {
		return result, err
	}
	if (result.Decision == "accepted" && (a.Rejection != "" || a.Ordinal < 1)) || (result.Decision != "accepted" && a.Rejection != result.Decision) {
		return result, failure.New("stored admission decision is inconsistent")
	}
	logctx.Phase(ctx, "commit_admission_handoff")
	step("write_reporting_head")
	if err := writeReportingHead(ctx, store, req.Bucket, req.RunID, a.Head); err != nil {
		return result, err
	}
	step("encode_handoff")
	body, err := json.Marshal(handoff)
	if err != nil {
		return result, failure.Wrap("admission handoff could not be encoded", err)
	}
	size, sum := artifacts.HashBytes(body)
	if size > artifacts.MaxManifestBytes {
		return result, failure.New("admission handoff exceeds artifact limit")
	}
	key := artifacts.RunPrefix(req.RunID) + "/" + admissionPath
	step("write_handoff")
	err = store.PutImmutable(ctx, req.Bucket, key, bytes.NewReader(body), size, sum, "application/json")
	if errors.Is(err, artifacts.ErrAlreadyExists) || errors.Is(err, artifacts.ErrConditionalConflict) {
		phase(err)
		operation = "verify_existing_handoff"
		phase = telemetry.Start(ctx, operation)
		var existing bytes.Buffer
		if err = store.GetVerified(ctx, req.Bucket, key, &existing, size, sum); err != nil {
			return result, existingObjectFailure("existing admission handoff", err)
		}
	}
	if err != nil {
		return result, err
	}
	result.Handoff = manifests.FixedObjectIdentity{SizeBytes: size, SHA256: sum}
	// Reporting reads this policy artifact. Duplicate and unchanged heads stay
	// silent; a capped head gets a skipped Check naming the shared checkpoint
	// this decision saw, which is the reporter's only source for it.
	if result.Decision != "accepted" {
		step("write_policy_result")
		body = []byte(fmt.Sprintf(`{"duplicate_head":%t,"review_limit_reached":%t}`, result.Decision == "duplicate_head", result.Decision == "review_limit_reached"))
		if result.Decision == "no_changes" {
			body = []byte(`{"duplicate_head":false,"review_limit_reached":false,"no_changes":true}`)
		}
		if result.Decision == "review_limit_reached" {
			body, err = json.Marshal(struct {
				Duplicate  bool                       `json:"duplicate_head"`
				Limit      bool                       `json:"review_limit_reached"`
				Checkpoint *reviewprogress.Checkpoint `json:"checkpoint"`
			}{Limit: true, Checkpoint: a.Checkpoint})
			if err != nil {
				return result, failure.Wrap("admission policy result could not be encoded", err)
			}
		}
		size, sum = artifacts.HashBytes(body)
		key = artifacts.RunPrefix(req.RunID) + "/preparation.json"
		err = store.PutImmutable(ctx, req.Bucket, key, bytes.NewReader(body), size, sum, "application/json")
		if errors.Is(err, artifacts.ErrAlreadyExists) || errors.Is(err, artifacts.ErrConditionalConflict) {
			phase(err)
			operation = "verify_existing_policy_result"
			phase = telemetry.Start(ctx, operation)
			var existing bytes.Buffer
			if err = store.GetVerified(ctx, req.Bucket, key, &existing, size, sum); err != nil {
				return result, existingObjectFailure("existing policy result", err)
			}
		}
		if err != nil {
			return result, err
		}
	}
	step("complete")
	return result, nil
}

// existingObjectFailure reports why a retained object could not be reused
// after a conditional write conflict: its bytes differ from this decision
// (ErrIntegrity), or it could not be read.
func existingObjectFailure(what string, err error) error {
	if errors.Is(err, artifacts.ErrIntegrity) {
		return failure.Wrap(what+" differs from this decision", err)
	}
	return failure.Wrap(what+" could not be verified", err)
}

func validateHandoff(h AdmissionHandoff, req PrepareRequest, accepted bool) error {
	a := h.Admission
	if h.Schema != "admission.v1" || h.InputSHA256 != admissionInputHash(req) || h.RepositoryID < 1 || a.RunID != req.RunID || a.Automatic != req.Automatic || a.Followups < 0 || !validCommit(a.Head) || !validCommit(a.Base) || a.Head == a.Base || (accepted && (a.Rejection != "" || a.Ordinal < 1)) {
		return failure.New("admission handoff does not match preparation")
	}
	return nil
}

func validCommit(value string) bool {
	if len(value) != 40 {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func loadAdmission(ctx context.Context, store artifacts.Store, req PrepareRequest) (AdmissionHandoff, error) {
	var h AdmissionHandoff
	ref := req.Admission
	if ref == nil || ref.SizeBytes < 1 || ref.SizeBytes > artifacts.MaxManifestBytes || !artifacts.ValidSHA256(ref.SHA256) {
		return h, failure.New("verified admission handoff is required")
	}
	var body bytes.Buffer
	if err := store.GetVerified(ctx, req.Bucket, artifacts.RunPrefix(req.RunID)+"/"+admissionPath, &body, ref.SizeBytes, ref.SHA256); err != nil {
		if errors.Is(err, artifacts.ErrIntegrity) {
			return h, failure.Wrap("admission handoff failed integrity verification", err)
		}
		return h, failure.Wrap("admission handoff could not be verified", err)
	}
	if err := manifests.DecodeJSON(body.Bytes(), &h); err != nil {
		return h, failure.Wrap("admission handoff is invalid", err)
	}
	return h, validateHandoff(h, req, true)
}
