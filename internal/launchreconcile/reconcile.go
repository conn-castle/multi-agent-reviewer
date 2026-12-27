// Package launchreconcile records provider tasks that authoritatively failed
// before the provider process started.
package launchreconcile

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-lambda-go/lambdacontext"
	"github.com/aws/aws-sdk-go-v2/aws"
	awsmiddleware "github.com/aws/aws-sdk-go-v2/aws/middleware"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
	ecrtypes "github.com/aws/aws-sdk-go-v2/service/ecr/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	marfailure "github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

const (
	maxCauseBytes = 128 << 10
	maxLaunchTry  = manifests.MaxLaunchAttempt
	probeTimeout  = 3 * time.Second
	probeAttempts = 2
	// deadlineReserve ends the handler's work this long before the Lambda
	// deadline, so a hung storage call returns a terminal ReconciliationTransient
	// and retains its failure record before the sandbox times out.
	deadlineReserve = 5 * time.Second
)

type Event struct {
	ReviewerID             string `json:"reviewer_id,omitempty"`
	RunID                  string `json:"run_id"`
	Bucket                 string `json:"bucket"`
	Provider               string `json:"provider"`
	ProviderAttemptID      string `json:"provider_attempt_id"`
	ExecutionARN           string `json:"execution_arn"`
	Error                  string `json:"error"`
	Cause                  string `json:"cause"`
	ExpectedCluster        string `json:"expected_cluster"`
	ExpectedTaskDefinition string `json:"expected_task_definition"`
	ExpectedExecutionRole  string `json:"expected_execution_role"`
	ExpectedImage          string `json:"expected_image"`
	ImageRepository        string `json:"image_repository"`
	ImageRepositoryURI     string `json:"image_repository_uri"`
	ImageDigest            string `json:"image_digest"`
	LaunchAttempt          int    `json:"launch_attempt"`
	Fixture                bool   `json:"fixture,omitempty"`
}

type Result struct {
	Status         string `json:"status"`
	LaunchAttempt  int    `json:"launch_attempt"`
	EvidencePath   string `json:"evidence_path,omitempty"`
	ManifestSHA256 string `json:"manifest_sha256,omitempty"`
}

type ECRAPI interface {
	DescribeImages(context.Context, *ecr.DescribeImagesInput, ...func(*ecr.Options)) (*ecr.DescribeImagesOutput, error)
}

type Reconciler struct {
	Store    artifacts.Store
	ECR      ECRAPI
	Now      func() time.Time
	Identity string
}

type taskCause struct {
	AvailabilityZone   string          `json:"AvailabilityZone"`
	ClusterARN         string          `json:"ClusterArn"`
	Containers         []taskContainer `json:"Containers"`
	CreatedAt          flexibleTime    `json:"CreatedAt"`
	ExecutionStoppedAt flexibleTime    `json:"ExecutionStoppedAt"`
	LaunchType         string          `json:"LaunchType"`
	PlatformVersion    string          `json:"PlatformVersion"`
	PullStartedAt      flexibleTime    `json:"PullStartedAt"`
	PullStoppedAt      flexibleTime    `json:"PullStoppedAt"`
	StartedAt          flexibleTime    `json:"StartedAt"`
	StoppingAt         flexibleTime    `json:"StoppingAt"`
	StopCode           string          `json:"StopCode"`
	StoppedAt          flexibleTime    `json:"StoppedAt"`
	StoppedReason      string          `json:"StoppedReason"`
	TaskARN            string          `json:"TaskArn"`
	TaskDefinitionARN  string          `json:"TaskDefinitionArn"`
	Overrides          taskOverrides   `json:"Overrides"`
}

type taskOverrides struct {
	ContainerOverrides []containerOverride `json:"ContainerOverrides"`
}

type containerOverride struct {
	Name        string                `json:"Name"`
	Environment []environmentOverride `json:"Environment"`
}

type environmentOverride struct {
	Name  string `json:"Name"`
	Value string `json:"Value"`
}

// causeReviewRequest mirrors the exact public container review request. Keep
// this private: the environment is used once for identity binding, then dropped.
type causeRequest struct {
	ReviewerID        string `json:"reviewer_id,omitempty"`
	RunID             string `json:"run_id"`
	Repository        string `json:"repository,omitempty"`
	PullNumber        int    `json:"pull_number,omitempty"`
	Bucket            string `json:"bucket"`
	Provider          string `json:"provider"`
	ProviderAttemptID string `json:"provider_attempt_id"`
	ProductOutcome    string `json:"product_outcome,omitempty"`
	Fixture           bool   `json:"fixture,omitempty"`
}

// NormalizationPullFailure binds a pre-start launch failure to a normalization attempt.
type NormalizationPullFailure struct {
	RunID                  string
	Bucket                 string
	Provider               string
	ReviewerID             string
	ProviderAttemptID      string
	ConsolidationAttemptID string
	ClusterARN             string
	TaskDefinitionARN      string
	Image                  string
}

// PullTaskIdentity is the immutable task identity supplied by the workflow.
type PullTaskIdentity struct {
	ClusterARN        string
	TaskDefinitionARN string
	Image             string
}

// PrestartPullRequest returns the sole host request only when ECS proves that
// this task failed before startup while pulling its image or, for transient
// errors only, fetching secrets or registry auth.
// Callers must additionally bind the request to their trusted execution input.
func PrestartPullRequest(errorName, rawCause string, expected PullTaskIdentity) (json.RawMessage, bool) {
	if errorName != "States.TaskFailed" || len(rawCause) == 0 || len(rawCause) > maxCauseBytes || expected.ClusterARN == "" || expected.TaskDefinitionARN == "" || expected.Image == "" {
		return nil, false
	}
	var task taskCause
	if json.Unmarshal([]byte(artifacts.ScreenTaskCause(rawCause)), &task) != nil || task.StopCode != "TaskFailedToStart" || !task.StartedAt.IsZero() || task.TaskARN == "" || task.CreatedAt.IsZero() || task.StoppedAt.IsZero() || task.ClusterARN != expected.ClusterARN || task.TaskDefinitionARN != expected.TaskDefinitionARN || len(task.Containers) != 1 {
		return nil, false
	}
	if !strings.Contains(task.StoppedReason, "CannotPullContainerError") && !transientInitialization(task.StoppedReason) {
		return nil, false
	}
	container := task.Containers[0]
	if container.Name != "host" || container.Image != expected.Image || container.ExitCode != nil || !container.StartedAt.IsZero() || (container.LastStatus != "STOPPED" && container.LastStatus != "PENDING") {
		return nil, false
	}
	rawRequest := ""
	for _, override := range task.Overrides.ContainerOverrides {
		for _, item := range override.Environment {
			if item.Name == "MAR_CLOUD_REQUEST" {
				if override.Name != "host" || rawRequest != "" || item.Value == "" {
					return nil, false
				}
				rawRequest = item.Value
			}
		}
	}
	if rawRequest == "" || !json.Valid([]byte(rawRequest)) {
		return nil, false
	}
	return json.RawMessage(rawRequest), true
}

var (
	initializationThrottled = regexp.MustCompile(`\b(Throttling|ThrottlingException|ThrottledException|TooManyRequestsException|RequestLimitExceeded|RequestTimeout|RequestTimeoutException): `)
	initializationRejected  = regexp.MustCompile(`(?i)\bstatus ?code: 4\d\d\b|AccessDenied|NotFound|UnrecognizedClient|InvalidSignature`)
	initializationTransient = regexp.MustCompile(`(?i)\bstatus ?code: 5\d\d\b|request send failed|send request failed|tls: |x509: |\bEOF\b|i/o timeout|handshake timeout|context deadline exceeded|connection reset`)
)

