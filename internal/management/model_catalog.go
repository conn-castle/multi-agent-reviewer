package management

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	sfntypes "github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
	"github.com/conn-castle/multi-agent-reviewer/internal/modelcatalog"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

type CatalogExecutions interface {
	StartExecution(context.Context, *sfn.StartExecutionInput, ...func(*sfn.Options)) (*sfn.StartExecutionOutput, error)
}
type ModelCatalog struct {
	Store       modelcatalog.Store
	Connections *Connections
	Executions  CatalogExecutions
	Machine     string
	Images      func(context.Context) (map[string]string, error)
	Barrier     maintenance.Store
	Now         func() time.Time
}

// pollingLookupBudget bounds all connection lookups in one status read, so a
// slow dependency cannot withhold the cached choices.
const pollingLookupBudget = 2 * time.Second

type catalogView struct {
	Provider   string   `json:"provider"`
	Models     []string `json:"models"`
	Efforts    []string `json:"efforts"`
	Updated    int64    `json:"updated"`
	Refreshing bool     `json:"refreshing"`
	Message    string   `json:"message"`
	Failed     bool     `json:"failed"`
}

func (c *ModelCatalog) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// execution is the exact request that launches a claim, whoever sends it.
func (c *ModelCatalog) execution(job modelcatalog.Job) (*sfn.StartExecutionInput, error) {
	input, err := json.Marshal(job)
	return &sfn.StartExecutionInput{StateMachineArn: aws.String(c.Machine), Name: aws.String(job.ID), Input: aws.String(string(input))}, err
}

// admitted returns maintenance.ErrPaused while an update refuses new workflows.
func (c *ModelCatalog) admitted(ctx context.Context) error {
	if c.Barrier.Table == "" {
		return nil
	}
	open, err := c.Barrier.Open(ctx, "admission_open")
	if err == nil && !open {
		err = maintenance.ErrPaused
	}
	return err
}

