package cloudstage

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
)

const AdmissionPath = "admission.json"
const AdmissionSchema = "admission.v2"
const LicenseBlockSchema = "license-block.v1"
const LicenseStatusPath = "license-status.json"
const LicenseStatusSchema = "license-status.v1"

// LicenseBlockPath returns the run-relative artifact path for a pre-agent
// licensing block on generation.
func LicenseBlockPath(generation int64) string {
	return fmt.Sprintf("license-block/%d.json", generation)
}

// LicenseCheckRequest carries the locally verified PR author identity for
// pre-agent licensing and trial evaluation.
type LicenseCheckRequest struct {
	AuthorID        int64
	AuthorType      string
	AuthorLogin     string
	AllowTrialStart bool
}

// LicenseCheckResult carries the safe licensing evaluation outcome.
type LicenseCheckResult struct {
	Allowed         bool
	Reason          string
	ErrorCode       string
	Use             string
	Status          string
	PaymentWarning  bool
	UsedOutageGrace bool
	TrialStarted    bool
	TrialEndsAt     string
	PaidThrough     string
	RecoveryEndsAt  string
}

// LicenseBlock is the safe non-secret S3 artifact written when PreAgentLicense
// blocks a run before agent work.
type LicenseBlock struct {
	SchemaVersion  string `json:"schema_version"`
	RunID          string `json:"run_id"`
	Generation     int64  `json:"generation"`
	Reason         string `json:"reason"`
	ErrorCode      string `json:"error_code,omitempty"`
	Use            string `json:"use,omitempty"`
	Status         string `json:"status,omitempty"`
	AuthorID       int64  `json:"author_id,omitempty"`
	AuthorLogin    string `json:"author_login,omitempty"`
	TrialEndsAt    string `json:"trial_ends_at,omitempty"`
	PaidThrough    string `json:"paid_through,omitempty"`
	RecoveryEndsAt string `json:"recovery_ends_at,omitempty"`
	RecordedAt     string `json:"recorded_at"`
}