// ECS embeds the AWS SDK error in the stop reason. Throttling and request
// timeouts can be 400s, but other 4xx responses override transport hints.
func transientInitialization(reason string) bool {
	if !strings.Contains(reason, "ResourceInitializationError") || !strings.Contains(reason, "unable to pull secrets or registry auth") {
		return false
	}
	return initializationThrottled.MatchString(reason) ||
		(!initializationRejected.MatchString(reason) && initializationTransient.MatchString(reason))
}

func RetryableNormalizationPull(errorName, rawCause string, expected NormalizationPullFailure) bool {
	if expected.RunID == "" || expected.Bucket == "" || expected.Provider == "" || expected.ProviderAttemptID == "" || expected.ConsolidationAttemptID == "" {
		return false
	}
	raw, ok := PrestartPullRequest(errorName, rawCause, PullTaskIdentity{ClusterARN: expected.ClusterARN, TaskDefinitionARN: expected.TaskDefinitionARN, Image: expected.Image})
	if !ok {
		return false
	}
	var request struct {
		RunID                  string `json:"run_id"`
		Bucket                 string `json:"bucket"`
		Provider               string `json:"provider"`
		ReviewerID             string `json:"reviewer_id"`
		ProviderAttemptID      string `json:"provider_attempt_id"`
		ConsolidationAttemptID string `json:"normalization_attempt_id"`
	}
	if json.Unmarshal(raw, &request) != nil {
		return false
	}
	return request.RunID == expected.RunID && request.Bucket == expected.Bucket && request.Provider == expected.Provider && request.ReviewerID == expected.ReviewerID && request.ProviderAttemptID == expected.ProviderAttemptID && request.ConsolidationAttemptID == expected.ConsolidationAttemptID
}

type taskContainer struct {
	ContainerARN string       `json:"ContainerArn"`
	ExitCode     *int         `json:"ExitCode"`
	Image        string       `json:"Image"`
	ImageDigest  string       `json:"ImageDigest"`
	LastStatus   string       `json:"LastStatus"`
	Name         string       `json:"Name"`
	Reason       string       `json:"Reason"`
	StartedAt    flexibleTime `json:"StartedAt"`
}

type flexibleTime struct{ time.Time }

func (t *flexibleTime) UnmarshalJSON(raw []byte) error {
	if bytes.Equal(raw, []byte("null")) || bytes.Equal(raw, []byte(`""`)) {
		return nil
	}
	var text string
	if len(raw) > 0 && raw[0] == '"' {
		if err := json.Unmarshal(raw, &text); err != nil {
			return err
		}
		parsed, err := time.Parse(time.RFC3339Nano, text)
		if err != nil {
			return err
		}
		t.Time = parsed
		return nil
	}
	seconds, err := strconv.ParseFloat(string(raw), 64)
	if err != nil {
		return err
	}
	if seconds == 0 {
		return nil
	}
	// Step Functions' optimized ECS integration serializes SDK timestamps as
	// Unix milliseconds, while retained/unit fixtures commonly use RFC3339.
	if seconds > 1e11 || seconds < -1e11 {
		t.Time = time.UnixMilli(int64(seconds)).UTC()
		return nil
	}
	sec, nano := int64(seconds), int64((seconds-float64(int64(seconds)))*1e9)
	t.Time = time.Unix(sec, nano).UTC()
	return nil
}

// reconciliationFailure classifies one reconciliation failure. Phase and Code
// are stable slugs; Detail is MAR-authored constant text, never the wrapped
// cause, so it is safe to log as the specific problem.
type reconciliationFailure struct {
	Phase  string
	Code   string
	Detail string
	Err    error
}

func (e *reconciliationFailure) Error() string {
	return e.Detail
}
func (e *reconciliationFailure) Unwrap() error { return e.Err }

// FailureCode exposes the reconciler's closed failure code to the Lambda
// boundary without copying a dependency error into execution history.
func FailureCode(err error) (string, string) {
	var classified *reconciliationFailure
	if errors.As(err, &classified) {
		return classified.Code, classified.Detail
	}
	return "reconciliation_failed", "launch reconciliation failed"
}

func failure(phase, code, detail string, cause error) error {
	return &reconciliationFailure{Phase: phase, Code: code, Detail: detail, Err: cause}
}

// ReconciliationTransient identifies a transient storage failure or handler
// deadline. It is terminal for this branch; Step Functions catches it as
// unreconciled without replaying the handler.
// Lambda reports the type name as the errorType, so HandleRaw returns it
// unwrapped. Error() is MAR-authored text and allowlisted service metadata
// only, because Lambda copies it into the Step Functions Cause.
type ReconciliationTransient struct {
	Phase  string
	Code   string
	Detail string
	// Reason is retryable_storage_failure or handler_deadline.
	Reason  string
	Service artifacts.ServiceDiagnostic
	cause   error
}

func (e *ReconciliationTransient) Error() string {
	d := e.Service
	return fmt.Sprintf("%s (phase=%s code=%s reason=%s service=%s operation=%s service_code=%s http_status=%d request_id=%s transport=%s)", e.Detail, e.Phase, e.Code, e.Reason, d.Service, d.Operation, d.Code, d.HTTPStatus, d.RequestID, d.Transport)
}
func (e *ReconciliationTransient) Unwrap() error { return e.cause }

// transient returns the retryable form of err when its cause is an S3 service
// failure that can succeed on a later invocation even after the SDK spent its
// own retries: a 5xx, throttling, timeout or conditional-write conflict
// response, or a transport failure (timeout, DNS, or a connection that never
// produced a response). Transport "service" alone is not retryable: it is the
// default for every service response, including denials. Denials, validation
// and content failures are deterministic. work is the handler's context: a
// failure caused by its reserved deadline expiring is retryable whatever
// operation was in flight.
func transient(work context.Context, err error) (*ReconciliationTransient, bool) {
	d, ok := artifacts.ServiceDetails(err)
	if errors.Is(work.Err(), context.DeadlineExceeded) && errors.Is(err, context.DeadlineExceeded) {
		if !ok {
			d = artifacts.ServiceDiagnostic{Service: "unavailable", Operation: "unavailable", Code: "unavailable", RequestID: "unavailable", Transport: "timeout"}
		}
		return newTransient(err, "handler_deadline", d), true
	}
	if !ok || d.Service != "S3" {
		return nil, false
	}
	var connection *smithyhttp.RequestSendError
	retryable := d.HTTPStatus >= 500 || d.Transport == "timeout" || d.Transport == "dns" ||
		d.Transport == "service" && d.HTTPStatus == 0 && errors.As(err, &connection)
	switch d.Code {
	case "SlowDown", "Throttling", "ThrottlingException", "RequestTimeout", "InternalError", "ServiceUnavailable", "ConditionalRequestConflict":
		retryable = true
	}
	if !retryable {
		return nil, false
	}
	return newTransient(err, "retryable_storage_failure", d), true
}

func newTransient(err error, reason string, d artifacts.ServiceDiagnostic) *ReconciliationTransient {
	t := &ReconciliationTransient{Phase: "reconciliation", Code: "reconciliation_failed", Detail: "launch reconciliation failed", Reason: reason, Service: d, cause: err}
	var classified *reconciliationFailure
	if errors.As(err, &classified) {
		t.Phase, t.Code, t.Detail = classified.Phase, classified.Code, classified.Detail
	}
	return t
}