// lookupCtx bounds only the connection lookup.
func (c *ModelCatalog) provider(ctx, lookupCtx context.Context, p, image string, force, trigger bool) (catalogView, error) {
	view := catalogView{Provider: p}
	now := c.now()
	cached, err := c.Store.Load(ctx, p)
	if err != nil && !errors.Is(err, modelcatalog.ErrMissing) {
		return view, err
	}
	view = catalogStatus(p, cached, now)

	// Read only the saved record and receipt. Polling must not query login
	// workflows or clean up connection handoffs.
	var record Record
	var connected bool
	connection := c.Connections.forProvider(p)
	if connection == nil {
		err = errors.New("model catalog provider workflow is unavailable")
	} else if record, err = connection.current(lookupCtx); err == nil {
		connected, err = connection.catalogConnected(lookupCtx, record)
	}
	if err != nil {
		if trigger {
			return view, err
		}
		// Polling still serves the cached choices when the connection is unreadable.
		slog.WarnContext(ctx, "model_catalog_connection_unreadable", "provider", p, logctx.CauseOf(err).Attr())
	} else if !connected {
		if force {
			reason := "no_active_connection"
			if record.Connection == nil {
				reason = "no_connection"
			}
			catalogDecision(ctx, p, "", "skipped", reason)
		}
		view.Refreshing = false
		view.Failed = false
		view.Message = "Connect this provider to refresh its models."
		return view, nil
	}
	if !trigger {
		if view.Refreshing && cached.Pending.Image != image {
			view.Refreshing = false
			view.Failed = true
			view.Message = "Model refresh needs to be restarted. Use Refresh models."
		}
		return view, nil
	}
	raw := record.stored
	if raw == "" {
		encoded, err := json.Marshal(record)
		if err != nil {
			return view, err
		}
		raw = string(encoded)
	}
	binding := modelcatalog.ConnectionHash(raw)
	// An update can refuse a claim's launch and use up its time. Such a claim is
	// replaced to get the full window, not joined or recorded as a failure.
	var fence *maintenance.ExecutionFence
	if c.Barrier.Table != "" && cached.Pending != nil {
		start, err := c.execution(*cached.Pending)
		if err != nil {
			return view, err
		}
		fence, err = c.Barrier.FenceExecution(ctx, start)
		if err != nil {
			return view, err
		}
	}
	if cached.Pending != nil && !cached.Active(now) && fence == nil {
		if err := c.Store.Complete(ctx, *cached.Pending, nil, "refresh_expired", now); err != nil && !errors.Is(err, modelcatalog.ErrConflict) {
			return view, err
		}
		cached, err = c.Store.Load(ctx, p)
		if err != nil {
			return view, err
		}
	}
	if force || fence != nil || cached.NeedsRefresh(image, binding, now) {
		// A failed attempt is visible until a manual retry or the next daily run;
		// settings-page polling must not continuously retry a failed provider.
		recentFailure := cached.Error != "" && cached.Attempted >= now.Add(-modelcatalog.MaxAge).Unix() && cached.AttemptImage == image && cached.AttemptConnection == binding
		if !force && recentFailure {
			return catalogStatus(p, cached, now), nil
		}
		// While an update waits for running work, a claim could be saved but
		// its workflow could not start.
		if err := c.admitted(ctx); err != nil {
			return view, err
		}
		token := make([]byte, 16)
		if _, err := rand.Read(token); err != nil {
			return view, err
		}
		job := modelcatalog.Job{Provider: p, ID: hex.EncodeToString(token), Image: image, Connection: binding, Started: now.Unix(), Expires: now.Add(modelcatalog.RefreshWindow).Unix()}
		logctx.Phase(logctx.With(ctx, logctx.Provider, p, "refresh_id", job.ID), "claim_catalog_refresh")
		claimed, created, err := c.Store.Begin(ctx, job, raw, fence)
		if errors.Is(err, modelcatalog.ErrConflict) {
			// The fence also conflicts if an update has just closed admission.
			if err := c.admitted(ctx); err != nil {
				return view, err
			}
			// Join a matching winner even if its request died before launch.
			// StartExecution's exact name/input makes that launch idempotent.
			claimed, err = c.Store.Load(ctx, p)
			if err == nil && (!claimed.Active(now) || claimed.Pending.Image != image || claimed.Pending.Connection != binding) {
				return c.provider(ctx, lookupCtx, p, image, false, false)
			}
		}
		if err != nil {
			return view, err
		}
		job = *claimed.Pending
		outcome := "joined"
		if created {
			outcome = "claimed"
		}
		catalogDecision(ctx, p, job.ID, outcome, "")
		start, err := c.execution(job)
		if err != nil {
			return view, err
		}
		logctx.Phase(logctx.With(ctx, logctx.Provider, p, "refresh_id", job.ID, "execution_arn", logctx.ExecutionFor(c.Machine, job.ID)), "launch_catalog_workflow")
		_, err = c.Executions.StartExecution(ctx, start)
		var exists *sfntypes.ExecutionAlreadyExists
		if err != nil && !errors.As(err, &exists) {
			// A transport error can follow a successful start. The retained
			// registration ensures a retry uses the same execution name/input.
			return view, fail("model_catalog_launch_failed", "Model refresh could not be confirmed. Retry safely to confirm the same refresh.", err)
		}
		cached = claimed
	}
	view = catalogStatus(p, cached, now)
	if view.Refreshing && (cached.Pending.Image != image || cached.Pending.Connection != binding) {
		view.Refreshing = false
		view.Failed = true
		view.Message = "Model refresh needs to be restarted. Use Refresh models."
	}

	return view, nil
}

func catalogDecision(ctx context.Context, provider, refresh, outcome, reason string) {
	attrs := []any{"operation", "claim_catalog_refresh", "outcome", outcome}
	if reason != "" {
		attrs = append(attrs, "reason", reason)
	}
	slog.InfoContext(logctx.With(ctx, logctx.Provider, provider, "refresh_id", logctx.Token(refresh)), "catalog_refresh_decision", attrs...)
}