// LicenseStatus is the safe non-secret S3 marker persisted when an allowed run
// is in payment_recovery (and updated if a later generation recovers).
type LicenseStatus struct {
	SchemaVersion  string `json:"schema_version"`
	RunID          string `json:"run_id"`
	Generation     int64  `json:"generation"`
	Status         string `json:"status"`
	RecoveryEndsAt string `json:"recovery_ends_at,omitempty"`
	RecordedAt     string `json:"recorded_at"`
}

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
	Author       *prepare.PullAuthor      `json:"author,omitempty"`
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
	validatedRunID := StageRunID(raw)
	ctx = logctx.With(ctx, logctx.RunID, validatedRunID)
	if deadline, ok := ctx.Deadline(); ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadlineCause(ctx, deadline.Add(-admissionDeadlineReserve), errStageDeadline)
		defer cancel()
	}
	operation := "decode_input"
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
		if retErr == nil {
			return
		}
		attrs := []any{"run_id", req.RunID, "repository", req.Repository, "repository_id", identity.RepositoryID, "pull_number", req.PullNumber, "automatic", req.Automatic, "decision", "failed", "operation", operation, "resolved_head", identity.Head, "resolved_base", identity.Base, "admitted_head", a.Head, "admitted_base", a.Base, "ordinal", a.Ordinal, "followups", a.Followups}
		if result.Handoff.SHA256 != "" {
			attrs = append(attrs, "handoff_sha256", result.Handoff.SHA256, "handoff_bytes", result.Handoff.SizeBytes)
		}
		cause := logctx.CauseOf(retErr)
		cause.Detail = reviewer.FailureMessage(retErr)
		attrs = append(attrs, "reason", operation+"_failed", "error_type", fmt.Sprintf("%T", retErr), cause.Attr(),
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
		slog.ErrorContext(ctx, "admission_decision", attrs...)
		retErr = &AdmissionFailure{Reason: operation + "_failed", Cause: retErr}
	}()
	if err != nil {
		return result, err
	}
	host = host.defaults()
	operation = "load_store"
	store, err := host.loadStore(ctx)
	if err != nil {
		return result, err
	}
	logctx.Phase(ctx, "hydrate_pinned_input")
	operation = "hydrate_input"
	if err := req.hydrate(ctx, store); err != nil {
		return result, err
	}
	operation = "validate_repository"
	owner, name, err := prepare.ParseRepository(req.Repository)
	if err != nil {
		return result, err
	}
	logctx.Phase(ctx, "mint_github_token")
	operation = "mint_github_token"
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
	logctx.Phase(ctx, "resolve_pull_request")
	operation = "resolve_pull_request"
	identity, err = resolve(ctx, token, req.Repository, req.PullNumber)
	if err != nil {
		return result, err
	}
	operation = "validate_settings"
	if req.Settings != nil && req.Settings.RepositoryID != 0 && req.Settings.RepositoryID != identity.RepositoryID {
		return result, failure.New("admission repository differs from settings")
	}
	settings := reviewsettings.Defaults()
	if req.Settings != nil {
		settings = req.Settings.Settings
	}
	operation = "load_progress"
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
	operation = "claim_admission"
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
	operation = "validate_handoff"
	handoff := AdmissionHandoff{Schema: AdmissionSchema, InputSHA256: admissionInputHash(req), RepositoryID: identity.RepositoryID, Author: identity.Author, Admission: a}
	if err := validateHandoff(handoff, req, false); err != nil {
		return result, err
	}
	if (result.Decision == "accepted" && (a.Rejection != "" || a.Ordinal < 1)) || (result.Decision != "accepted" && a.Rejection != result.Decision) {
		return result, failure.New("stored admission decision is inconsistent")
	}
	logctx.Phase(ctx, "commit_admission_handoff")
	operation = "encode_handoff"
	body, err := json.Marshal(handoff)
	if err != nil {
		return result, failure.Wrap("admission handoff could not be encoded", err)
	}
	size, sum := artifacts.HashBytes(body)
	if size > artifacts.MaxManifestBytes {
		return result, failure.New("admission handoff exceeds artifact limit")
	}
	key := artifacts.RunPrefix(req.RunID) + "/" + AdmissionPath
	operation = "write_handoff"
	err = store.PutImmutable(ctx, req.Bucket, key, bytes.NewReader(body), size, sum, "application/json")
	if errors.Is(err, artifacts.ErrAlreadyExists) || errors.Is(err, artifacts.ErrConditionalConflict) {
		operation = "verify_existing_handoff"
		var existing bytes.Buffer
		if _, _, err = store.GetExact(ctx, req.Bucket, key, &existing, artifacts.MaxManifestBytes); err != nil {
			return result, existingObjectFailure("existing admission handoff", err)
		}
		if !bytes.Equal(existing.Bytes(), body) {
			return result, existingObjectFailure("existing admission handoff", artifacts.ErrIntegrity)
		}
	}
	if err != nil {
		return result, err
	}
	result.Handoff = manifests.FixedObjectIdentity{SizeBytes: size, SHA256: sum}
	operation = "complete"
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
	if h.Schema != AdmissionSchema || h.InputSHA256 != admissionInputHash(req) || h.RepositoryID < 1 || (h.Author != nil && !h.Author.Valid()) || a.RunID != req.RunID || a.Automatic != req.Automatic || a.Followups < 0 || !validCommit(a.Head) || !validCommit(a.Base) || a.Head == a.Base || (accepted && (a.Rejection != "" || a.Ordinal < 1)) {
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

// DecodeAdmissionRecord verifies the admission facts used by status and recovery.
func DecodeAdmissionRecord(raw []byte, runID string) (AdmissionHandoff, error) {
	var h AdmissionHandoff
	if err := manifests.DecodeJSON(raw, &h); err != nil {
		return h, failure.Wrap("admission record is invalid", err)
	}
	a := h.Admission
	if h.Schema != AdmissionSchema ||
		!artifacts.ValidSHA256(h.InputSHA256) || h.RepositoryID < 1 || a.RunID != runID ||
		a.Ordinal < 0 || a.Followups < 0 || !validCommit(a.Head) || !validCommit(a.Base) || a.Head == a.Base {
		return h, failure.New("admission record identity is invalid")
	}
	if h.Author != nil && !h.Author.Valid() {
		return h, failure.New("admission record author is invalid")
	}
	if a.Checkpoint != nil && (a.Checkpoint.Ordinal < 1 || !validCommit(a.Checkpoint.Head) || !validCommit(a.Checkpoint.Base)) {
		return h, failure.New("admission record checkpoint is invalid")
	}
	switch a.Rejection {
	case "":
		if a.Ordinal < 1 {
			return h, failure.New("accepted admission record has no ordinal")
		}
	case "duplicate_head", "review_limit_reached", "no_changes":
	default:
		return h, failure.New("admission record decision is invalid")
	}
	return h, nil
}

func loadAdmission(ctx context.Context, store artifacts.Store, req PrepareRequest) (AdmissionHandoff, error) {
	var h AdmissionHandoff
	ref := req.Admission
	if ref == nil || ref.SizeBytes < 1 || ref.SizeBytes > artifacts.MaxManifestBytes || !artifacts.ValidSHA256(ref.SHA256) {
		return h, failure.New("verified admission handoff is required")
	}
	var body bytes.Buffer
	if err := store.GetVerified(ctx, req.Bucket, artifacts.RunPrefix(req.RunID)+"/"+AdmissionPath, &body, ref.SizeBytes, ref.SHA256); err != nil {
		if errors.Is(err, artifacts.ErrIntegrity) {
			return h, failure.Wrap("admission handoff failed integrity verification", err)
		}
		return h, failure.Wrap("admission handoff could not be verified", err)
	}
	h, err := DecodeAdmissionRecord(body.Bytes(), req.RunID)
	if err != nil {
		return h, err
	}
	return h, validateHandoff(h, req, true)
}

// DecodeLicenseBlock verifies a safe pre-agent licensing block record.
func DecodeLicenseBlock(raw []byte, runID string, generation int64) (LicenseBlock, error) {
	var b LicenseBlock
	if err := manifests.DecodeJSON(raw, &b); err != nil {
		return b, failure.Wrap("license block record is invalid", err)
	}
	if b.SchemaVersion != LicenseBlockSchema || !artifacts.ValidID(runID) || b.RunID != runID ||
		b.Generation < 0 || b.Generation != generation || b.Reason == "" || b.RecordedAt == "" {
		return b, failure.New("license block identity is invalid")
	}
	if b.AuthorID != 0 && !(prepare.PullAuthor{ID: b.AuthorID}).Valid() {
		return b, failure.New("license block author is invalid")
	}
	return b, nil
}

// DecodeLicenseStatus verifies a safe pre-agent licensing status marker.
func DecodeLicenseStatus(raw []byte, runID string) (LicenseStatus, error) {
	var s LicenseStatus
	if err := manifests.DecodeJSON(raw, &s); err != nil {
		return s, failure.Wrap("license status record is invalid", err)
	}
	if s.SchemaVersion != LicenseStatusSchema || !artifacts.ValidID(runID) || s.RunID != runID ||
		s.Generation < 0 || s.Status == "" || s.RecordedAt == "" {
		return s, failure.New("license status identity is invalid")
	}
	return s, nil
}

// AdmitPreAgent runs in ReviewAdmission ("pre_agent" mode) after Prepare and on
// RecoveryMode, enforcing the empty-diff guard, licensing eligibility, and
// commercial trial activation before agent work starts.
func AdmitPreAgent(ctx context.Context, raw []byte, host Host) (result AdmissionResult, retErr error) {
	validatedRunID := StageRunID(raw)
	ctx = logctx.With(ctx, logctx.RunID, validatedRunID)
	if deadline, ok := ctx.Deadline(); ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadlineCause(ctx, deadline.Add(-admissionDeadlineReserve), errStageDeadline)
		defer cancel()
	}
	operation := "decode_input"
	var gen int64
	req, err := DecodeExecutionInput(raw)
	if err != nil {
		req = PrepareRequest{RunID: validatedRunID}
	}
	defer func() {
		stageDeadline := retErr != nil && errors.Is(context.Cause(ctx), errStageDeadline)
		if stageDeadline {
			retErr = failure.Wrap("pre-agent admission did not finish before its deadline", retErr)
		}
		if retErr == nil {
			return
		}
		attrs := []any{"mode", "pre_agent", "run_id", req.RunID, "generation", gen, "repository", req.Repository, "pull_number", req.PullNumber, "automatic", req.Automatic, "decision", "failed", "operation", operation}
		cause := logctx.CauseOf(retErr)
		cause.Detail = reviewer.FailureMessage(retErr)
		attrs = append(attrs, "reason", operation+"_failed", "error_type", fmt.Sprintf("%T", retErr), cause.Attr(),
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
		slog.ErrorContext(ctx, "admission_decision", attrs...)
		retErr = &AdmissionFailure{Reason: operation + "_failed", Cause: retErr}
	}()
	if err != nil {
		return result, err
	}
	host = host.defaults()
	operation = "load_store"
	store, err := host.loadStore(ctx)
	if err != nil {
		return result, err
	}
	logctx.Phase(ctx, "hydrate_pinned_input")
	operation = "hydrate_input"
	if err := req.hydrate(ctx, store); err != nil {
		return result, err
	}
	if req.Recovery != nil {
		gen = req.Recovery.Generation
	}
	ctx = logctx.With(ctx, logctx.Generation, gen)

	logctx.Phase(ctx, "load_prepared_run")
	operation = "load_prepared_run"
	run, err := stage.LoadPreparedRun(ctx, store, req.Bucket, req.RunID)
	if err != nil {
		return result, err
	}
	repo := run.Manifest.Repository
	if run.Manifest.PullRequest != req.PullNumber || !strings.EqualFold(repo.Owner+"/"+repo.Name, req.Repository) ||
		(req.Settings != nil && req.Settings.RepositoryID != 0 && req.Settings.RepositoryID != repo.ID) {
		return result, failure.New("prepared run does not match pre-agent request")
	}

	updateAllowance := func(release bool) error {
		// Legacy recovery snapshots predating admission never consumed an
		// automatic slot. Only generation 0 can release a slot; recoveries
		// (gen > 0) are only eligible after a succeeded gen-0 execution that
		// either already released before blocking or ran reviewers.
		if !req.Automatic || run.Manifest.Admission == nil || (release && gen != 0) {
			return nil
		}
		operation = "load_progress"
		progress, err := host.loadProgress(ctx)
		if err != nil {
			return err
		}
		var update func(context.Context, int64, int, string) error
		switch {
		case release:
			operation = "release_allowance"
			update = progress.ReleaseAllowance
		case gen == 0:
			operation = "lock_allowance"
			update = progress.LockAllowance
		default:
			operation = "reclaim_allowance"
			update = progress.ReclaimAllowance
		}
		logctx.Phase(ctx, operation)
		return update(ctx, repo.ID, req.PullNumber, req.RunID)
	}

	// Empty-diff guard: never activate a trial or block on licensing when there are no diff changes.
	if !run.HasChanges() {
		if err := updateAllowance(true); err != nil {
			return result, err
		}
		return AdmissionResult{Decision: "no_changes"}, nil
	}

	block := func(eval LicenseCheckResult, author *prepare.PullAuthor) (AdmissionResult, error) {
		if err := updateAllowance(true); err != nil {
			return result, err
		}
		operation = "write_license_block"
		if err := writeLicenseBlock(ctx, store, host.Now(), req.Bucket, req.RunID, gen, eval, author); err != nil {
			return result, err
		}
		return AdmissionResult{Decision: "license_blocked"}, nil
	}

	operation = "resolve_author"
	author, err := preAgentAuthor(ctx, store, host, req, run.Manifest)
	if err != nil {
		return result, err
	}
	if author == nil || !author.Valid() {
		return block(LicenseCheckResult{Reason: "author_unavailable"}, nil)
	}

	if host.EvaluateLicense == nil {
		return result, failure.New("pre-agent licensing evaluator is not configured")
	}
	logctx.Phase(ctx, "evaluate_license")
	operation = "evaluate_license"
	eval, err := host.EvaluateLicense(ctx, LicenseCheckRequest{
		AuthorID:        author.ID,
		AuthorType:      author.Type,
		AuthorLogin:     author.Login,
		AllowTrialStart: true,
	})
	if err != nil {
		return result, err
	}
	if !eval.Allowed {
		return block(eval, author)
	}
	if err := updateAllowance(false); err != nil {
		return result, err
	}
	operation = "sync_license_status"
	if err := syncLicenseStatus(ctx, store, host.Now(), req.Bucket, req.RunID, gen, eval); err != nil {
		return result, err
	}
	return AdmissionResult{Decision: "allowed"}, nil
}

func preAgentAuthor(ctx context.Context, store artifacts.Store, host Host, req PrepareRequest, manifest prepare.Manifest) (*prepare.PullAuthor, error) {
	if req.Recovery == nil {
		h, err := loadAdmission(ctx, store, req)
		if err != nil {
			return nil, err
		}
		if h.Author != nil && h.Author.Valid() {
			return h.Author, nil
		}
	} else {
		key, err := artifacts.RunKey(req.RunID, AdmissionPath)
		if err != nil {
			return nil, err
		}
		found, probed, err := artifacts.ProbeExists(ctx, store, req.Bucket, key)
		if err != nil {
			return nil, err
		}
		if !probed || found {
			var body bytes.Buffer
			_, _, err := store.GetExact(ctx, req.Bucket, key, &body, artifacts.MaxManifestBytes)
			if err != nil {
				if probed || !artifacts.IsNotFound(err) {
					return nil, err
				}
			} else {
				h, err := DecodeAdmissionRecord(body.Bytes(), req.RunID)
				if err != nil {
					return nil, err
				}
				if h.Admission.Rejection != "" || h.RepositoryID != manifest.Repository.ID ||
					h.Admission.Head != manifest.HeadCommit || h.Admission.Base != manifest.BaseCommit ||
					h.Admission.Automatic != req.Automatic {
					return nil, failure.New("admission handoff does not match recovery run")
				}
				if h.Author != nil && h.Author.Valid() {
					return h.Author, nil
				}
			}
		}
	}

	owner, name, err := prepare.ParseRepository(req.Repository)
	if err != nil {
		return nil, err
	}
	token, err := host.mintToken(ctx, owner, name, false)
	if err != nil {
		return nil, err
	}
	resolve := host.ResolveIdentity
	if resolve == nil {
		resolve = func(ctx context.Context, token, repository string, number int) (prepare.PullIdentity, error) {
			return prepare.ResolveIdentity(ctx, nil, "", token, repository, number)
		}
	}
	identity, err := resolve(ctx, token, req.Repository, req.PullNumber)
	if err != nil {
		return nil, err
	}
	if identity.RepositoryID != manifest.Repository.ID {
		return nil, failure.New("pull request repository differs from prepared run")
	}
	return identity.Author, nil
}

func writeLicenseBlock(ctx context.Context, store artifacts.Store, now time.Time, bucket, runID string, gen int64, eval LicenseCheckResult, author *prepare.PullAuthor) error {
	reason := eval.Reason
	if reason == "" {
		reason = "licensing_unavailable"
	}
	block := LicenseBlock{
		SchemaVersion:  LicenseBlockSchema,
		RunID:          runID,
		Generation:     gen,
		Reason:         reason,
		ErrorCode:      eval.ErrorCode,
		Use:            eval.Use,
		Status:         eval.Status,
		TrialEndsAt:    eval.TrialEndsAt,
		PaidThrough:    eval.PaidThrough,
		RecoveryEndsAt: eval.RecoveryEndsAt,
		RecordedAt:     now.UTC().Format(time.RFC3339),
	}
	if author != nil {
		block.AuthorID = author.ID
		block.AuthorLogin = author.Login
	}
	body, err := json.Marshal(block)
	if err != nil {
		return failure.Wrap("license block record could not be encoded", err)
	}
	size, sum := artifacts.HashBytes(body)
	if size > artifacts.MaxManifestBytes {
		return failure.New("license block record exceeds artifact limit")
	}
	key, err := artifacts.RunKey(runID, LicenseBlockPath(gen))
	if err != nil {
		return err
	}
	err = store.PutImmutable(ctx, bucket, key, bytes.NewReader(body), size, sum, "application/json")
	if errors.Is(err, artifacts.ErrAlreadyExists) || errors.Is(err, artifacts.ErrConditionalConflict) {
		var existing bytes.Buffer
		if _, _, getErr := store.GetExact(ctx, bucket, key, &existing, artifacts.MaxManifestBytes); getErr != nil {
			return existingObjectFailure("existing license block record", getErr)
		}
		if _, decErr := DecodeLicenseBlock(existing.Bytes(), runID, gen); decErr != nil {
			return existingObjectFailure("existing license block record", artifacts.ErrIntegrity)
		}
		return nil
	}
	return err
}

func syncLicenseStatus(ctx context.Context, store artifacts.Store, now time.Time, bucket, runID string, gen int64, eval LicenseCheckResult) error {
	key, err := artifacts.RunKey(runID, LicenseStatusPath)
	if err != nil {
		return err
	}
	if eval.PaymentWarning {
		status := LicenseStatus{
			SchemaVersion:  LicenseStatusSchema,
			RunID:          runID,
			Generation:     gen,
			Status:         "payment_recovery",
			RecoveryEndsAt: eval.RecoveryEndsAt,
			RecordedAt:     now.UTC().Format(time.RFC3339),
		}
		body, err := json.Marshal(status)
		if err != nil {
			return failure.Wrap("license status record could not be encoded", err)
		}
		return putLicenseStatus(ctx, store, bucket, key, body)
	}
	found, probed, err := artifacts.ProbeExists(ctx, store, bucket, key)
	if err != nil {
		return err
	}
	if probed && !found {
		return nil
	}
	if !probed {
		var existing bytes.Buffer
		if _, _, getErr := store.GetExact(ctx, bucket, key, &existing, artifacts.MaxManifestBytes); getErr != nil {
			if artifacts.IsNotFound(getErr) {
				return nil
			}
			return getErr
		}
	}
	stName := eval.Status
	if stName == "" {
		stName = "allowed"
	}
	status := LicenseStatus{
		SchemaVersion: LicenseStatusSchema,
		RunID:         runID,
		Generation:    gen,
		Status:        stName,
		RecordedAt:    now.UTC().Format(time.RFC3339),
	}
	body, err := json.Marshal(status)
	if err != nil {
		return failure.Wrap("license status record could not be encoded", err)
	}
	return putLicenseStatus(ctx, store, bucket, key, body)
}

type mutableObjectPutter interface {
	PutObject(ctx context.Context, bucket, key string, body []byte, contentType string) error
}

func putLicenseStatus(ctx context.Context, store artifacts.Store, bucket, key string, body []byte) error {
	if putter, ok := store.(mutableObjectPutter); ok {
		return putter.PutObject(ctx, bucket, key, body, "application/json")
	}
	if s3Store, ok := store.(*artifacts.S3); ok && s3Store.Client != nil {
		_, err := s3Store.Client.PutObject(ctx, &s3.PutObjectInput{
			Bucket:               aws.String(bucket),
			Key:                  aws.String(key),
			Body:                 bytes.NewReader(body),
			ContentLength:        aws.Int64(int64(len(body))),
			ContentType:          aws.String("application/json"),
			ServerSideEncryption: types.ServerSideEncryptionAes256,
		})
		if err != nil {
			return artifacts.ServiceFailure(ctx, "S3", "PutObject", key, err)
		}
		return nil
	}
	size, sum := artifacts.HashBytes(body)
	err := store.PutImmutable(ctx, bucket, key, bytes.NewReader(body), size, sum, "application/json")
	if errors.Is(err, artifacts.ErrAlreadyExists) || errors.Is(err, artifacts.ErrConditionalConflict) {
		return nil
	}
	return err
}