// workContext bounds the handler's work to deadlineReserve before the Lambda
// deadline, leaving time to retain the failure record and return the typed
// error. Without a deadline (direct callers) it only adds cancellation.
func workContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if deadline, ok := ctx.Deadline(); ok {
		return context.WithDeadline(ctx, deadline.Add(-deadlineReserve))
	}
	return context.WithCancel(ctx)
}

// outcome explains a successful reconciliation for its log record. Reason is a
// stable slug; probe is the retained ECR probe when launch evidence exists.
type outcome struct {
	reason string
	probe  *manifests.ProviderLaunchECRProbe
}

// retainedFailure records the workflow failure, its MAR-authored detail, and
// the reviewer instance in provider-reconciliation-failure.v2.
type retainedFailure struct {
	SchemaVersion     string                      `json:"schema_version"`
	WorkflowError     string                      `json:"workflow_error"`
	RecordedAt        string                      `json:"recorded_at"`
	RunID             string                      `json:"run_id,omitempty"`
	ReviewerID        string                      `json:"reviewer_id,omitempty"`
	Provider          string                      `json:"provider,omitempty"`
	ProviderAttemptID string                      `json:"provider_attempt_id,omitempty"`
	LaunchAttempt     int                         `json:"launch_attempt"`
	ExecutionARN      string                      `json:"execution_arn,omitempty"`
	CorrelationID     string                      `json:"correlation_id"`
	Path              string                      `json:"path,omitempty"`
	Phase             string                      `json:"phase"`
	Code              string                      `json:"code"`
	Detail            string                      `json:"detail"`
	Service           artifacts.ServiceDiagnostic `json:"service"`
}

// HandleRaw rejects unknown invocation fields before interpreting the trusted
// Step Functions failure payload. Every invocation emits one structured log
// record: provider_launch_reconciliation on success, otherwise
// provider_reconciliation_failure. Retryable storage failures, and work cut
// off by the reserved handler deadline, are returned as an unwrapped
// *ReconciliationTransient; every other failure is deterministic.
func (r Reconciler) HandleRaw(ctx context.Context, raw json.RawMessage) (Result, error) {
	var decoded statedEvent
	if err := manifests.DecodeJSON(raw, &decoded); err != nil {
		identity, detail := rejectedRequest(raw)
		err = failure("request", "invalid_request", detail, nil)
		r.recordFailure(ctx, identity, err, nil)
		return Result{}, err
	}
	event := decoded.Event
	event.LaunchAttempt = decoded.LaunchAttempt.value
	// Records logged by shared code (service_failure) join this invocation.
	// Only screened identifiers are attached; handle validates the event.
	ctx = logctx.With(ctx, "run_id", safeID(event.RunID), "reviewer_id", safeReviewer(event), "provider", safeProvider(event.Provider),
		logctx.ProviderAttemptID, safeID(event.ProviderAttemptID), "execution_arn", safeExecution(event.ExecutionARN))
	// Every record of this invocation carries the launch attempt through ctx,
	// but only for an event that validates and states it: 0 is the first
	// launch, while a missing field also decodes as 0. handle validates again.
	if validateEvent(event) == nil && decoded.LaunchAttempt.stated {
		ctx = logctx.With(ctx, logctx.LaunchAttempt, event.LaunchAttempt)
	}
	ctx = logctx.ReviewExecution(ctx, event.ExecutionARN)
	work, cancel := workContext(ctx)
	defer cancel()
	result, done, err := r.handle(work, event)
	if err != nil {
		t, retryable := transient(work, err)
		// The failure record uses ctx: work may already have expired.
		r.recordFailure(ctx, event, err, t)
		if retryable {
			return Result{}, t
		}
		return result, err
	}
	logOutcome(ctx, event, result, done)
	return result, nil
}

// statedEvent is the strict decode of an Event that also records whether the
// request stated launch_attempt. Its field shadows Event.LaunchAttempt, so the
// value used and the logged value come from the same decode.
type statedEvent struct {
	Event
	LaunchAttempt statedAttempt `json:"launch_attempt"`
}

type statedAttempt struct {
	value  int
	stated bool
}

// UnmarshalJSON decodes like an int field: null leaves the value unchanged.
func (a *statedAttempt) UnmarshalJSON(data []byte) error {
	if string(data) == "null" {
		return nil
	}
	if err := json.Unmarshal(data, &a.value); err != nil {
		return err
	}
	a.stated = true
	return nil
}

// rejectedRequest leniently recovers the identity fields of a request that
// failed strict decoding, so its failure record stays correlated (recordFailure
// screens every field), and names the decode problem class without its text.
func rejectedRequest(raw []byte) (Event, string) {
	var identity Event
	if len(raw) > artifacts.MaxManifestBytes {
		return Event{}, "launch reconciliation request exceeds the size limit"
	}
	err := json.Unmarshal(raw, &identity)
	var typeErr *json.UnmarshalTypeError
	switch {
	case errors.As(err, &typeErr) && typeErr.Field != "":
		return identity, "launch reconciliation request has a field of the wrong type"
	case err != nil:
		return Event{}, "launch reconciliation request is not one JSON object"
	default:
		return identity, "launch reconciliation request has an unknown field"
	}
}

func (r Reconciler) Handle(ctx context.Context, event Event) (Result, error) {
	result, _, err := r.handle(ctx, event)
	return result, err
}

