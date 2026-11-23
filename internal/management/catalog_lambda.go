package management

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/conn-castle/multi-agent-reviewer/internal/lifecycle"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/modelcatalog"
)

// Invocation routes IAM-only refresh events independently of HTTP request bodies.
// Function URLs always wrap client bodies in an AWS HTTP envelope.
func Invocation(h Handler) func(context.Context, json.RawMessage) (any, error) {
	http := FunctionURL(h)
	return func(ctx context.Context, raw json.RawMessage) (any, error) {
		var envelope struct {
			Operation      string           `json:"operation"`
			Intent         lifecycle.Intent `json:"intent"`
			Epoch          int64            `json:"epoch"`
			RequestContext json.RawMessage  `json:"requestContext"`
		}
		if err := json.Unmarshal(raw, &envelope); err != nil {
			return nil, errors.New("management invocation is invalid")
		}
		if envelope.Operation != "" {
			if len(envelope.RequestContext) != 0 {
				return nil, errors.New("private operation cannot use an HTTP envelope")
			}
			if envelope.Operation == "lifecycle_metadata" {
				return nil, h.ReportLifecycle(ctx)
			}
			if envelope.Operation == "lifecycle_replay" {
				return h.ReplayIntent(ctx, envelope.Intent, envelope.Epoch)
			}
			if envelope.Operation != "catalog_refresh" || len(envelope.RequestContext) != 0 || h.Catalog == nil {
				return nil, errors.New("management operation is unavailable")
			}
			return h.Catalog.Views(ctx, false, true)
		}
		var event events.LambdaFunctionURLRequest
		if err := json.Unmarshal(raw, &event); err != nil {
			return nil, errors.New("management HTTP invocation is invalid")
		}
		return http(ctx, event)
	}
}

// CatalogFailure records orchestration failures only while the original claim
// remains current; a worker's more specific completed outcome is never replaced.
func CatalogFailure(store modelcatalog.Store) func(context.Context, modelcatalog.Job) (string, error) {
	return func(ctx context.Context, job modelcatalog.Job) (string, error) {
		if err := job.Validate(); err != nil {
			return "", err
		}
		logctx.Phase(logctx.With(ctx, logctx.Provider, job.Provider, "refresh_id", job.ID), "commit_catalog_failure")
		err := store.Complete(ctx, job, nil, "worker_failed", time.Now())
		if errors.Is(err, modelcatalog.ErrConflict) {
			return "superseded", nil
		}
		if err != nil {
			return "", err
		}
		return "recorded", nil
	}
}
