// Package telemetry retains trusted orchestration timings without logging
// payloads, command arguments, credentials, or provider-controlled error text.
package telemetry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/aws/aws-lambda-go/lambdacontext"
	"github.com/aws/smithy-go"

	"github.com/conn-castle/multi-agent-reviewer/internal/identifier"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/stageprogress"
)

type key struct{}
type phaseLogKey struct{}
type Trace struct {
	mu                              sync.Mutex
	measurements                    *Measurements
	logOnly                         bool
	start                           time.Time
	runID, stage                    string
	invocationID                    string
	provider, reviewerID, attemptID string
}

// TaskMeasurements holds the timing evidence for a stage that commits one result.
type TaskMeasurements struct {
	Events []Event     `json:"events"`
	Task   *TaskTiming `json:"task,omitempty"`
}

// Collect starts an in-memory trace. It does no artifact I/O.
func Collect(ctx context.Context, stage, runID string) (context.Context, *Trace) {
	ctx = Local(ctx, stage, runID)
	t := ctx.Value(key{}).(*Trace)
	t.measurements = &Measurements{Events: []Event{}}
	return ctx, t
}

// CaptureTask reads the startup metadata before the stage does its work.
func (t *Trace) CaptureTask(ctx context.Context) error {
	return t.captureTask(ctx)
}

// Measurements closes an in-memory trace and returns its measurements.
func (t *Trace) Measurements(ctx context.Context) TaskMeasurements {
	t.record(ctx, Event{Name: "stage", Phase: "completed"})
	return t.collected()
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
	Message          string    `json:"message,omitempty"`
	ErrorCode        string    `json:"error_code,omitempty"`
	DeadlineExceeded bool      `json:"deadline_exceeded,omitempty"`
	Cancelled        bool      `json:"cancelled,omitempty"`
}

// Local captures the clock and identity used when a private trace opens.
func Local(ctx context.Context, stage, runID string) context.Context {
	t := &Trace{start: time.Now(), stage: stage, runID: runID}
	if invocation, ok := lambdacontext.FromContext(ctx); ok {
		t.invocationID = invocation.AwsRequestID
	}
	ctx = logctx.With(ctx, logctx.RunID, runID)
	return context.WithValue(ctx, key{}, t)
}

// Logs starts a lightweight diagnostic trace that emits structured debug logs.
func Logs(ctx context.Context, stage string) context.Context {
	ctx = Local(ctx, stage, "")
	ctx.Value(key{}).(*Trace).logOnly = true
	return ctx
}

// BindRun attaches the validated run once a reporting invocation resolves it.
// Existing spans retain the same clock and receive the identity on completion.
// Records logged with the returned context carry run_id.
func BindRun(ctx context.Context, runID string) context.Context {
	if t, _ := ctx.Value(key{}).(*Trace); t != nil {
		t.mu.Lock()
		defer t.mu.Unlock()
		t.runID = runID
	}
	return logctx.With(ctx, logctx.RunID, runID)
}

// Reviewer binds the validated instance identity before any reviewer I/O.
// Records logged with the returned context carry provider, reviewer_id and
// provider_attempt_id.
func Reviewer(ctx context.Context, provider, reviewerID, attemptID string) context.Context {
	if t, _ := ctx.Value(key{}).(*Trace); t != nil {
		t.mu.Lock()
		defer t.mu.Unlock()
		t.provider, t.reviewerID, t.attemptID = provider, reviewerID, attemptID
	}
	return logctx.With(ctx, logctx.Provider, provider, logctx.ReviewerID, reviewerID, logctx.ProviderAttemptID, attemptID)
}

func Collected(ctx context.Context) TaskMeasurements {
	t, _ := ctx.Value(key{}).(*Trace)
	if t == nil {
		return TaskMeasurements{Events: []Event{}}
	}
	return t.collected()
}

func (t *Trace) collected() TaskMeasurements {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.measurements == nil {
		return TaskMeasurements{Events: []Event{}}
	}
	return TaskMeasurements{Events: append([]Event{}, t.measurements.Events...), Task: t.measurements.Task}
}

func Start(ctx context.Context, name string) func(error) {
	finish := StartRequest(ctx, Event{Name: name})
	return func(err error) { finish(Event{}, err) }
}

// StartPhase logs a phase that can block and collects its timing.
func StartPhase(ctx context.Context, name string) func(error) {
	logDone := LogPhase(ctx, name)
	finish := Start(ctx, name)
	return func(err error) {
		finish(err)
		logDone(err)
	}
}

// StartStagePhase also names the phase in the stage heartbeat.
func StartStagePhase(ctx context.Context, name string) func(error) {
	logDone := LogPhase(ctx, name)
	finish := StartStage(ctx, name)
	return func(err error) {
		finish(err)
		logDone(err)
	}
}

