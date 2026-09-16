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
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

func Prepare(ctx context.Context, raw []byte, host Host) (outcome Outcome, retErr error) {
	defer describeStage("prepare", raw, &outcome, &retErr)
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
	if err := req.hydrate(ctx, store); err != nil {
		return Outcome{Status: StatusFinalizerFailed}, err
	}
	ctx, trace, err := telemetry.With(ctx, store, req.Bucket, artifacts.RunPrefix(req.RunID)+"/preparation/timing")
	if err != nil {
		return Outcome{Status: StatusFinalizerFailed}, err
	}
	defer finishStageTrace(&outcome, &retErr, trace)
	workDir, err := createPrepareWorkDir(WorkRoot)
	if err != nil {
		return Outcome{Status: StatusFinalizerFailed}, err
	}
	phase := telemetry.Start(ctx, "prepare_snapshot")
	progress, err := host.loadProgress(ctx)
	if err != nil {
		return Outcome{Status: StatusFinalizerFailed}, err
	}
	settings := reviewsettings.Defaults()
	if req.Settings != nil {
		settings = req.Settings.Settings
	}
	prepared, err := host.Prepare(ctx, prepare.Request{
		Settings:    req.Settings,
		Owner:       owner,
		Name:        name,
		PullNumber:  req.PullNumber,
		Providers:   SelectedProviders(req.Providers),
		ReviewerIDs: SelectedReviewers(req.Providers),
		RunID:       req.RunID,
		WorkDir:     workDir,
	}, prepare.Deps{Admit: func(ctx context.Context, repoID int64, pr int, head, base string) (reviewprogress.Admission, error) {
		a, err := progress.Admit(ctx, reviewprogress.Request{RepositoryID: repoID, PullNumber: pr, RunID: req.RunID, Head: head, Base: base, Automatic: req.Automatic, Limit: settings.FollowupLimit()})
		if a.Head != "" {
			head = a.Head
		}
		if writeErr := writeReportingHead(ctx, store, req.Bucket, req.RunID, head); writeErr != nil {
			return a, writeErr
		}
		return a, err
	}})
	phase(err)
	if errors.Is(err, reviewprogress.ErrDuplicate) {
		if err := writePreparationResult(ctx, store, req, true); err != nil {
			return Outcome{Status: StatusFinalizerFailed}, err
		}
		return Outcome{Status: StatusNoop, Classification: "duplicate_head"}, nil
	}
	if errors.Is(err, reviewprogress.ErrLimit) {
		body := []byte(`{"duplicate_head":false,"review_limit_reached":true}`)
		size, sum := artifacts.HashBytes(body)
		if putErr := store.PutImmutable(ctx, req.Bucket, "runs/"+req.RunID+"/preparation.json", bytes.NewReader(body), size, sum, "application/json"); putErr != nil {
			return Outcome{Status: StatusFinalizerFailed}, putErr
		}
		return Outcome{Status: StatusNoop, Classification: "review_limit_reached", Message: err.Error()}, nil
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

func writeReportingHead(ctx context.Context, store artifacts.Store, bucket, runID, head string) error {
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
	return err
}

func writePreparationResult(ctx context.Context, store artifacts.Store, req PrepareRequest, duplicate bool) error {
	body := []byte(fmt.Sprintf(`{"duplicate_head":%t,"review_limit_reached":false}`, duplicate))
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
