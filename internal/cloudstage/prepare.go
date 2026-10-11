package cloudstage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

// prepareDeadline bounds Prepare and FixturePrepare below the 900 s Step
// Functions task timeout, so the stage deadline, not task cancellation, ends
// slow work and stage_deadline_ended_work names it. The task clock starts when
// the state is entered, before Fargate provisioning and image pull (about 46 s
// measured cold), while this deadline starts only when the process runs; the
// remaining 3 minutes cover that startup plus the post-deadline timing and
// outcome writes. Tests may shorten it.
var prepareDeadline = 12 * time.Minute

// prepareWorkRoot holds the preparation work directory. Tests may retarget it.
var prepareWorkRoot = WorkRoot

func Prepare(ctx context.Context, raw []byte, host Host) (outcome Outcome, retErr error) {
	defer describeStage("prepare", raw, &outcome, &retErr)
	ctx, outerCancel, err := preparationContext(ctx)
	defer outerCancel()
	if err != nil {
		return preparationFailed("original_budget", err)
	}
	ctx = telemetry.Local(ctx, "prepare", stageRunID(raw))
	ctx, cancel := withStageTimeout(ctx, prepareDeadline)
	defer cancel()
	defer func() {
		if retErr != nil {
			logEndedDeadline(ctx, "prepare", "run_id", stageRunID(raw), "phase", outcome.Phase)
		}
	}()
	host = host.defaults()
	phase := telemetry.Start(ctx, "decode_request")
	req, err := DecodePrepare(raw)
	phase(err)
	if err != nil {
		return preparationFailed("decode_request", err)
	}
	phase = telemetry.Start(ctx, "validate_repository")
	owner, name, err := prepare.ParseRepository(req.Repository)
	phase(err)
	if err != nil {
		return preparationFailed("validate_repository", err)
	}
	phase = telemetry.Start(ctx, "load_artifact_store")
	store, err := host.loadStore(ctx)
	phase(err)
	if err != nil {
		return preparationFailed("load_artifact_store", err)
	}
	phase = telemetry.Start(ctx, "initialize_durable_timing")
	ctx, trace, err := telemetry.With(ctx, store, req.Bucket, artifacts.RunPrefix(req.RunID)+"/preparation/timing")
	phase(err)
	if err != nil {
		return Outcome{Status: StatusFinalizerFailed, Phase: "initialize_durable_timing", DiagnosticsIncomplete: true}, err
	}
	defer finishStageTrace(&outcome, &retErr, trace)
	phase = telemetry.Start(ctx, "acquire_github_credentials")
	token, err := host.mintToken(ctx, owner, name, false)
	phase(err)
	if err != nil {
		return preparationFailed("acquire_github_credentials", err)
	}
	phase = telemetry.Start(ctx, "write_github_credentials")
	var deps prepare.Deps
	if host.TokenRunner != nil {
		deps.Run = host.TokenRunner(token)
	} else {
		err = writeGHToken(token)
	}
	phase(err)
	if err != nil {
		return preparationFailed("write_github_credentials", err)
	}
	phase = telemetry.Start(ctx, "load_execution_input")
	err = req.hydrate(ctx, store)
	phase(err)
	if err != nil {
		return preparationFailed("load_execution_input", err)
	}
	phase = telemetry.Start(ctx, "verify_admission")
	handoff, err := loadAdmission(ctx, store, req)
	phase(err)
	if err != nil {
		return preparationFailed("verify_admission", err)
	}
	phase = telemetry.Start(ctx, "create_workspace")
	root := host.PrepareRoot
	if root == "" {
		root = prepareWorkRoot
	}
	workDir, err := createPrepareWorkDir(root)
	phase(err)
	if err != nil {
		return preparationFailed("create_workspace", preparationCapacity(ctx, host, store, req, root, err))
	}
	phase = telemetry.Start(ctx, "prepare_snapshot")
	prepared, err := host.Prepare(ctx, prepare.Request{
		RepositoryID: handoff.RepositoryID,
		Admission:    &handoff.Admission,
		Settings:     req.Settings,
		Owner:        owner,
		Name:         name,
		PullNumber:   req.PullNumber,
		ReviewerIDs:  SelectedReviewers(req.Providers),
		RunID:        req.RunID,
		WorkDir:      workDir,
	}, deps)
	phase(err)
	if err != nil {
		return preparationFailed("prepare_snapshot", preparationCapacity(ctx, host, store, req, workDir, err))
	}
	phase = telemetry.Start(ctx, "upload_snapshot")
	if err = host.checkAlive(ctx); err == nil {
		err = stage.UploadRun(ctx, store, req.Bucket, prepared, workDir)
	}
	phase(err)
	if err != nil {
		return preparationFailed("upload_snapshot", err)
	}
	phase = telemetry.Start(ctx, "write_preparation_result")
	if err = host.checkAlive(ctx); err == nil {
		err = writePreparationResult(ctx, store, req, false)
	}
	phase(err)
	if err != nil {
		return preparationFailed("write_preparation_result", err)
	}
	out := Outcome{Status: StatusRecorded, Classification: "success"}
	return out, nil
}

