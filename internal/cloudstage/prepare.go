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
	ctx, cancel := withStageTimeout(ctx, 30*time.Minute)
	defer cancel()
	host = host.defaults()
	req, err := DecodePrepare(raw)
	if err != nil {
		return Outcome{Status: StatusFinalizerFailed}, err
	}
	owner, name, err := prepare.ParseRepository(req.Repository)
	if err != nil {
		return Outcome{Status: StatusFinalizerFailed}, err
	}
	token, err := host.mintToken(ctx, owner, name, false)
	if err != nil {
		return Outcome{Status: StatusFinalizerFailed}, err
	}
	if err := writeGHToken(token); err != nil {
		return Outcome{Status: StatusFinalizerFailed}, err
	}
	store, err := host.loadStore(ctx)
	if err != nil {
		return Outcome{Status: StatusFinalizerFailed}, err
	}
	ctx, trace, err := telemetry.With(ctx, store, req.Bucket, artifacts.RunPrefix(req.RunID)+"/preparation/timing")
	if err != nil {
		return Outcome{Status: StatusFinalizerFailed}, err
	}
	defer func() {
		retErr = errors.Join(retErr, trace.Finish())
		if retErr != nil {
			outcome.Status = StatusFinalizerFailed
		}
	}()
	workDir, err := createPrepareWorkDir(WorkRoot)
	if err != nil {
		return Outcome{Status: StatusFinalizerFailed}, err
	}
	phase := telemetry.Start(ctx, "prepare_snapshot")
	prepared, err := host.Prepare(ctx, prepare.Request{
		Settings:   req.Settings,
		Owner:      owner,
		Name:       name,
		PullNumber: req.PullNumber,
		Providers:  SelectedProviders(req.Providers),
		RunID:      req.RunID,
		WorkDir:    workDir,
	}, prepare.Deps{ClaimHead: func(ctx context.Context, repoID int64, pr int, head string) error {
		if err := claimHead(ctx, store, req.Bucket, req.RunID, repoID, pr, head); err != nil {
			return err
		}
		// Preserve the resolved identity before cloning so preparation failures
		// can be reported against that head, not a later push. Reporting cannot
		// prevent the review; the complete run manifest also records this head.
		writeReportingHead(ctx, store, req.Bucket, req.RunID, head)
		return nil
	}})
	phase(err)
	if errors.Is(err, errDuplicateHead) {
		if err := writePreparationResult(ctx, store, req, true); err != nil {
			return Outcome{Status: StatusFinalizerFailed}, err
		}
		return Outcome{Status: StatusNoop, Classification: "duplicate_head"}, nil
	}
	if err != nil {
		return Outcome{Status: StatusFinalizerFailed}, err
	}
	phase = telemetry.Start(ctx, "upload_snapshot")
	err = stage.UploadRun(ctx, store, req.Bucket, prepared, workDir)
	phase(err)
	if err != nil {
		return Outcome{Status: StatusFinalizerFailed}, err
	}
	if err := writePreparationResult(ctx, store, req, false); err != nil {
		return Outcome{Status: StatusFinalizerFailed}, err
	}
	out := Outcome{Status: StatusRecorded, Classification: "success"}
	return out, nil
}

func writeReportingHead(ctx context.Context, store artifacts.Store, bucket, runID, head string) {
	body := []byte(fmt.Sprintf(`{"head_commit":%q}`, head))
	size, sum := artifacts.HashBytes(body)
	reportCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	key := "runs/" + runID + "/head.json"
	err := store.PutImmutable(reportCtx, bucket, key, bytes.NewReader(body), size, sum, "application/json")
	if errors.Is(err, artifacts.ErrAlreadyExists) {
		var existing bytes.Buffer
		if _, _, readErr := store.GetExact(reportCtx, bucket, key, &existing, 1024); readErr == nil && bytes.Equal(existing.Bytes(), body) {
			err = nil
		}
	}
	if err != nil {
		log.Printf("ERROR review_status_head_write_failed run_id=%s error=%v", runID, err)
	}
}

func writePreparationResult(ctx context.Context, store artifacts.Store, req PrepareRequest, duplicate bool) error {
	body := []byte(fmt.Sprintf(`{"duplicate_head":%t}`, duplicate))
	size, sum := artifacts.HashBytes(body)
	return store.PutImmutable(ctx, req.Bucket, "runs/"+req.RunID+"/preparation.json", bytes.NewReader(body), size, sum, "application/json")
}

func createPrepareWorkDir(root string) (string, error) {
	workDir := filepath.Join(root, "prepare")
	if err := os.Mkdir(workDir, 0o700); err != nil {
		return "", fmt.Errorf("run directory could not be created: %w", err)
	}
	return workDir, nil
}
