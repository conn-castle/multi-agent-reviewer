package cloudstage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewrecord"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

// prepareDeadline bounds Prepare below the 900 s Step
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
	defer func() { describeStage(ctx, "prepare", raw, &outcome, &retErr) }()
	ctx, outerCancel, err := preparationContext(ctx)
	defer outerCancel()
	if err != nil {
		return preparationFailed("original_budget", err)
	}
	var description prepare.DescriptionCapture
	ctx = prepare.WithDescriptionCapture(ctx, &description)
	ctx, cancel := withStageTimeout(ctx, prepareDeadline)
	defer cancel()
	defer func() {
		if retErr != nil {
			if ctx.Err() == nil || errors.Is(reviewer.PrimaryFailure(retErr), context.Cause(ctx)) {
				logEndedDeadline(ctx, slog.LevelError, "run_id", StageRunID(raw), "phase", outcome.Phase)
			}
		}
	}()
	host = host.defaults()
	ctx, trace := telemetry.Collect(ctx, "prepare", StageRunID(raw))
	defer func() {
		if retErr != nil {
			logPreparationMeasurements(ctx, outcome.Phase)
		}
	}()
	if err := trace.CaptureTask(ctx); err != nil {
		out, err := preparationFailed("initialize_timing", preparationOperationError(ctx, err))
		out.DiagnosticsIncomplete = true
		return out, err
	}
	phase := telemetry.StartStage(ctx, "decode_request")
	req, err := DecodePrepare(raw)
	err = preparationOperationError(ctx, err)
	phase(err)
	if err != nil {
		return preparationFailed("decode_request", err)
	}
	fromStoredInput := req.StoredInput != nil
	phase = telemetry.StartStage(ctx, "validate_repository")
	owner, name, err := prepare.ParseRepository(req.Repository)
	err = preparationOperationError(ctx, err)
	phase(err)
	if err != nil {
		return preparationFailed("validate_repository", err)
	}
	phase = telemetry.StartStage(ctx, "load_artifact_store")
	store, err := host.loadStore(ctx)
	err = preparationOperationError(ctx, err)
	phase(err)
	if err != nil {
		return preparationFailed("load_artifact_store", err)
	}
	phase = telemetry.StartStage(ctx, "load_execution_input")
	err = req.hydrate(ctx, store)
	err = preparationOperationError(ctx, err)
	phase(err)
	if err != nil {
		return preparationFailed("load_execution_input", err)
	}
	ctx = withRecoveryGeneration(ctx, req.Recovery, fromStoredInput)
	phase = telemetry.StartStage(ctx, "verify_admission")
	handoff, err := loadAdmission(ctx, store, req)
	err = preparationOperationError(ctx, err)
	phase(err)
	if err != nil {
		return preparationFailed("verify_admission", err)
	}
	phase = telemetry.StartStage(ctx, "verify_preparation_replay")
	replayed, err := replayPreparation(ctx, store, req, handoff)
	phase(err)
	if err != nil {
		return preparationFailed("verify_preparation_replay", preparationOperationError(ctx, err))
	}
	if replayed {
		return Outcome{Status: StatusRecorded, Classification: "success"}, nil
	}
	logctx.Phase(ctx, "mint_github_token")
	phase = telemetry.StartStage(ctx, "acquire_github_credentials")
	token, err := host.mintToken(ctx, owner, name, false)
	err = preparationOperationError(ctx, err)
	phase(err)
	if err != nil {
		return preparationFailed("acquire_github_credentials", err)
	}
	phase = telemetry.StartStage(ctx, "write_github_credentials")
	err = preparationOperationError(ctx, writeGHToken(token))
	phase(err)
	if err != nil {
		return preparationFailed("write_github_credentials", err)
	}
	phase = telemetry.StartStage(ctx, "create_workspace")
	workDir, err := createPrepareWorkDir(host.PrepareRoot)
	err = preparationOperationError(ctx, err)
	phase(err)
	if err != nil {
		return preparationFailed("create_workspace", err)
	}
	logctx.Phase(ctx, "checkout_snapshot")
	phase = telemetry.StartStage(ctx, "prepare_snapshot")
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
	}, prepare.Deps{})
	err = preparationOperationError(ctx, err)
	phase(err)
	if err != nil {
		return preparationFailed("prepare_snapshot", err)
	}
	if commitPhase, err := commitPreparation(ctx, store, req.Bucket, prepared, workDir); err != nil {
		return preparationFailed(commitPhase, err)
	}
	prepare.CaptureDescription(ctx, prepared)
	recordDescription(ctx, store, req, description.Committed)
	return Outcome{Status: StatusRecorded, Classification: "success"}, nil
}