// writeReportingHead retains the admitted head for reporting. A retained head
// with identical bytes is success. Every failure logs one ERROR
// review_status_head_write_failed record whose reason separates a failed
// write (write_failed), a retained head that could not be read back
// (existing_head_unreadable) and a retained head naming a different commit
// (head_conflict). A storage failure is logged as service_failure once.
func writeReportingHead(ctx context.Context, store artifacts.Store, bucket, runID, head string) error {
	body := []byte(fmt.Sprintf(`{"head_commit":%q}`, head))
	size, sum := artifacts.HashBytes(body)
	reportCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	key := "runs/" + runID + "/head.json"
	err := store.PutImmutable(reportCtx, bucket, key, bytes.NewReader(body), size, sum, "application/json")
	if err == nil {
		return nil
	}
	reason := "write_failed"
	if errors.Is(err, artifacts.ErrAlreadyExists) || errors.Is(err, artifacts.ErrConditionalConflict) {
		var existing bytes.Buffer
		_, _, readErr := store.GetExact(reportCtx, bucket, key, &existing, 1024)
		switch {
		case readErr != nil:
			reason, err = "existing_head_unreadable", failure.Wrap("existing reporting head could not be read", readErr)
		case bytes.Equal(existing.Bytes(), body):
			return nil
		default:
			reason, err = "head_conflict", failure.New("reporting head already records a different commit")
		}
	}
	attrs := []any{"run_id", runID, "key", key, "reason", reason, "detail", reviewer.FailureMessage(err)}
	if reason == "write_failed" {
		if _, logged := artifacts.ServiceDetails(err); !logged {
			err = artifacts.ServiceFailure(ctx, "S3", "RetainReportingHead", key, err)
		}
	}
	if d, ok := artifacts.ServiceDetails(err); ok {
		attrs = append(attrs, "error_code", d.Code, "http_status", d.HTTPStatus, "service_request_id", d.RequestID, "transport", d.Transport)
	}
	slog.ErrorContext(ctx, "review_status_head_write_failed", attrs...)
	return err
}

func writePreparationResult(ctx context.Context, store artifacts.Store, req PrepareRequest, duplicate bool) error {
	body := []byte(fmt.Sprintf(`{"duplicate_head":%t,"review_limit_reached":false}`, duplicate))
	size, sum := artifacts.HashBytes(body)
	return artifacts.PutVerified(ctx, store, req.Bucket, "runs/"+req.RunID+"/preparation.json", bytes.NewReader(body), size, sum, "application/json")
}

// preparationFailed records the telemetry phase that failed; describeStage
// keeps it unless a classified error names its own phase.
func preparationFailed(phase string, err error) (Outcome, error) {
	return Outcome{Status: StatusFinalizerFailed, Phase: phase}, err
}

func createPrepareWorkDir(root string) (string, error) {
	workDir := filepath.Join(root, "prepare")
	if err := os.Mkdir(workDir, 0o700); err != nil {
		return "", failure.Wrap("run directory could not be created", err)
	}
	return workDir, nil
}

// ECS capacity fallback carries the Lambda stage's original envelope. Local
// invocations retain their existing deadline when no override is present.
func preparationContext(ctx context.Context) (context.Context, context.CancelFunc, error) {
	value := os.Getenv("MAR_PREPARATION_DEADLINE")
	if value == "" {
		return ctx, func() {}, nil
	}
	deadline, err := time.Parse(time.RFC3339Nano, value)
	if err != nil || !time.Now().Before(deadline) {
		return ctx, func() {}, failure.New("original preparation budget expired or invalid")
	}
	bounded, cancel := context.WithDeadline(ctx, deadline)
	return bounded, cancel, nil
}
