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

	"github.com/aws/aws-lambda-go/lambdacontext"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

const admissionPath = "admission.json"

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

func admissionInputHash(req PrepareRequest) string {
	req.Admission = nil
	raw, _ := json.Marshal(req)
	_, sum := artifacts.HashBytes(raw)
	return sum
}

// Admit runs in Lambda for both webhook and manual live workflow starts.
func Admit(ctx context.Context, raw []byte, host Host) (result AdmissionResult, retErr error) {
	started := time.Now()
	ctx = telemetry.Local(ctx, "admission", stageRunID(raw))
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
	slog.InfoContext(ctx, "admission_received", "run_id", req.RunID)
	defer func() {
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
		if invocation, ok := lambdacontext.FromContext(ctx); ok {
			attrs = append(attrs, "lambda_request_id", invocation.AwsRequestID)
		}
		if result.Handoff.SHA256 != "" {
			attrs = append(attrs, "handoff_sha256", result.Handoff.SHA256, "handoff_bytes", result.Handoff.SizeBytes)
		}
		if retErr != nil {
			attrs = append(attrs, "error_type", fmt.Sprintf("%T", retErr), "deadline_exceeded", errors.Is(retErr, context.DeadlineExceeded), "cancelled", errors.Is(retErr, context.Canceled))
			if detail, ok := artifacts.ServiceMessage(retErr); ok {
				attrs = append(attrs, "service_failure", detail)
			}
			var request *githubcli.RequestError
			if errors.As(retErr, &request) {
				attrs = append(attrs, "github_failure", request.Error())
			}
		}
		slog.Log(ctx, level, "admission_decision", attrs...)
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
	step("hydrate_input")
	if err := req.hydrate(ctx, store); err != nil {
		return result, err
	}
	step("validate_repository")
	owner, name, err := prepare.ParseRepository(req.Repository)
	if err != nil {
		return result, err
	}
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
		return result, fmt.Errorf("admission repository differs from settings")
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
	step("claim_admission")
	a, err = progress.Admit(ctx, reviewprogress.Request{RepositoryID: identity.RepositoryID, PullNumber: req.PullNumber, RunID: req.RunID, Head: identity.Head, Base: identity.Base, Automatic: req.Automatic, Limit: settings.FollowupLimit()})
	result.Decision = "accepted"
	switch {
	case errors.Is(err, reviewprogress.ErrDuplicate):
		result.Decision = "duplicate_head"
	case errors.Is(err, reviewprogress.ErrLimit):
		result.Decision = "review_limit_reached"
	case err != nil:
		return result, err
	}
	step("validate_handoff")
	handoff := AdmissionHandoff{Schema: "admission.v1", InputSHA256: admissionInputHash(req), RepositoryID: identity.RepositoryID, Admission: a}
	if err := validateHandoff(handoff, req, false); err != nil {
		return result, err
	}
	if (result.Decision == "accepted" && (a.Rejection != "" || a.Ordinal < 1)) || (result.Decision != "accepted" && a.Rejection != result.Decision) {
		return result, fmt.Errorf("stored admission decision is inconsistent")
	}
	step("write_reporting_head")
	if err := writeReportingHead(ctx, store, req.Bucket, req.RunID, a.Head); err != nil {
		return result, err
	}
	step("encode_handoff")
	body, err := json.Marshal(handoff)
	if err != nil {
		return result, err
	}
	size, sum := artifacts.HashBytes(body)
	if size > artifacts.MaxManifestBytes {
		return result, fmt.Errorf("admission handoff exceeds artifact limit")
	}
	key := artifacts.RunPrefix(req.RunID) + "/" + admissionPath
	step("write_handoff")
	err = store.PutImmutable(ctx, req.Bucket, key, bytes.NewReader(body), size, sum, "application/json")
	if errors.Is(err, artifacts.ErrAlreadyExists) || errors.Is(err, artifacts.ErrConditionalConflict) {
		phase(err)
		operation = "verify_existing_handoff"
		phase = telemetry.Start(ctx, operation)
		var existing bytes.Buffer
		err = store.GetVerified(ctx, req.Bucket, key, &existing, size, sum)
	}
	if err != nil {
		return result, err
	}
	result.Handoff = manifests.FixedObjectIdentity{SizeBytes: size, SHA256: sum}
	// Reporting already understands this policy artifact; no GitHub check is
	// created for a review that was never admitted.
	if result.Decision != "accepted" {
		step("write_policy_result")
		body = []byte(fmt.Sprintf(`{"duplicate_head":%t,"review_limit_reached":%t}`, result.Decision == "duplicate_head", result.Decision == "review_limit_reached"))
		size, sum = artifacts.HashBytes(body)
		key = artifacts.RunPrefix(req.RunID) + "/preparation.json"
		err = store.PutImmutable(ctx, req.Bucket, key, bytes.NewReader(body), size, sum, "application/json")
		if errors.Is(err, artifacts.ErrAlreadyExists) || errors.Is(err, artifacts.ErrConditionalConflict) {
			phase(err)
			operation = "verify_existing_policy_result"
			phase = telemetry.Start(ctx, operation)
			var existing bytes.Buffer
			err = store.GetVerified(ctx, req.Bucket, key, &existing, size, sum)
		}
		if err != nil {
			return result, err
		}
	}
	step("complete")
	return result, nil
}

func validateHandoff(h AdmissionHandoff, req PrepareRequest, accepted bool) error {
	a := h.Admission
	if h.Schema != "admission.v1" || h.InputSHA256 != admissionInputHash(req) || h.RepositoryID < 1 || a.RunID != req.RunID || a.Automatic != req.Automatic || a.Followups < 0 || !validCommit(a.Head) || !validCommit(a.Base) || a.Head == a.Base || (accepted && (a.Rejection != "" || a.Ordinal < 1)) {
		return fmt.Errorf("admission handoff does not match preparation")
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
		return h, fmt.Errorf("verified admission handoff is required")
	}
	var body bytes.Buffer
	if err := store.GetVerified(ctx, req.Bucket, artifacts.RunPrefix(req.RunID)+"/"+admissionPath, &body, ref.SizeBytes, ref.SHA256); err != nil {
		return h, err
	}
	if err := manifests.DecodeJSON(body.Bytes(), &h); err != nil {
		return h, err
	}
	return h, validateHandoff(h, req, true)
}
