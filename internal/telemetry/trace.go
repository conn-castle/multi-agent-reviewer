// Package telemetry retains trusted orchestration timings without logging
// payloads, command arguments, credentials, or provider-controlled error text.
package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/aws/aws-lambda-go/lambdacontext"
	"github.com/aws/smithy-go"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
)

type key struct{}
type Trace struct {
	mu                              sync.Mutex
	store                           artifacts.Store
	bucket, prefix                  string
	start                           time.Time
	seq                             int
	err                             error
	runID, stage                    string
	invocationID                    string
	provider, reviewerID, attemptID string
}
type Event struct {
	Version          string    `json:"version"`
	Name             string    `json:"name"`
	Phase            string    `json:"phase"`
	Time             time.Time `json:"time"`
	ElapsedMS        int64     `json:"elapsed_ms"`
	DurationMS       *int64    `json:"duration_ms,omitempty"`
	Outcome          string    `json:"outcome,omitempty"`
	RunID            string    `json:"run_id,omitempty"`
	Stage            string    `json:"stage,omitempty"`
	Operation        string    `json:"operation,omitempty"`
	Resource         string    `json:"resource,omitempty"`
	RequestID        string    `json:"request_id,omitempty"`
	HTTPStatus       int       `json:"http_status,omitempty"`
	ResponseSHA256   string    `json:"response_sha256,omitempty"`
	ResponseBytes    int64     `json:"response_bytes,omitempty"`
	InvocationID     string    `json:"lambda_request_id,omitempty"`
	Provider         string    `json:"provider,omitempty"`
	ReviewerID       string    `json:"reviewer_id,omitempty"`
	AttemptID        string    `json:"attempt_id,omitempty"`
	ErrorType        string    `json:"error_type,omitempty"`
	ErrorCode        string    `json:"error_code,omitempty"`
	DeadlineExceeded bool      `json:"deadline_exceeded,omitempty"`
	Cancelled        bool      `json:"cancelled,omitempty"`
}

// Local starts structured log evidence before storage is available. Production
// container logs are retained by CloudWatch; no S3 availability is assumed.
func Local(ctx context.Context, stage, runID string) context.Context {
	t := &Trace{start: time.Now(), stage: stage, runID: runID}
	if invocation, ok := lambdacontext.FromContext(ctx); ok {
		t.invocationID = invocation.AwsRequestID
	}
	return context.WithValue(ctx, key{}, t)
}

// BindRun attaches the validated run once a reporting invocation resolves it.
// Existing spans retain the same clock and receive the identity on completion.
func BindRun(ctx context.Context, runID string) {
	if t, _ := ctx.Value(key{}).(*Trace); t != nil {
		t.mu.Lock()
		defer t.mu.Unlock()
		t.runID = runID
	}
}

// Reviewer binds the validated instance identity before any reviewer I/O.
func Reviewer(ctx context.Context, provider, reviewerID, attemptID string) {
	if t, _ := ctx.Value(key{}).(*Trace); t != nil {
		t.mu.Lock()
		defer t.mu.Unlock()
		t.provider, t.reviewerID, t.attemptID = provider, reviewerID, attemptID
	}
}

// With creates a unique stage attempt so finalization retries cannot overwrite
// previous timing evidence. The prefix carries run/provider/attempt identity.
func With(ctx context.Context, store artifacts.Store, bucket, prefix string) (context.Context, *Trace, error) {
	id, err := artifacts.NewID()
	if err != nil {
		return ctx, nil, err
	}
	t := &Trace{store: store, bucket: bucket, prefix: prefix + "/" + id, start: time.Now()}
	if prior, _ := ctx.Value(key{}).(*Trace); prior != nil {
		prior.mu.Lock()
		t.start, t.runID, t.stage = prior.start, prior.runID, prior.stage
		t.invocationID = prior.invocationID
		t.provider, t.reviewerID, t.attemptID = prior.provider, prior.reviewerID, prior.attemptID
		prior.mu.Unlock()
	}
	if err := t.captureTask(ctx); err != nil {
		return ctx, nil, err
	}
	return context.WithValue(ctx, key{}, t), t, nil
}