func (r Reconciler) handle(ctx context.Context, event Event) (Result, outcome, error) {
	if err := validateEvent(event); err != nil {
		return Result{}, outcome{}, err
	}
	loaded, err := stage.LoadRunManifest(ctx, r.Store, event.Bucket, event.RunID)
	if err != nil {
		// A storage failure may be transient; a manifest that was read but
		// failed validation is deterministic and names the failed check.
		if _, service := artifacts.ServiceDetails(err); reviewer.Classify(err) == reviewer.ArtifactTransfer || service ||
			errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			return Result{}, outcome{}, failure("canonical_run", "run_manifest_read_failed", "canonical run manifest could not be verified", err)
		}
		detail := marfailure.Message(err)
		if detail == "" {
			detail = "canonical run manifest is invalid"
		}
		// The cause is not kept: its text is not guaranteed MAR-authored.
		return Result{}, outcome{}, failure("canonical_run", "run_manifest_invalid", detail, nil)
	}
	if !contains(loaded.Manifest.ReviewerIDs(), manifests.ReviewerKey(event.Provider, event.ReviewerID)) {
		return Result{}, outcome{}, failure("canonical_run", "unselected_provider", "provider is not selected by the canonical run manifest", nil)
	}
	if loaded.Manifest.Settings != nil {
		item, ok := loaded.Manifest.Settings.Settings.FindInstance(manifests.ReviewerKey(event.Provider, event.ReviewerID))
		if !ok || item.Provider != event.Provider {
			return Result{}, outcome{}, failure("canonical_run", "provider_mismatch", "reviewer provider differs from frozen run settings", nil)
		}
	}
	reviewerKey := manifests.ReviewerKey(event.Provider, event.ReviewerID)
	step := manifests.ReviewPrefix(event.Provider, reviewerKey, event.ProviderAttemptID)
	resultKey, _ := artifacts.RunKey(event.RunID, manifests.ReviewResultPath(event.Provider, reviewerKey, event.ProviderAttemptID))
	id := stage.ProviderAttemptIdentity{Provider: event.Provider, ReviewerID: event.ReviewerID, AttemptID: event.ProviderAttemptID}
	existing, err := stage.LoadProviderManifest(ctx, r.Store, event.Bucket, event.RunID, id)
	if errors.Is(err, stage.ErrInvalidProviderCommit) {
		return Result{}, outcome{}, failure("provider_manifest_validation", "invalid_existing_manifest", "existing provider completion manifest is invalid", nil)
	}
	if err != nil && !errors.Is(err, stage.ErrMissing) {
		return Result{}, outcome{}, failure("provider_manifest_existence", "existence_check_failed", "provider completion existence check failed", err)
	}
	if err == nil {
		m := existing.Manifest
		model, reasoning, selectionErr := selection(loaded.Manifest, manifests.ReviewerKey(event.Provider, event.ReviewerID))
		// Before consuming the snapshot, the host cannot assert its digest or
		// frozen model selection. Such a failed completion is still canonical.
		snapshotMatches := m.UnverifiedInput() || (m.Input.RunManifestPath == "run-manifest.json" &&
			m.Input.RunManifestSHA256 == loaded.SHA256 && m.Input.RunManifestSizeBytes == loaded.Size &&
			m.Model == model && m.Reasoning == reasoning)
		if selectionErr != nil || !snapshotMatches {
			return Result{}, outcome{}, failure("provider_manifest_validation", "invalid_existing_manifest", "existing provider completion manifest is invalid", nil)
		}
		if m.RecordedBy == "orchestration" {
			if err := verifyLaunchReference(ctx, r.Store, event.Bucket, event.RunID, m); err != nil {
				return Result{}, outcome{}, err
			}
		}
		return Result{Status: "recorded", LaunchAttempt: event.LaunchAttempt, ManifestSHA256: existing.ManifestSHA256}, outcome{reason: "existing_completion"}, nil
	}
	// A committed native outcome is canonical even when its process exited
	// unsuccessfully. Pre-start proof is required only to retry or create an
	// orchestration outcome for an absent completion marker.
	cause, failures, err := authoritativeCause(event)
	if err != nil {
		if retryableLaunchAPIError(event) {
			if event.LaunchAttempt < maxLaunchTry {
				return Result{Status: "retry", LaunchAttempt: event.LaunchAttempt + 1}, outcome{reason: "bare_ecs_api_error"}, nil
			}
			// No task or placement evidence exists, so no launch_failed outcome
			// can be proven; the branch stays unreconciled.
			return Result{}, outcome{}, failure("launch_evidence", "launch_api_retries_exhausted", "ECS RunTask API failure persisted through the final launch attempt", nil)
		}
		return Result{}, outcome{}, err
	}
	ctx = logctx.With(ctx, logctx.TaskARN, logctx.LogTaskARN(cause.TaskARN))
	now := r.now()
	evidencePath := step + "/evidence/launch/" + strconv.Itoa(event.LaunchAttempt) + ".json"
	evidenceKey, _ := artifacts.RunKey(event.RunID, evidencePath)
	evidenceRaw, err := r.loadOrCreateEvidence(ctx, event, cause, failures, now, evidenceKey)
	if err != nil {
		return Result{}, outcome{}, err
	}
	evidenceSize, evidenceSHA := artifacts.HashBytes(evidenceRaw)
	var retained manifests.ProviderLaunchEvidence
	if err := manifests.DecodeJSON(evidenceRaw, &retained); err != nil {
		return Result{}, outcome{}, failure("launch_evidence_validation", "invalid_retained_evidence", "retained launch evidence is invalid", nil)
	}
	if retained.Retryable && event.LaunchAttempt < maxLaunchTry {
		_, _, retryCode := retryDecision(cause, failures, retained.ECRProbe)
		return Result{Status: "retry", LaunchAttempt: event.LaunchAttempt + 1, EvidencePath: evidencePath}, outcome{reason: retryCode, probe: &retained.ECRProbe}, nil
	}
	done := outcome{reason: "not_retryable", probe: &retained.ECRProbe}
	if retained.Retryable {
		done.reason = "final_attempt"
	}
	model, reasoning, err := selection(loaded.Manifest, manifests.ReviewerKey(event.Provider, event.ReviewerID))
	if err != nil {
		return Result{}, outcome{}, failure("canonical_run", "selection_failed", "frozen reviewer selection could not be resolved", err)
	}
	started, stopped := now, now
	if len(failures) == 0 {
		started, stopped = cause.CreatedAt.Time, cause.StoppedAt.Time
	}
	manifest := manifests.ProviderAttempt{
		ReviewerID:    event.ReviewerID,
		SchemaVersion: manifests.ProviderAttemptSchema, RunID: event.RunID, ProviderAttemptID: event.ProviderAttemptID, Provider: event.Provider,
		Input: manifests.InputIdentity{RunManifestPath: "run-manifest.json", RunManifestSHA256: loaded.SHA256, RunManifestSizeBytes: loaded.Size},
		Model: model, Reasoning: reasoning, Outcome: "failed", Classification: string(reviewer.LaunchFailed),
		Failure:   "the review task stopped before the reviewer could start; check the task and its logs in AWS",
		StartedAt: started.UTC().Format(time.RFC3339Nano), CompletedAt: stopped.UTC().Format(time.RFC3339Nano), ElapsedMS: max(0, stopped.Sub(started).Milliseconds()),
		CheckoutIntegrity: "unknown", RecordedBy: "orchestration",
		LaunchEvidence: &manifests.LinkedObject{Path: evidencePath, SizeBytes: evidenceSize, SHA256: evidenceSHA},
	}
	if loaded.Manifest.Settings != nil {
		item, _ := loaded.Manifest.Settings.Settings.FindInstance(manifests.ReviewerKey(event.Provider, event.ReviewerID))
		manifest.ReviewerLabel, manifest.ReviewIntensity = item.Label, item.ReviewIntensity
	}
	manifestRaw, err := manifests.EncodeReviewResult(manifests.ReviewResult{Manifest: manifest, Measurements: telemetry.UnstartedMeasurements()})
	if err != nil {
		return Result{}, outcome{}, failure("provider_manifest_encoding", "encoding_failed", "orchestration provider manifest could not be encoded", err)
	}
	logctx.Phase(ctx, "commit_launch_failure_manifest")
	if err := putCanonical(ctx, r.Store, event.Bucket, resultKey, manifestRaw, "application/gzip"); err != nil {
		return Result{}, outcome{}, err
	}
	_, manifestSHA := artifacts.HashBytes(manifestRaw)
	return Result{Status: "recorded", LaunchAttempt: event.LaunchAttempt, EvidencePath: evidencePath, ManifestSHA256: manifestSHA}, done, nil
}

