package cloudstage

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
	"log/slog"
	"os"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/conn-castle/multi-agent-reviewer/internal/awsbody"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/modelcatalog"
	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// RefreshCatalog runs a metadata-only discovery task in the selected provider's
// image and publishes only if its connection and refresh claim are still current.
func RefreshCatalog(ctx context.Context, raw []byte, _ Host) (Outcome, error) {
	var job modelcatalog.Job
	if json.Unmarshal(raw, &job) != nil || job.Validate() != nil {
		return Outcome{Stage: "catalog", Status: "catalog_failed"}, errors.New("model catalog request is invalid")
	}
	ctx = logctx.With(ctx, "provider", job.Provider, "refresh_id", job.ID)
	if os.Getenv("MAR_STAGE_AGENT") != job.Provider || os.Getenv("MAR_CATALOG_IMAGE_DIGEST") != job.Image {
		return Outcome{Stage: "catalog", Status: "catalog_failed", Provider: job.Provider}, errors.New("model catalog task differs from its requested provider or image")
	}
	cfg, err := awsbody.LoadConfig(ctx)
	if err != nil {
		return Outcome{Stage: "catalog", Status: "catalog_failed", Provider: job.Provider}, err
	}
	store := modelcatalog.DynamoStore{API: dynamodb.NewFromConfig(maintenance.Configure(cfg, os.Getenv("MAR_LIFECYCLE_TABLE"))), Table: os.Getenv("MAR_AUTH_TABLE")}
	if store.Table == "" {
		return Outcome{Stage: "catalog", Status: "catalog_failed", Provider: job.Provider}, errors.New("model catalog table is not configured")
	}

	return refreshCatalog(ctx, job, store, func(ctx context.Context) (modelcatalog.Choices, error) {
		if err := PrepareNativeRuntime(); err != nil {
			return modelcatalog.Choices{}, err
		}
		native, err := StageReviewerConfig(job.Provider)
		if err != nil {
			return modelcatalog.Choices{}, err
		}
		choices, err := (normalize.DispatchNormalizer{Config: native}).DiscoverOptions(ctx, job.Provider)
		releaseStageCredentials(ctx, job.Provider, native)
		return choices, err
	})
}

type catalogStore interface {
	modelcatalog.Store
	Connection(context.Context, string) (string, error)
}

func refreshCatalog(ctx context.Context, job modelcatalog.Job, store catalogStore, discover func(context.Context) (modelcatalog.Choices, error)) (Outcome, error) {
	deadline := time.Unix(job.Expires, 0)
	bounded, cancel := context.WithDeadline(ctx, deadline)
	ctx = logctx.WithDeadlineStopReason(bounded, ctx, "job_expired")
	defer cancel()
	current, err := store.Load(ctx, job.Provider)
	if err != nil {
		return Outcome{Stage: "catalog", Status: "catalog_failed", Provider: job.Provider}, err
	}
	if current.Pending == nil || *current.Pending != job {
		return Outcome{Stage: "catalog", Status: StatusRecorded, Provider: job.Provider}, nil
	}
	connection, err := store.Connection(ctx, job.Provider)
	if err != nil {
		return Outcome{Stage: "catalog", Status: "catalog_failed", Provider: job.Provider}, err
	}
	var choices modelcatalog.Choices
	obsolete := modelcatalog.ConnectionHash(connection) != job.Connection
	if obsolete {
		err = errors.New("model catalog connection changed before discovery")
	} else {
		logctx.Phase(ctx, "discover_models")
		choices, err = discover(ctx)
	}
	if err == nil && ctx.Err() != nil {
		err = ctx.Err()
	}
	reason := ""
	var result *modelcatalog.Choices
	if err == nil {
		result = &choices
	} else {
		reason = "discovery_failed"
	}
	// Completion survives cancellation long enough to retain a visible failure.
	completionCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer stop()
	logctx.Phase(completionCtx, "commit_catalog_result")
	completed := store.Complete(completionCtx, job, result, reason, time.Now())
	conflict := errors.Is(completed, modelcatalog.ErrConflict)
	if err != nil {
		level, cause := slog.LevelError, err
		var attrs []any
		switch {
		case obsolete && completed != nil && !conflict:
			cause = completed
			attrs = append(attrs, "operation", "retire_obsolete_refresh")
		case obsolete:
			level = slog.LevelDebug
			attrs = append(attrs, "reason", "connection_changed")
		case conflict:
			level = slog.LevelDebug
		case completed == nil && len(current.Choices.Models) != 0:
			level = slog.LevelWarn
		}
		slog.Log(ctx, level, "model_catalog_discovery_failed", append(attrs, "classification", string(reviewer.Classify(cause)), logctx.CauseOf(cause).Attr())...)
	}
	// Retiring an obsolete job is reported above; any other failed commit
	// leaves the refresh unrecorded.
	if completed != nil && !conflict && !obsolete {
		slog.ErrorContext(ctx, "model_catalog_commit_failed", "operation", "commit_catalog_result", "discovered", err == nil,
			"classification", string(reviewer.Classify(completed)), logctx.CauseOf(completed).Attr())
	}
	if conflict {
		slog.DebugContext(ctx, "model_catalog_refresh_superseded")
		return Outcome{Stage: "catalog", Status: StatusRecorded, Provider: job.Provider}, nil
	}
	if completed != nil {
		return Outcome{Stage: "catalog", Status: "catalog_failed", Provider: job.Provider}, completed
	}
	if err != nil {
		return Outcome{Stage: "catalog", Status: "catalog_failed", Provider: job.Provider}, err
	}
	slog.InfoContext(ctx, "model_catalog_refreshed", "model_count", len(choices.Models))
	return Outcome{Stage: "catalog", Status: StatusRecorded, Provider: job.Provider}, nil
}