func catalogStatus(provider string, cached modelcatalog.Catalog, now time.Time) catalogView {
	view := catalogView{Provider: provider, Models: cached.Choices.Models, Efforts: cached.Choices.Efforts, Updated: cached.Updated, Refreshing: cached.Active(now)}
	switch {
	case view.Refreshing:
		view.Message = "Refreshing model choices…"
	case cached.Error != "" || cached.Pending != nil:
		view.Failed = true
		view.Message = "Model refresh failed or expired. Previous choices are retained; retry refresh or check the provider connection."
	case cached.Updated == 0:
		view.Message = "Using packaged choices; models have not been refreshed yet."
	default:
		view.Message = "Model choices are refreshed automatically each day."
	}
	return view
}

// Views logs each failure it returns as its own model_catalog_request_failed
// record, so callers do not log the returned error again.
func (c *ModelCatalog) Views(ctx context.Context, force, trigger bool) ([]catalogView, error) {
	images, err := c.Images(ctx)
	if err != nil {
		slog.WarnContext(ctx, "model_catalog_request_failed", "reason", "catalog_unavailable", logctx.CauseOf(err).Attr())
		var views []catalogView
		for _, p := range reviewsettings.Providers {
			cached, readErr := c.Store.Load(ctx, p)
			if readErr != nil && !errors.Is(readErr, modelcatalog.ErrMissing) {
				slog.ErrorContext(ctx, "model_catalog_request_failed", "provider", p, "reason", "catalog_unavailable", logctx.CauseOf(readErr).Attr())
				err = errors.Join(err, readErr)
			}
			views = append(views, catalogView{Provider: p, Models: cached.Choices.Models, Efforts: cached.Choices.Efforts, Updated: cached.Updated, Failed: true, Message: "The current model list could not be read. Your previous choices are still available; retry shortly."})
		}
		return views, err
	}
	lookupCtx := ctx
	if !trigger {
		var cancel context.CancelFunc
		lookupCtx, cancel = context.WithTimeout(ctx, pollingLookupBudget)
		defer cancel()
	}
	var views []catalogView
	var failures []error
	for _, p := range reviewsettings.Providers {
		view, err := c.provider(ctx, lookupCtx, p, images[p], force, trigger)
		if !force && errors.Is(err, maintenance.ErrPaused) {
			// ReplayEvent retries automatic refreshes when the update reopens MAR.
			catalogDecision(ctx, p, "", "deferred", "update_in_progress")
		} else if err != nil {
			slog.ErrorContext(ctx, "model_catalog_request_failed", "provider", p, "reason", "catalog_unavailable", logctx.CauseOf(err).Attr())
			view.Provider = p
			view.Failed = true
			view.Message = "Model choices could not be read or refreshed. Retry shortly."
			failures = append(failures, err)
		}
		views = append(views, view)
	}
	return views, errors.Join(failures...)
}
func (h Handler) modelChoices(w http.ResponseWriter, r *http.Request) {
	ctx := logctx.With(r.Context(), "route", "model_catalog")
	if h.Catalog == nil {
		reject(ctx, w, 503, "model_catalog_unconfigured", "Automatic model choices are unavailable in this deployment.")
		return
	}
	if (r.Method != "GET" && r.Method != "POST") || (r.Method == "POST" && r.URL.Path != "/settings/models/refresh") {
		reject(ctx, w, 405, "method_not_allowed", "Method not allowed.")
		return
	}
	views, err := h.Catalog.Views(ctx, r.Method == "POST", r.Method == "POST")
	status := 200
	if err != nil {
		status = 503
	}
	writeWorkspaceJSON(ctx, w, status, "application/json", struct {
		Providers []catalogView `json:"providers"`
	}{views})
}
