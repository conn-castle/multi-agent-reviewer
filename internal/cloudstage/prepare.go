package cloudstage

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
)

func Prepare(ctx context.Context, raw []byte, host Host) (Outcome, error) {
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
	workDir, err := createPrepareWorkDir(WorkRoot)
	if err != nil {
		return Outcome{Status: StatusFinalizerFailed}, err
	}
	prepared, err := host.Prepare(ctx, prepare.Request{
		Owner:      owner,
		Name:       name,
		PullNumber: req.PullNumber,
		Providers:  SelectedProviders(req.Providers),
		RunID:      req.RunID,
		WorkDir:    workDir,
	}, prepare.Deps{})
	if err != nil {
		return Outcome{Status: StatusFinalizerFailed}, err
	}
	if err := stage.UploadRun(ctx, store, req.Bucket, prepared, workDir); err != nil {
		return Outcome{Status: StatusFinalizerFailed}, err
	}
	out := Outcome{Status: StatusRecorded, Classification: "success"}
	return out, nil
}

func createPrepareWorkDir(root string) (string, error) {
	workDir := filepath.Join(root, "prepare")
	if err := os.Mkdir(workDir, 0o700); err != nil {
		return "", fmt.Errorf("run directory could not be created: %w", err)
	}
	return workDir, nil
}
