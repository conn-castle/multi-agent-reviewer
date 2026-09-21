package cloudstage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

func Prepare(ctx context.Context, raw []byte, host Host) (outcome Outcome, retErr error) {
	defer describeStage("prepare", raw, &outcome, &retErr)
	ctx = telemetry.Local(ctx, "prepare", stageRunID(raw))
	ctx, cancel := withStageTimeout(ctx, 30*time.Minute)
	defer cancel()
	host = host.defaults()
	phase := telemetry.Start(ctx, "decode_request")
	req, err := DecodePrepare(raw)
	phase(err)
	if err != nil {
		return Outcome{Status: StatusFinalizerFailed}, err
	}
	phase = telemetry.Start(ctx, "validate_repository")
	owner, name, err := prepare.ParseRepository(req.Repository)
	phase(err)
	if err != nil {
		return Outcome{Status: StatusFinalizerFailed}, err
	}
	phase = telemetry.Start(ctx, "load_artifact_store")
	store, err := host.loadStore(ctx)
	phase(err)
	if err != nil {
		return Outcome{Status: StatusFinalizerFailed}, err
	}
	phase = telemetry.Start(ctx, "initialize_durable_timing")
	ctx, trace, err := telemetry.With(ctx, store, req.Bucket, artifacts.RunPrefix(req.RunID)+"/preparation/timing")
	phase(err)
	if err != nil {
		return Outcome{Status: StatusFinalizerFailed, DiagnosticsIncomplete: true}, err
	}
	defer finishStageTrace(&outcome, &retErr, trace)
	phase = telemetry.Start(ctx, "acquire_github_credentials")
	token, err := host.mintToken(ctx, owner, name, false)
	phase(err)
	if err != nil {
		return Outcome{Status: StatusFinalizerFailed}, err
	}
	phase = telemetry.Start(ctx, "write_github_credentials")
	err = writeGHToken(token)
	phase(err)
	if err != nil {
		return Outcome{Status: StatusFinalizerFailed}, err
	}
	phase = telemetry.Start(ctx, "load_execution_input")
	err = req.hydrate(ctx, store)
	phase(err)
	if err != nil {
		return Outcome{Status: StatusFinalizerFailed}, err
	}
	phase = telemetry.Start(ctx, "verify_admission")
	handoff, err := loadAdmission(ctx, store, req)
	phase(err)
	if err != nil {
		return Outcome{Status: StatusFinalizerFailed}, err
	}
	phase = telemetry.Start(ctx, "create_workspace")
	workDir, err := createPrepareWorkDir(WorkRoot)
	phase(err)
	if err != nil {
		return Outcome{Status: StatusFinalizerFailed}, err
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
	}, prepare.Deps{})
	phase(err)
	if err != nil {
		return Outcome{Status: StatusFinalizerFailed}, err
	}
	phase = telemetry.Start(ctx, "upload_snapshot")
	err = stage.UploadRun(ctx, store, req.Bucket, prepared, workDir)
	phase(err)
	if err != nil {
		return Outcome{Status: StatusFinalizerFailed}, err
	}
	phase = telemetry.Start(ctx, "write_preparation_result")
	err = writePreparationResult(ctx, store, req, false)
	phase(err)
	if err != nil {
		return Outcome{Status: StatusFinalizerFailed}, err
	}
	out := Outcome{Status: StatusRecorded, Classification: "success"}
	return out, nil
}

func writeReportingHead(ctx context.Context, store artifacts.Store, bucket, runID, head string) error {
	body := []byte(fmt.Sprintf(`{"head_commit":%q}`, head))
	size, sum := artifacts.HashBytes(body)
	reportCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	key := "runs/" + runID + "/head.json"
	err := store.PutImmutable(reportCtx, bucket, key, bytes.NewReader(body), size, sum, "application/json")
	if errors.Is(err, artifacts.ErrAlreadyExists) || errors.Is(err, artifacts.ErrConditionalConflict) {
		var existing bytes.Buffer
		if _, _, readErr := store.GetExact(reportCtx, bucket, key, &existing, 1024); readErr == nil && bytes.Equal(existing.Bytes(), body) {
			err = nil
		}
	}
	if err != nil {
		err = artifacts.ServiceFailure("S3", "RetainReportingHead", key, err)
		log.Printf("ERROR review_status_head_write_failed run_id=%s error=%v", runID, err)
	}
	return err
}

func writePreparationResult(ctx context.Context, store artifacts.Store, req PrepareRequest, duplicate bool) error {
	body := []byte(fmt.Sprintf(`{"duplicate_head":%t,"review_limit_reached":false}`, duplicate))
	size, sum := artifacts.HashBytes(body)
	return artifacts.PutVerified(ctx, store, req.Bucket, "runs/"+req.RunID+"/preparation.json", bytes.NewReader(body), size, sum, "application/json")
}

func createPrepareWorkDir(root string) (string, error) {
	workDir := filepath.Join(root, "prepare")
	if err := os.Mkdir(workDir, 0o700); err != nil {
		return "", fmt.Errorf("run directory could not be created: %w", err)
	}
	return workDir, nil
}