// logOutcome records completed launch reconciliation. A retained launch
// failure is a Warning because the review can continue with other providers.
func logOutcome(ctx context.Context, event Event, result Result, done outcome) {
	level := slog.LevelDebug
	if result.Status == "recorded" && done.reason != "existing_completion" {
		level = slog.LevelWarn
	}
	attrs := []any{"status", result.Status, "reason", done.reason, "run_id", event.RunID,
		"reviewer_id", manifests.ReviewerKey(event.Provider, event.ReviewerID), "provider", event.Provider,
		logctx.ProviderAttemptID, event.ProviderAttemptID,
		"execution_arn", event.ExecutionARN, "workflow_error", diagnosticOrUnavailable(event.Error, 128)}
	if result.Status == "retry" {
		attrs = append(attrs, "next_launch_attempt", result.LaunchAttempt)
	}
	if result.EvidencePath != "" {
		attrs = append(attrs, "evidence_path", result.EvidencePath)
	}
	if result.ManifestSHA256 != "" {
		attrs = append(attrs, "manifest_sha256", result.ManifestSHA256)
	}
	if done.probe != nil {
		attrs = append(attrs, slog.Any("ecr_probe", *done.probe))
	}
	slog.Log(ctx, level, "provider_launch_reconciliation", attrs...)
}

func lambdaRequestID(ctx context.Context) (string, bool) {
	if lc, ok := lambdacontext.FromContext(ctx); ok && safeCorrelation(lc.AwsRequestID) {
		return lc.AwsRequestID, true
	}
	return "", false
}

// recordFailure logs and retains one failed invocation at ERROR. t describes
// a transient failure, or is nil when the failure is deterministic; both are
// terminal for the branch.
func (r Reconciler) recordFailure(ctx context.Context, event Event, runErr error, t *ReconciliationTransient) {
	phase, code, detail := "reconciliation", "reconciliation_failed", "launch reconciliation failed"
	var classified *reconciliationFailure
	if errors.As(runErr, &classified) {
		phase, code, detail = classified.Phase, classified.Code, classified.Detail
	}
	correlation := "unavailable"
	requestID, fromLambda := lambdaRequestID(ctx)
	if fromLambda {
		correlation = requestID
	} else if generated, err := artifacts.NewID(); err == nil {
		correlation = generated
	}
	service, ok := artifacts.ServiceDetails(runErr)
	if t != nil {
		service = t.Service
	} else if !ok {
		service = artifacts.ServiceDiagnostic{Service: "unavailable", Operation: "unavailable", Code: "unavailable", RequestID: "unavailable", Transport: "unavailable"}
	}
	retryable := t != nil
	record := retainedFailure{
		SchemaVersion: "provider-reconciliation-failure.v2", RecordedAt: r.now().Format(time.RFC3339Nano),
		WorkflowError: diagnosticOrUnavailable(event.Error, 128),
		RunID:         safeID(event.RunID), Provider: safeProvider(event.Provider), ProviderAttemptID: safeID(event.ProviderAttemptID),
		LaunchAttempt: event.LaunchAttempt, ExecutionARN: safeExecution(event.ExecutionARN), CorrelationID: correlation,
		ReviewerID: safeReviewer(event), Phase: phase, Code: code, Detail: detail, Service: service,
	}
	if record.RunID != "" && record.ReviewerID != "" && record.ProviderAttemptID != "" && correlation != "unavailable" && record.LaunchAttempt >= 0 && record.LaunchAttempt <= maxLaunchTry {
		record.Path = manifests.ReviewPrefix(record.Provider, record.ReviewerID, record.ProviderAttemptID) + "/evidence/reconciliation-failures/" + strconv.Itoa(record.LaunchAttempt) + "-" + correlation + ".json"
	}
	attrs := []any{"run_id", record.RunID, "reviewer_id", safeReviewer(event), "provider", record.Provider,
		logctx.ProviderAttemptID, record.ProviderAttemptID,
		"execution_arn", record.ExecutionARN, "correlation_id", correlation, "workflow_error", record.WorkflowError}
	body, marshalErr := json.Marshal(record)
	if marshalErr != nil {
		slog.ErrorContext(ctx, "provider_reconciliation_failure", append(attrs, "phase", "diagnostic_encoding", "code", "encoding_failed",
			"detail", "reconciliation failure diagnostic could not be encoded", "original_phase", phase, "original_code", code)...)
		return
	}
	failureAttrs := append(attrs, "phase", phase, "code", code, "detail", detail,
		"retryable", retryable, "path", record.Path, service.LogAttr())
	if retryable {
		failureAttrs = append(failureAttrs, "reason", t.Reason)
	}
	slog.ErrorContext(ctx, "provider_reconciliation_failure", failureAttrs...)
	if record.Path == "" || r.Store == nil || !artifacts.ValidBucket(event.Bucket) {
		return
	}
	key, keyErr := artifacts.RunKey(record.RunID, record.Path)
	if keyErr != nil {
		return
	}
	size, sum := artifacts.HashBytes(body)
	if err := r.Store.PutImmutable(ctx, event.Bucket, key, bytes.NewReader(body), size, sum, "application/json"); err != nil {
		persistence, found := artifacts.ServiceDetails(err)
		if !found {
			persistence = artifacts.ServiceDiagnostic{Service: "unavailable", Operation: "unavailable", Code: "unavailable", RequestID: "unavailable", Transport: "unavailable"}
		}
		slog.ErrorContext(ctx, "provider_reconciliation_diagnostic_persistence_failed", append(attrs, "phase", "diagnostic_persistence", "code", "write_failed",
			"detail", "reconciliation failure diagnostic could not be retained", "original_phase", phase, "original_code", code,
			"path", record.Path, "error_type", fmt.Sprintf("%T", err), persistence.LogAttr())...)
	}
}

func (r Reconciler) now() time.Time {
	if r.Now != nil {
		return r.Now().UTC()
	}
	return time.Now().UTC()
}

func safeID(value string) string {
	if artifacts.ValidID(value) {
		return value
	}
	return ""
}

func safeProvider(value string) string {
	if _, err := reviewer.SelectIDs([]string{value}); err == nil {
		return value
	}
	return ""
}

func safeExecution(value string) string {
	if strings.HasPrefix(value, "arn:") && safe(value, 2048) {
		return value
	}
	return ""
}

// safeReviewer is the event's reviewer key only when every part is valid.
func safeReviewer(e Event) string {
	provider := safeProvider(e.Provider)
	if provider == "" || e.ReviewerID != "" && !reviewsettings.ValidInstanceID(e.ReviewerID) {
		return ""
	}
	return manifests.ReviewerKey(provider, e.ReviewerID)
}

func safeCorrelation(value string) bool {
	return value != "" && len(value) <= 128 && strings.IndexFunc(value, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-')
	}) < 0
}

func (r Reconciler) loadOrCreateEvidence(ctx context.Context, event Event, cause taskCause, failures []manifests.ProviderLaunchFailure, now time.Time, key string) ([]byte, error) {
	if existing, found, err := readExisting(ctx, r.Store, event.Bucket, key, artifacts.MaxManifestBytes); err != nil {
		return nil, failure("launch_evidence_existence", "existence_check_failed", "launch evidence existence check failed", err)
	} else if found {
		if problem := existingEvidenceProblem(existing, event, cause, failures); problem != "" {
			return nil, failure("launch_evidence_validation", "invalid_existing_evidence", problem, nil)
		}
		return existing, nil
	}
	evidence := makeEvidence(event, cause, failures, r.probe(ctx, event, now), now)
	raw, err := json.MarshalIndent(evidence, "", "  ")
	if err != nil {
		return nil, failure("launch_evidence_encoding", "encoding_failed", "launch evidence could not be encoded", nil)
	}
	raw = append(raw, '\n')
	size, sum := artifacts.HashBytes(raw)
	logctx.Phase(ctx, "commit_launch_evidence")
	err = r.Store.PutImmutable(ctx, event.Bucket, key, bytes.NewReader(raw), size, sum, "application/json")
	if err == nil {
		return raw, nil
	}
	if !errors.Is(err, artifacts.ErrAlreadyExists) {
		return nil, failure("launch_evidence_persistence", "evidence_write_failed", "launch evidence could not be retained", err)
	}
	existing, found, readErr := readExisting(ctx, r.Store, event.Bucket, key, artifacts.MaxManifestBytes)
	if readErr != nil || !found {
		return nil, failure("launch_evidence_persistence", "conflict_verification_failed", "launch evidence conflict could not be verified", readErr)
	}
	if problem := existingEvidenceProblem(existing, event, cause, failures); problem != "" {
		return nil, failure("launch_evidence_validation", "conflicting_existing_evidence", problem, nil)
	}
	return existing, nil
}