// recordDescription saves the optional pull request facts for the execution
// recorder. The preparation is already committed, so a failure only leaves them out.
func recordDescription(ctx context.Context, store artifacts.Store, req PrepareRequest, description *reviewrecord.Description) {
	if description == nil {
		return
	}
	body, err := json.Marshal(description)
	if err == nil && len(body) > reviewrecord.MaxDescriptionBytes {
		err = artifacts.ErrSizeLimit
	}
	var key string
	if err == nil {
		key, err = artifacts.RunKey(req.RunID, artifacts.PrepareDescriptionPath)
	}
	if err == nil {
		size, sum := artifacts.HashBytes(body)
		err = artifacts.PutVerified(ctx, store, req.Bucket, key, bytes.NewReader(body), size, sum, "application/json")
	}
	if err != nil {
		slog.WarnContext(ctx, "review_description_not_recorded", "run_id", req.RunID, "detail", reviewer.FailureMessage(err), logctx.CauseOf(err).Attr())
	}
}

func commitPreparation(ctx context.Context, store artifacts.Store, bucket string, prepared prepare.Result, workDir string) (string, error) {
	const snapshot = "commit_snapshot"
	logctx.Phase(ctx, snapshot)
	done := telemetry.MarkPart(ctx, snapshot)
	defer done()

	err := stage.UploadRun(ctx, store, bucket, prepared, workDir)
	var commitErr *stage.PrepareResultCommitError
	if errors.As(err, &commitErr) {
		return "commit_result", preparationOperationError(ctx, commitErr.Unwrap())
	}
	return snapshot, preparationOperationError(ctx, err)
}

// Only completed spans and screened task identity are needed to diagnose a failure.
func logPreparationMeasurements(ctx context.Context, phase string) {
	measurements := telemetry.Collected(ctx)
	durations := make(map[string]int64)
	for _, event := range measurements.Events {
		if event.DurationMS != nil && event.Operation == "" && event.Resource == "" {
			durations[event.Name] += *event.DurationMS
		}
	}
	args := []any{"phase", phase, "phase_durations_ms", durations}
	if task := measurements.Task; task != nil {
		args = append(args, "task_arn", task.TaskARN, "task_family", task.Family, "task_revision", task.Revision)
	}
	slog.WarnContext(context.WithoutCancel(ctx), "prepare_failed_measurements", args...)
}

// preparationFailed records the telemetry phase that failed; describeStage
// keeps it unless a classified error names its own phase.
func preparationFailed(phase string, err error) (Outcome, error) {
	out := Outcome{Status: StatusStageFailed, Phase: phase}
	var classified *reviewer.Error
	if errors.As(err, &classified) && classified.Phase == "execution_deadline" && classified.Classification == reviewer.TimedOut {
		out.Classification = string(reviewer.TimedOut)
	}
	return out, err
}

func createPrepareWorkDir(root string) (string, error) {
	workDir := filepath.Join(root, "prepare")
	if err := os.Mkdir(workDir, 0o700); err != nil {
		return "", failure.Wrap(workFolderFailure, err)
	}
	return workDir, nil
}

// The workflow's preparation budget starts when it first enters the stage, so a
// launch retry gets only the rest of it. Local runs set no such budget.
func preparationContext(ctx context.Context) (context.Context, context.CancelFunc, error) {
	value := os.Getenv("MAR_PREPARATION_DEADLINE")
	if value == "" {
		return ctx, func() {}, nil
	}
	deadline, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return ctx, func() {}, failure.New("the review ran out of time to prepare; start a new review")
	}
	bounded, cancel := context.WithDeadlineCause(ctx, deadline, errStageDeadline)
	bounded = logctx.WithStopCause(bounded, "stage_deadline", errStageDeadline)
	if bounded.Err() != nil {
		cancel()
		if errors.Is(context.Cause(bounded), ErrExecutionDeadline) {
			return ctx, func() {}, preparationHourFailure(context.DeadlineExceeded)
		}
		return ctx, func() {}, failure.New("the review ran out of time to prepare; start a new review")
	}
	return bounded, cancel, nil
}

func preparationHourFailure(err error) error {
	return &reviewer.Error{Classification: reviewer.TimedOut, Phase: "execution_deadline", Reason: "execution_deadline", Message: ExecutionDeadlineMessage, Cause: errors.Join(err, ErrExecutionDeadline)}
}

// Attribute work failure before phase/evidence cleanup can expire its context.
func preparationOperationError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		// A plain signaled exec failure can omit CommandContext's cause.
		// Independent permission/application errors survive later cleanup.
		var native *exec.ExitError
		interrupted := errors.As(err, &native) && native.ProcessState != nil && native.ProcessState.ExitCode() < 0
		if err == ctx.Err() || errors.Is(err, context.Cause(ctx)) || interrupted {
			err = errors.Join(err, ctx.Err(), context.Cause(ctx))
		}
	}
	if errors.Is(err, ErrExecutionDeadline) {
		return preparationHourFailure(err)
	}
	return err
}