func Start(ctx context.Context, name string) func(error) {
	finish := StartRequest(ctx, Event{Name: name})
	return func(err error) { finish(Event{}, err) }
}

// StartRequest accepts only caller-projected safe metadata, never raw command
// arguments, request bodies or error text. The same identity appears on both
// timing events; completion may add response metadata.
func StartRequest(ctx context.Context, identity Event) func(Event, error) {
	t, _ := ctx.Value(key{}).(*Trace)
	if t == nil {
		return func(Event, error) {}
	}
	start := time.Now()
	identity.Phase = "started"
	t.record(identity)
	return func(response Event, err error) {
		duration := time.Since(start).Milliseconds()
		outcome := "success"
		if err != nil {
			outcome = "failed"
		}
		identity.Phase, identity.DurationMS, identity.Outcome = "completed", &duration, outcome
		identity.RequestID, identity.HTTPStatus = response.RequestID, response.HTTPStatus
		identity.ResponseSHA256, identity.ResponseBytes = response.ResponseSHA256, response.ResponseBytes
		if err != nil {
			identity.ErrorType = fmt.Sprintf("%T", err)
			identity.DeadlineExceeded, identity.Cancelled = errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled)
			var apiErr smithy.APIError
			if errors.As(err, &apiErr) && safeIdentifier(apiErr.ErrorCode()) {
				identity.ErrorCode = apiErr.ErrorCode()
			}
			var sqlErr interface{ SQLState() string }
			if errors.As(err, &sqlErr) && safeIdentifier(sqlErr.SQLState()) {
				identity.ErrorCode = sqlErr.SQLState()
			}
			var request interface{ ServiceRequestID() string }
			if errors.As(err, &request) && safeIdentifier(request.ServiceRequestID()) {
				identity.RequestID = request.ServiceRequestID()
			}
			var status interface{ HTTPStatusCode() int }
			if errors.As(err, &status) {
				identity.HTTPStatus = status.HTTPStatusCode()
			}
		}
		t.record(identity)
	}
}

func (t *Trace) record(event Event) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.seq++
	event.Version = "stage-timing.v1"
	event.Time = time.Now().UTC()
	event.ElapsedMS = time.Since(t.start).Milliseconds()
	event.RunID, event.Stage = t.runID, t.stage
	event.InvocationID = t.invocationID
	if event.Provider == "" {
		event.Provider = t.provider
	}
	if event.ReviewerID == "" {
		event.ReviewerID = t.reviewerID
	}
	if event.AttemptID == "" {
		event.AttemptID = t.attemptID
	}
	body, err := json.Marshal(event)
	if err != nil {
		t.err = err
		return
	}
	// Keep logging even if the evidence store fails; subsequent phase boundaries
	// must not disappear along with the first S3 write failure.
	slog.Info("stage_timing", "event", json.RawMessage(body), "prefix", t.prefix)
	if t.store == nil || t.err != nil {
		return
	}
	size, sum := artifacts.HashBytes(body)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := t.store.PutImmutable(ctx, t.bucket, fmt.Sprintf("%s/%04d.json", t.prefix, t.seq), bytes.NewReader(body), size, sum, "application/json"); err != nil {
		t.err = errors.New("stage timing evidence could not be retained")
		attrs := []any{"run_id", t.runID, "stage", t.stage, "prefix", t.prefix, "sequence", t.seq, "error_type", fmt.Sprintf("%T", err)}
		if detail, ok := artifacts.ServiceMessage(err); ok {
			attrs = append(attrs, "service_failure", detail)
		}
		slog.Error("stage_timing_storage_failed", attrs...)
	}
}

func safeIdentifier(s string) bool {
	if len(s) == 0 || len(s) > 128 {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func (t *Trace) Finish() error {
	t.record(Event{Name: "stage", Phase: "completed"})
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.err
}