// existingEvidenceProblem returns "" when retained evidence matches this
// terminal task, otherwise a MAR-authored description of the mismatch.
func existingEvidenceProblem(raw []byte, event Event, cause taskCause, failures []manifests.ProviderLaunchFailure) string {
	const conflict = "existing launch evidence conflicts with the terminal task"
	var evidence manifests.ProviderLaunchEvidence
	if err := manifests.DecodeJSON(raw, &evidence); err != nil {
		return "existing launch evidence is invalid"
	}
	retryable, retryReason, _ := retryDecision(cause, failures, evidence.ECRProbe)
	if evidence.SchemaVersion != manifests.LaunchEvidenceSchema || evidence.RunID != event.RunID || evidence.Provider != event.Provider || evidence.ProviderAttemptID != event.ProviderAttemptID || evidence.LaunchAttempt != event.LaunchAttempt || evidence.ExecutionARN != event.ExecutionARN || evidence.Error != event.Error || evidence.OriginalRequestID != "unavailable" || evidence.ExpectedCluster != event.ExpectedCluster || evidence.ExpectedTaskDefinition != event.ExpectedTaskDefinition || evidence.ExpectedExecutionRole != event.ExpectedExecutionRole || evidence.ExpectedImage != event.ExpectedImage || evidence.Retryable != retryable || evidence.RetryReason != retryReason {
		return conflict
	}
	if len(failures) > 0 {
		if evidence.Task != nil || !sameFailures(evidence.Failures, failures) {
			return conflict
		}
		return ""
	}
	if evidence.Task == nil || len(cause.Containers) != 1 {
		return conflict
	}
	c := cause.Containers[0]
	if evidence.Task.TaskARN != cause.TaskARN || evidence.Task.TaskDefinitionARN != cause.TaskDefinitionARN || evidence.Task.ClusterARN != cause.ClusterARN || evidence.Task.StopCode != cause.StopCode || evidence.Task.StoppedAt != stamp(cause.StoppedAt) || evidence.Task.ContainerImage != c.Image {
		return conflict
	}
	return ""
}

func validateEvent(e Event) error {
	if !artifacts.ValidID(e.RunID) || !artifacts.ValidID(e.ProviderAttemptID) || !reviewsettings.Known(e.Provider) || !artifacts.ValidBucket(e.Bucket) || e.LaunchAttempt < 0 || e.LaunchAttempt > maxLaunchTry || !safe(e.ExecutionARN, 2048) {
		return failure("request", "invalid_identity", "launch reconciliation identity is invalid", nil)
	}
	// safe rejects empty values.
	if !safe(e.ExpectedCluster, 2048) || !safe(e.ExpectedTaskDefinition, 2048) || !safe(e.ExpectedExecutionRole, 2048) {
		return failure("request", "invalid_launch_configuration", "launch reconciliation expected launch configuration is invalid", nil)
	}
	if !safe(e.ExpectedImage, 2048) || !safe(e.ImageRepository, 256) || !safe(e.ImageRepositoryURI, 2048) || !strings.HasPrefix(e.ImageDigest, "sha256:") || !artifacts.ValidSHA256(strings.TrimPrefix(e.ImageDigest, "sha256:")) || e.ExpectedImage != e.ImageRepositoryURI+"@"+e.ImageDigest {
		return failure("request", "invalid_image_evidence", "launch reconciliation image evidence is invalid", nil)
	}
	return nil
}

func launchErrorName(name string) bool {
	switch name {
	case "States.TaskFailed", "AmazonECS.Unknown", "ECS.AmazonECSException":
		return true
	default:
		return false
	}
}

// retryableLaunchAPIError is a bare ECS RunTask API failure within
// maxCauseBytes. Remaining outer launches may retry it without inventing a
// launch_failed outcome. Plaintext and JSON API envelopes without task or
// Failures identity retry. Oversized causes, JSON scalars, malformed object or
// array text, and structured task/Failures documents stay unreconciled.
func retryableLaunchAPIError(e Event) bool {
	if e.Error != "ECS.ServerException" && e.Error != "ECS.AmazonECSException" || len(e.Cause) > maxCauseBytes {
		return false
	}
	trimmed := strings.TrimSpace(e.Cause)
	if trimmed == "" {
		return true
	}
	switch trimmed[0] {
	case '{':
		var obj map[string]json.RawMessage
		if json.Unmarshal([]byte(trimmed), &obj) != nil {
			return false
		}
		for key := range obj {
			switch strings.ToLower(key) {
			case "taskarn", "stopcode", "clusterarn", "containers", "failures":
				return false
			}
		}
		return true
	case '[', '"':
		return false
	case 't', 'f', 'n', '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		return !json.Valid([]byte(trimmed))
	default:
		return true
	}
}

// authoritativeCause proves a pre-start task failure bound to this attempt.
// Each rejection is classified in phase launch_evidence with a distinct code.
func authoritativeCause(e Event) (taskCause, []manifests.ProviderLaunchFailure, error) {
	const phase = "launch_evidence"
	if !launchErrorName(e.Error) {
		return taskCause{}, nil, failure(phase, "non_launch_error", "workflow error is not a task launch failure", nil)
	}
	if len(e.Cause) == 0 || len(e.Cause) > maxCauseBytes {
		return taskCause{}, nil, failure(phase, "malformed_cause", "terminal task cause is empty or oversized", nil)
	}
	raw := []byte(artifacts.ScreenTaskCause(e.Cause))
	if e.Error != "States.TaskFailed" {
		if failures, ok, err := parseECSFailures(raw); err != nil {
			return taskCause{}, nil, failure(phase, "malformed_failures", "terminal task cause Failures are malformed", nil)
		} else if ok {
			return taskCause{}, failures, nil
		}
	}
	var cause taskCause
	if err := json.Unmarshal(raw, &cause); err != nil {
		return taskCause{}, nil, failure(phase, "malformed_cause", "terminal task cause is malformed", nil)
	}
	if cause.TaskARN == "" || cause.StoppedAt.IsZero() || cause.CreatedAt.IsZero() || len(cause.Containers) != 1 || !safe(cause.TaskARN, 2048) || !safe(cause.StoppedReason, 2048) {
		return taskCause{}, nil, failure(phase, "malformed_cause", "terminal task cause is incomplete or unsafe", nil)
	}
	c := cause.Containers[0]
	if c.Reason != "" && !safe(c.Reason, 2048) {
		return taskCause{}, nil, failure(phase, "malformed_cause", "terminal task cause is incomplete or unsafe", nil)
	}
	if cause.StopCode != "TaskFailedToStart" || !cause.StartedAt.IsZero() || c.ExitCode != nil || !c.StartedAt.IsZero() || (c.LastStatus != "STOPPED" && c.LastStatus != "PENDING") {
		return taskCause{}, nil, failure(phase, "task_started", "terminal task cause does not prove a pre-start failure", nil)
	}
	if cause.TaskDefinitionARN != e.ExpectedTaskDefinition || cause.ClusterARN != e.ExpectedCluster || c.Name != "host" || c.Image != e.ExpectedImage {
		return taskCause{}, nil, failure(phase, "cause_identity_mismatch", "terminal task cause does not match the expected task", nil)
	}
	request, err := causeReviewRequest(cause)
	if err != nil {
		return taskCause{}, nil, err
	}
	if request.RunID != e.RunID || request.Bucket != e.Bucket || request.Provider != e.Provider || manifests.ReviewerKey(request.Provider, request.ReviewerID) != manifests.ReviewerKey(e.Provider, e.ReviewerID) || request.ProviderAttemptID != e.ProviderAttemptID {
		return taskCause{}, nil, failure(phase, "cause_identity_mismatch", "terminal task cause does not match the provider attempt", nil)
	}
	return cause, nil, nil
}