// WithPhaseLogging opts into INFO records for authored phases. Request spans
// still go only to the trace.
func WithPhaseLogging(ctx context.Context, message string) context.Context {
	return context.WithValue(ctx, phaseLogKey{}, message)
}

// LogPhase brackets work that has no timing span, such as saving the trace.
func LogPhase(ctx context.Context, name string) func(error) {
	message, _ := ctx.Value(phaseLogKey{}).(string)
	if message == "" {
		return func(error) {}
	}
	start := time.Now()
	slog.InfoContext(ctx, message, "operation", name, "phase", "started")
	return func(err error) {
		outcome := "success"
		if err != nil {
			outcome = "failed"
		}
		slog.InfoContext(ctx, message, "operation", name, "phase", "completed", "outcome", outcome,
			"duration_ms", time.Since(start).Milliseconds())
	}
}

// StartStage observes an existing, stage-authored top-level timing span.
// Subordinate timing spans use Start or StartRequest and cannot replace it.
func StartStage(ctx context.Context, name string) func(error) {
	progress := stageprogress.From(ctx)
	if progress == nil {
		return Start(ctx, name)
	}
	progress.Part.Store(&name)
	finish := Start(ctx, name)
	return func(err error) {
		progress.Part.CompareAndSwap(&name, nil)
		finish(err)
	}
}

// MarkPart names stage work in heartbeats only. It records no timing span,
// stored timing or log line, so it suits work no stage span covers.
func MarkPart(ctx context.Context, name string) func() {
	progress := stageprogress.From(ctx)
	if progress == nil {
		return func() {}
	}
	progress.Part.Store(&name)
	return func() { progress.Part.CompareAndSwap(&name, nil) }
}

// StartRequest accepts only caller-projected safe metadata, never raw command
// arguments, request bodies or unauthored error text. The same identity appears
// on both timing events; completion may add response metadata.
func StartRequest(ctx context.Context, identity Event) func(Event, error) {
	t, _ := ctx.Value(key{}).(*Trace)
	if t == nil {
		return func(Event, error) {}
	}
	t.mu.Lock()
	recording := t.measurements != nil || t.logOnly && slog.Default().Enabled(ctx, slog.LevelDebug)
	t.mu.Unlock()
	if !recording {
		return func(Event, error) {}
	}
	start := time.Now()
	identity.Phase = "started"
	t.record(ctx, identity)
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
			// Only MAR-authored, credential-screened text is retained; an
			// unauthored failure is identified by its type alone.
			var authored reviewer.AuthoredFailure
			if errors.As(err, &authored) {
				identity.Message = reviewer.FailureMessage(err)
			}
			identity.DeadlineExceeded, identity.Cancelled = errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled)
			// A stage failure can join several dependency failures, and each field
			// here is the first in the whole tree. logctx.CauseOf reports only
			// the first dependency failure, so it would drop some of them.
			var apiErr smithy.APIError
			if errors.As(err, &apiErr) && identifier.Safe(apiErr.ErrorCode()) {
				identity.ErrorCode = apiErr.ErrorCode()
			}
			var sqlErr interface{ SQLState() string }
			if errors.As(err, &sqlErr) && identifier.Safe(sqlErr.SQLState()) {
				identity.ErrorCode = sqlErr.SQLState()
			}
			var request interface{ ServiceRequestID() string }
			if errors.As(err, &request) && identifier.Safe(request.ServiceRequestID()) {
				identity.RequestID = request.ServiceRequestID()
			}
			var status interface{ HTTPStatusCode() int }
			if errors.As(err, &status) {
				identity.HTTPStatus = status.HTTPStatusCode()
			}
		}
		t.record(ctx, identity)
	}
}

// record collects a timing event or emits a debug log.
func (t *Trace) record(ctx context.Context, event Event) {
	t.mu.Lock()
	defer t.mu.Unlock()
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
	if t.measurements != nil {
		if t.stage != "review" || len(t.measurements.Events) < 2048 {
			t.measurements.Events = append(t.measurements.Events, event)
		} else {
			t.measurements.OmittedEvents++
		}
		return
	}
	if !t.logOnly {
		return
	}
	body, err := json.Marshal(event)
	if err != nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx = logctx.With(ctx, logctx.RunID, t.runID,
		logctx.Provider, t.provider, logctx.ReviewerID, t.reviewerID, logctx.ProviderAttemptID, t.attemptID)
	slog.DebugContext(ctx, "stage_timing", "event", json.RawMessage(body))
}

// diagnosticBudgetExhausted marks the host completion reserve.
type diagnosticBudgetExhausted struct{}

func (diagnosticBudgetExhausted) Error() string {
	return "host completion reserve began before task metadata was read"
}

var errDiagnosticBudgetExhausted error = diagnosticBudgetExhausted{}
