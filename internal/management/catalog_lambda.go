package management

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/aws/aws-lambda-go/events"
	"github.com/conn-castle/multi-agent-reviewer/internal/modelcatalog"
	"time"
)

// Invocation routes IAM-only refresh events independently of HTTP request bodies.
// Function URLs always wrap client bodies in an AWS HTTP envelope.
func Invocation(h Handler) func(context.Context, json.RawMessage) (any, error) {
	http := FunctionURL(h)
	return func(ctx context.Context, raw json.RawMessage) (any, error) {
		var envelope struct {
			Operation      string          `json:"operation"`
			RequestContext json.RawMessage `json:"requestContext"`
		}
		if err := json.Unmarshal(raw, &envelope); err != nil {
			return nil, errors.New("management invocation is invalid")
		}
		if envelope.Operation != "" {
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