func parseECSFailures(raw []byte) ([]manifests.ProviderLaunchFailure, bool, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err == nil {
		for _, key := range []string{"Failures", "failures"} {
			if item, ok := obj[key]; ok {
				failures, err := decodeFailureList(item)
				if err != nil {
					return nil, false, err
				}
				return failures, true, nil
			}
		}
		return nil, false, nil
	}
	if trimmed := bytes.TrimSpace(raw); len(trimmed) > 0 && trimmed[0] == '[' {
		failures, err := decodeFailureList(raw)
		if err != nil {
			return nil, false, err
		}
		return failures, true, nil
	}
	return nil, false, nil
}

func decodeFailureList(raw []byte) ([]manifests.ProviderLaunchFailure, error) {
	var items []map[string]any
	if err := json.Unmarshal(raw, &items); err != nil || len(items) == 0 || len(items) > 16 {
		return nil, fmt.Errorf("terminal task cause is malformed")
	}
	out := make([]manifests.ProviderLaunchFailure, 0, len(items))
	for _, item := range items {
		failure := manifests.ProviderLaunchFailure{
			ARN:    stringField(item, "arn", "Arn", "ARN"),
			Reason: stringField(item, "reason", "Reason"),
			Detail: stringField(item, "detail", "Detail"),
		}
		if failure.Reason == "" || !safe(failure.Reason, 2048) || failure.ARN != "" && !safe(failure.ARN, 2048) || failure.Detail != "" && !safe(failure.Detail, 2048) {
			return nil, fmt.Errorf("terminal task cause is malformed")
		}
		out = append(out, failure)
	}
	return out, nil
}

func stringField(m map[string]any, keys ...string) string {
	for _, key := range keys {
		if value, ok := m[key].(string); ok {
			return value
		}
	}
	return ""
}

func causeReviewRequest(cause taskCause) (causeRequest, error) {
	const phase = "launch_evidence"
	var raw string
	for _, override := range cause.Overrides.ContainerOverrides {
		for _, environment := range override.Environment {
			if environment.Name != "MAR_CLOUD_REQUEST" {
				continue
			}
			if override.Name != "host" || raw != "" || environment.Value == "" {
				return causeRequest{}, failure(phase, "cause_request_ambiguous", "terminal task cause request is ambiguous", nil)
			}
			raw = environment.Value
		}
	}
	if raw == "" {
		return causeRequest{}, failure(phase, "cause_request_missing", "terminal task cause request is missing", nil)
	}
	var request causeRequest
	if err := manifests.DecodeJSON([]byte(raw), &request); err != nil {
		return causeRequest{}, failure(phase, "cause_request_invalid", "terminal task cause request is invalid", nil)
	}
	return request, nil
}

func (r Reconciler) probe(ctx context.Context, e Event, at time.Time) manifests.ProviderLaunchECRProbe {
	identity := r.Identity
	if !safe(identity, 2048) {
		identity = "unavailable"
	}
	p := manifests.ProviderLaunchECRProbe{At: at.Format(time.RFC3339Nano), Identity: identity, Status: "error", RequestID: "unavailable"}
	started := time.Now()
	if r.ECR == nil {
		p.ErrorCode = "unavailable"
		return p
	}
	probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	logctx.Phase(ctx, "probe_provider_registry")
	out, err := r.ECR.DescribeImages(probeCtx, &ecr.DescribeImagesInput{RepositoryName: aws.String(e.ImageRepository), ImageIds: []ecrtypes.ImageIdentifier{{ImageDigest: aws.String(e.ImageDigest)}}}, func(options *ecr.Options) {
		options.RetryMaxAttempts = probeAttempts
	})
	p.LatencyMS = max(0, time.Since(started).Milliseconds())
	if err != nil {
		p.ErrorCode, p.HTTPStatus, p.RequestID = apiMetadata(err)
		if p.ErrorCode == "ImageNotFoundException" {
			p.Status = "not_found"
		}
		return p
	}
	if out == nil {
		p.ErrorCode = "invalid_response"
		return p
	}
	if id, ok := awsmiddleware.GetRequestIDMetadata(out.ResultMetadata); ok && safe(id, 128) {
		p.RequestID = id
	}
	if len(out.ImageDetails) == 0 {
		p.Status = "not_found"
		return p
	}
	if len(out.ImageDetails) == 1 && aws.ToString(out.ImageDetails[0].ImageDigest) == e.ImageDigest {
		p.Status, p.Digest = "found", e.ImageDigest
		return p
	}
	p.ErrorCode = "invalid_response"
	return p
}

func verifyLaunchReference(ctx context.Context, store artifacts.Store, bucket, runID string, manifest manifests.ProviderAttempt) error {
	const phase, code = "launch_evidence_verification", "verify_failed"
	var body bytes.Buffer
	key, err := artifacts.RunKey(runID, manifest.LaunchEvidence.Path)
	if err != nil {
		return failure(phase, code, "provider launch evidence identity is invalid", nil)
	}
	if err := store.GetVerified(ctx, bucket, key, &body, manifest.LaunchEvidence.SizeBytes, manifest.LaunchEvidence.SHA256); err != nil {
		return failure(phase, code, "provider launch evidence could not be verified", err)
	}
	if err := manifests.VerifyProviderLaunchEvidence(body.Bytes(), manifest); err != nil {
		return failure(phase, code, "provider launch evidence does not match its completion manifest", err)
	}
	return nil
}

func makeEvidence(e Event, cause taskCause, failures []manifests.ProviderLaunchFailure, probe manifests.ProviderLaunchECRProbe, now time.Time) manifests.ProviderLaunchEvidence {
	retryable, retryReason, _ := retryDecision(cause, failures, probe)
	evidence := manifests.ProviderLaunchEvidence{
		SchemaVersion:          manifests.LaunchEvidenceSchema,
		RecordedAt:             now.Format(time.RFC3339Nano),
		RunID:                  e.RunID,
		Provider:               e.Provider,
		ProviderAttemptID:      e.ProviderAttemptID,
		LaunchAttempt:          e.LaunchAttempt,
		ExecutionARN:           e.ExecutionARN,
		Error:                  e.Error,
		OriginalRequestID:      "unavailable",
		ExpectedCluster:        e.ExpectedCluster,
		ExpectedTaskDefinition: e.ExpectedTaskDefinition,
		ExpectedExecutionRole:  e.ExpectedExecutionRole,
		ExpectedImage:          e.ExpectedImage,
		ECRProbe:               probe,
		Retryable:              retryable,
		RetryReason:            retryReason,
	}
	if len(failures) > 0 {
		evidence.Failures = failures
		return evidence
	}
	c := cause.Containers[0]
	evidence.Task = &manifests.ProviderLaunchTask{
		TaskARN:              cause.TaskARN,
		TaskDefinitionARN:    cause.TaskDefinitionARN,
		ClusterARN:           cause.ClusterARN,
		AvailabilityZone:     safeOrUnavailable(cause.AvailabilityZone, 128),
		LaunchType:           safeOrUnavailable(cause.LaunchType, 64),
		PlatformVersion:      safeOrUnavailable(cause.PlatformVersion, 64),
		CreatedAt:            stamp(cause.CreatedAt),
		PullStartedAt:        stamp(cause.PullStartedAt),
		PullStoppedAt:        stamp(cause.PullStoppedAt),
		ExecutionStoppedAt:   stamp(cause.ExecutionStoppedAt),
		StartedAt:            stampOrUnavailable(cause.StartedAt),
		StoppingAt:           stamp(cause.StoppingAt),
		StoppedAt:            stamp(cause.StoppedAt),
		StopCode:             cause.StopCode,
		StoppedReason:        safeOrUnavailable(cause.StoppedReason, 2048),
		ContainerARN:         safeOrUnavailable(c.ContainerARN, 2048),
		ContainerImage:       c.Image,
		ContainerImageDigest: safeOrUnavailable(c.ImageDigest, 128),
		ContainerLastStatus:  c.LastStatus,
		ContainerStartedAt:   stampOrUnavailable(c.StartedAt),
		ContainerExitCode:    c.ExitCode,
		ContainerReason:      diagnosticOrUnavailable(c.Reason, 2048),
	}
	return evidence
}

// retryDecision returns the retained retry verdict, its prose reason, and a
// stable reason code for logs: pull_failure_retryable,
// initialization_failure_retryable, placement_failure_retryable or not_retryable.
func retryDecision(cause taskCause, failures []manifests.ProviderLaunchFailure, probe manifests.ProviderLaunchECRProbe) (bool, string, string) {
	if len(failures) > 0 {
		for _, item := range failures {
			if strings.HasPrefix(item.Reason, "RESOURCE:") || strings.Contains(item.Reason, "CannotPullContainerError") || strings.Contains(item.Detail, "CannotPullContainerError") {
				if probe.Status == "not_found" && !strings.HasPrefix(item.Reason, "RESOURCE:") {
					continue
				}
				code := "pull_failure_retryable"
				if strings.HasPrefix(item.Reason, "RESOURCE:") {
					code = "placement_failure_retryable"
				}
				return true, "pre-start placement or image pull failed and current image state does not prove deterministic absence", code
			}
		}
		return false, "pre-start API failure is not a transient capacity or image-pull candidate", "not_retryable"
	}
	retryable := strings.Contains(cause.StoppedReason, "CannotPullContainerError") && probe.Status != "not_found"
	if retryable {
		return true, "pre-start image pull failed and current image state does not prove deterministic absence", "pull_failure_retryable"
	}
	if transientInitialization(cause.StoppedReason) && probe.Status != "not_found" {
		return true, "pre-start secret or registry-auth initialization failed transiently and current image state does not prove deterministic absence", "initialization_failure_retryable"
	}
	return false, "pre-start failure is not a transient image-pull candidate", "not_retryable"
}

func sameFailures(got, want []manifests.ProviderLaunchFailure) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range want {
		if got[i].ARN != want[i].ARN || got[i].Reason != want[i].Reason || got[i].Detail != want[i].Detail {
			return false
		}
	}
	return true
}

func readExisting(ctx context.Context, store artifacts.Store, bucket, key string, limit int64) ([]byte, bool, error) {
	existence, ok := store.(interface {
		ExactObjectExists(context.Context, string, string) (bool, error)
	})
	if !ok {
		return nil, false, fmt.Errorf("artifact store does not support canonical existence checks")
	}
	found, err := existence.ExactObjectExists(ctx, bucket, key)
	if err != nil {
		return nil, false, err
	}
	if !found {
		return nil, false, nil
	}
	var buf bytes.Buffer
	_, _, err = store.GetExact(ctx, bucket, key, &buf, limit)
	if err == nil {
		return buf.Bytes(), true, nil
	}
	return nil, false, err
}

// putCanonical commits the orchestration provider manifest, accepting an
// identical existing object. A failed readback keeps its cause (so a
// retryable storage failure stays retryable); only a verified content
// mismatch is a conflict.
func putCanonical(ctx context.Context, store artifacts.Store, bucket, key string, raw []byte, contentType string) error {
	size, sum := artifacts.HashBytes(raw)
	err := store.PutImmutable(ctx, bucket, key, bytes.NewReader(raw), size, sum, contentType)
	if err == nil {
		return nil
	}
	if !errors.Is(err, artifacts.ErrAlreadyExists) {
		return failure("provider_manifest_persistence", "manifest_write_failed", "provider launch outcome could not be committed", err)
	}
	existingSize, existingSHA, readErr := artifacts.ReadExact(ctx, store, bucket, key, manifests.MaxReviewResultBytes, func(io.Reader) {})
	if readErr != nil {
		return failure("provider_manifest_persistence", "conflict_verification_failed", "provider launch outcome conflict could not be verified", readErr)
	}
	if existingSize != size || existingSHA != sum {
		return failure("provider_manifest_validation", "conflicting_existing_manifest", "existing provider completion conflicts with the orchestration outcome", nil)
	}
	return nil
}

func selection(run prepare.Manifest, provider string) (string, string, error) {
	if run.Settings != nil {
		item, ok := run.Settings.Settings.FindInstance(provider)
		if !ok || !item.Enabled {
			return "", "", fmt.Errorf("reviewer instance is not selected")
		}
		s := item.Selection
		return s.Model, s.Reasoning, nil
	}
	s := reviewsettings.DefaultReviewer(provider).Selection
	return s.Model, s.Reasoning, nil
}

func apiMetadata(err error) (string, int, string) {
	code, request := "unavailable", "unavailable"
	status := 0
	var api smithy.APIError
	if errors.As(err, &api) && safe(api.ErrorCode(), 128) {
		code = api.ErrorCode()
	}
	var id interface{ ServiceRequestID() string }
	if errors.As(err, &id) && safe(id.ServiceRequestID(), 128) {
		request = id.ServiceRequestID()
	}
	var http interface{ HTTPStatusCode() int }
	if errors.As(err, &http) {
		status = http.HTTPStatusCode()
	}
	return code, status, request
}

func safe(value string, limit int) bool {
	return value != "" && len(value) <= limit && reviewer.SafeDiagnostic([]byte(value)) && !reviewer.ContainsCredential([]byte(value))
}
func safeOrUnavailable(value string, limit int) string {
	if value == "" {
		return ""
	}
	if safe(value, limit) {
		return value
	}
	return "unavailable"
}
func diagnosticOrUnavailable(value string, limit int) string {
	if safe(value, limit) {
		return value
	}
	return "unavailable"
}
func stamp(value flexibleTime) string {
	if value.IsZero() {
		return ""
	}
	return value.UTC().Format(time.RFC3339Nano)
}
func stampOrUnavailable(value flexibleTime) string {
	if value.IsZero() {
		return "unavailable"
	}
	return stamp(value)
}
func contains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
