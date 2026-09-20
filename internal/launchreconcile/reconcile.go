// Package launchreconcile records provider tasks that authoritatively failed
// before the provider process started.
package launchreconcile

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-lambda-go/lambdacontext"
	"github.com/aws/aws-sdk-go-v2/aws"
	awsmiddleware "github.com/aws/aws-sdk-go-v2/aws/middleware"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
	ecrtypes "github.com/aws/aws-sdk-go-v2/service/ecr/types"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
)

const (
	evidenceSchema = manifests.LaunchEvidenceSchema
	maxCauseBytes  = 128 << 10
	maxLaunchTry   = manifests.MaxLaunchAttempt
	probeTimeout   = 3 * time.Second
	probeAttempts  = 2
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

type launchEvidence struct {
	SchemaVersion          string        `json:"schema_version"`
	RecordedAt             string        `json:"recorded_at"`
	RunID                  string        `json:"run_id"`
	Provider               string        `json:"provider"`
	ProviderAttemptID      string        `json:"provider_attempt_id"`
	LaunchAttempt          int           `json:"launch_attempt"`
	ExecutionARN           string        `json:"execution_arn"`
	Error                  string        `json:"error"`
	OriginalRequestID      string        `json:"original_request_id"`
	ExpectedCluster        string        `json:"expected_cluster"`
	ExpectedTaskDefinition string        `json:"expected_task_definition"`
	ExpectedExecutionRole  string        `json:"expected_execution_role"`
	ExpectedImage          string        `json:"expected_image"`
	Task                   *retainedTask `json:"task,omitempty"`
	ECRProbe               ecrProbe      `json:"ecr_probe"`
	Failures               []ecsFailure  `json:"failures,omitempty"`
	Retryable              bool          `json:"retryable"`
	RetryReason            string        `json:"retry_reason"`
}

type ecsFailure struct {
	ARN    string `json:"arn,omitempty"`
	Reason string `json:"reason"`
	Detail string `json:"detail,omitempty"`
}

type retainedTask struct {
	TaskARN              string `json:"task_arn"`
	TaskDefinitionARN    string `json:"task_definition_arn"`
	ClusterARN           string `json:"cluster_arn"`
	AvailabilityZone     string `json:"availability_zone,omitempty"`
	LaunchType           string `json:"launch_type,omitempty"`
	PlatformVersion      string `json:"platform_version,omitempty"`
	CreatedAt            string `json:"created_at,omitempty"`
	PullStartedAt        string `json:"pull_started_at,omitempty"`
	PullStoppedAt        string `json:"pull_stopped_at,omitempty"`
	ExecutionStoppedAt   string `json:"execution_stopped_at,omitempty"`
	StartedAt            string `json:"started_at"`
	StoppingAt           string `json:"stopping_at,omitempty"`
	StoppedAt            string `json:"stopped_at"`
	StopCode             string `json:"stop_code"`
	StoppedReason        string `json:"stopped_reason"`
	ContainerARN         string `json:"container_arn,omitempty"`
	ContainerImage       string `json:"container_image"`
	ContainerImageDigest string `json:"container_image_digest,omitempty"`
	ContainerLastStatus  string `json:"container_last_status"`
	ContainerStartedAt   string `json:"container_started_at"`
	ContainerExitCode    *int   `json:"container_exit_code"`
	ContainerReason      string `json:"container_reason"`
}

type ecrProbe struct {
	At         string `json:"at"`
	Identity   string `json:"identity"`
	LatencyMS  int64  `json:"latency_ms"`
	Status     string `json:"status"`
	RequestID  string `json:"request_id"`
	Digest     string `json:"digest,omitempty"`
	ErrorCode  string `json:"error_code,omitempty"`
	HTTPStatus int    `json:"http_status,omitempty"`
}

type reconciliationFailure struct {
	Phase string
	Code  string
	Err   error
}

func (e *reconciliationFailure) Error() string { return e.Err.Error() }
func (e *reconciliationFailure) Unwrap() error { return e.Err }

func failure(phase, code string, err error) error {
	if err == nil {
		return nil
	}
	return &reconciliationFailure{Phase: phase, Code: code, Err: err}
}

type retainedFailure struct {
	SchemaVersion     string                      `json:"schema_version"`
	WorkflowError     string                      `json:"workflow_error"`
	RecordedAt        string                      `json:"recorded_at"`
	RunID             string                      `json:"run_id,omitempty"`
	Provider          string                      `json:"provider,omitempty"`
	ProviderAttemptID string                      `json:"provider_attempt_id,omitempty"`
	LaunchAttempt     int                         `json:"launch_attempt"`
	ExecutionARN      string                      `json:"execution_arn,omitempty"`
	CorrelationID     string                      `json:"correlation_id"`
	Path              string                      `json:"path,omitempty"`
	Phase             string                      `json:"phase"`
	Code              string                      `json:"code"`
	Service           artifacts.ServiceDiagnostic `json:"service"`
}

// HandleRaw rejects unknown invocation fields before interpreting the trusted
// Step Functions failure payload.
func (r Reconciler) HandleRaw(ctx context.Context, raw json.RawMessage) (Result, error) {
	var event Event
	if err := manifests.DecodeJSON(raw, &event); err != nil {
		err = failure("request", "invalid_request", fmt.Errorf("launch reconciliation request is invalid"))
		r.recordFailure(ctx, Event{}, err)
		return Result{}, err
	}
	result, err := r.Handle(ctx, event)
	if err != nil {
		r.recordFailure(ctx, event, err)
	}
	return result, err
}

func (r Reconciler) Handle(ctx context.Context, event Event) (Result, error) {
	if err := validateEvent(event); err != nil {
		return Result{}, failure("request", "invalid_event", err)
	}
	loaded, err := stage.LoadRunManifest(ctx, r.Store, event.Bucket, event.RunID)
	if err != nil {
		return Result{}, failure("canonical_run", "run_manifest_read_failed", fmt.Errorf("canonical run manifest could not be verified: %w", err))
	}
	if !contains(loaded.Manifest.ReviewerIDs(), manifests.ReviewerKey(event.Provider, event.ReviewerID)) {
		return Result{}, failure("canonical_run", "unselected_provider", fmt.Errorf("provider is not selected by the canonical run manifest"))
	}
	if loaded.Manifest.Settings != nil {
		item, ok := loaded.Manifest.Settings.Settings.FindInstance(manifests.ReviewerKey(event.Provider, event.ReviewerID))
		if !ok || item.Provider != event.Provider {
			return Result{}, failure("canonical_run", "provider_mismatch", fmt.Errorf("reviewer provider differs from frozen run settings"))
		}
	}
	manifestKey, _ := artifacts.AttemptKey(event.RunID, event.Provider, event.ProviderAttemptID, "manifest.json")
	if existing, found, err := readExisting(ctx, r.Store, event.Bucket, manifestKey); err != nil {
		return Result{}, failure("provider_manifest_existence", "existence_check_failed", fmt.Errorf("provider completion existence check failed: %w", err))
	} else if found {
		m, decodeErr := manifests.DecodeProviderAttempt(existing)
		model, reasoning, selectionErr := selection(loaded.Manifest, manifests.ReviewerKey(event.Provider, event.ReviewerID))
		if decodeErr == nil && m.ReviewerKey() != manifests.ReviewerKey(event.Provider, event.ReviewerID) {
			return Result{}, failure("provider_manifest_validation", "invalid_existing_manifest", fmt.Errorf("existing completion belongs to another reviewer instance"))
		}
		// Before consuming the snapshot, the host cannot assert its digest or
		// frozen model selection. Such a failed completion is still canonical.
		snapshotMatches := m.UnverifiedInput() || (m.Input.RunManifestPath == "run-manifest.json" &&
			m.Input.RunManifestSHA256 == loaded.SHA256 && m.Input.RunManifestSizeBytes == loaded.Size &&
			m.Model == model && m.Reasoning == reasoning)
		if decodeErr != nil || selectionErr != nil || m.RunID != event.RunID || m.Provider != event.Provider || m.ProviderAttemptID != event.ProviderAttemptID || !snapshotMatches {
			return Result{}, failure("provider_manifest_validation", "invalid_existing_manifest", fmt.Errorf("existing provider completion manifest is invalid"))
		}
		if m.RecordedBy == "orchestration" {
			if err := verifyLaunchReference(ctx, r.Store, event.Bucket, event.RunID, m); err != nil {
				return Result{}, err
			}
		}
		_, sum := artifacts.HashBytes(existing)
		return Result{Status: "recorded", LaunchAttempt: event.LaunchAttempt, ManifestSHA256: sum}, nil
	}
	// A committed native outcome is canonical even when its process exited
	// unsuccessfully. Pre-start proof is required only to retry or create an
	// orchestration outcome for an absent completion marker.
	cause, failures, err := authoritativeCause(event)
	if err != nil {
		if retryableLaunchAPIError(event) && event.LaunchAttempt < maxLaunchTry {
			return Result{Status: "retry", LaunchAttempt: event.LaunchAttempt + 1}, nil
		}
		return Result{}, failure("launch_evidence", "invalid_launch_cause", err)
	}
	now := r.now()
	evidencePath := "providers/" + event.Provider + "/review/" + event.ProviderAttemptID + "/evidence/launch/" + strconv.Itoa(event.LaunchAttempt) + ".json"
	evidenceKey, _ := artifacts.RunKey(event.RunID, evidencePath)
	evidenceRaw, err := r.loadOrCreateEvidence(ctx, event, cause, failures, now, evidenceKey)
	if err != nil {
		return Result{}, err
	}
	evidenceSize, evidenceSHA := artifacts.HashBytes(evidenceRaw)
	var retained launchEvidence
	if err := manifests.DecodeJSON(evidenceRaw, &retained); err != nil {
		return Result{}, failure("launch_evidence_validation", "invalid_retained_evidence", fmt.Errorf("retained launch evidence is invalid"))
	}
	if retained.Retryable && event.LaunchAttempt < maxLaunchTry {
		return Result{Status: "retry", LaunchAttempt: event.LaunchAttempt + 1, EvidencePath: evidencePath}, nil
	}
	model, reasoning, err := selection(loaded.Manifest, manifests.ReviewerKey(event.Provider, event.ReviewerID))
	if err != nil {
		return Result{}, err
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
		Failure:   "provider task failed before the native reviewer started; inspect retained launch evidence",
		StartedAt: started.UTC().Format(time.RFC3339Nano), CompletedAt: stopped.UTC().Format(time.RFC3339Nano), ElapsedMS: max(0, stopped.Sub(started).Milliseconds()),
		CheckoutIntegrity: "unknown", RecordedBy: "orchestration",
		LaunchEvidence: &manifests.LinkedObject{Path: evidencePath, SizeBytes: evidenceSize, SHA256: evidenceSHA},
	}
	if loaded.Manifest.Settings != nil {
		item, _ := loaded.Manifest.Settings.Settings.FindInstance(manifests.ReviewerKey(event.Provider, event.ReviewerID))
		manifest.ReviewerLabel, manifest.ReviewIntensity = item.Label, item.ReviewIntensity
	}
	manifestRaw, err := stage.EncodeAttempt(manifest)
	if err != nil {
		return Result{}, err
	}
	if _, err := manifests.DecodeProviderAttempt(manifestRaw); err != nil {
		return Result{}, fmt.Errorf("orchestration provider manifest is invalid: %w", err)
	}
	if err := putCanonical(ctx, r.Store, event.Bucket, manifestKey, manifestRaw, "application/json"); err != nil {
		return Result{}, failure("provider_manifest_persistence", "manifest_write_failed", fmt.Errorf("provider launch outcome could not be committed: %w", err))
	}
	_, manifestSHA := artifacts.HashBytes(manifestRaw)
	return Result{Status: "recorded", LaunchAttempt: event.LaunchAttempt, EvidencePath: evidencePath, ManifestSHA256: manifestSHA}, nil
}

func (r Reconciler) recordFailure(ctx context.Context, event Event, runErr error) {
	phase, code := "reconciliation", "reconciliation_failed"
	var classified *reconciliationFailure
	if errors.As(runErr, &classified) {
		phase, code = classified.Phase, classified.Code
	}
	correlation := "unavailable"
	if lc, ok := lambdacontext.FromContext(ctx); ok && safeCorrelation(lc.AwsRequestID) {
		correlation = lc.AwsRequestID
	} else if generated, err := artifacts.NewID(); err == nil {
		correlation = generated
	}
	service, ok := artifacts.ServiceDetails(runErr)
	if !ok {
		service = artifacts.ServiceDiagnostic{Service: "unavailable", Operation: "unavailable", Code: "unavailable", RequestID: "unavailable", Transport: "unavailable"}
	}
	record := retainedFailure{
		SchemaVersion: "provider-reconciliation-failure.v1", RecordedAt: r.now().Format(time.RFC3339Nano),
		WorkflowError: diagnosticOrUnavailable(event.Error, 128),
		RunID:         safeID(event.RunID), Provider: safeProvider(event.Provider), ProviderAttemptID: safeID(event.ProviderAttemptID),
		LaunchAttempt: event.LaunchAttempt, ExecutionARN: safeExecution(event.ExecutionARN), CorrelationID: correlation,
		Phase: phase, Code: code, Service: service,
	}
	if record.RunID != "" && record.Provider != "" && record.ProviderAttemptID != "" && correlation != "unavailable" && record.LaunchAttempt >= 0 && record.LaunchAttempt <= maxLaunchTry {
		record.Path = "providers/" + record.Provider + "/review/" + record.ProviderAttemptID + "/evidence/reconciliation-failures/" + strconv.Itoa(record.LaunchAttempt) + "-" + correlation + ".json"
	}
	body, marshalErr := json.Marshal(record)
	if marshalErr != nil {
		log.Print(`{"event":"provider_reconciliation_failure","phase":"diagnostic_encoding","code":"encoding_failed"}`)
		return
	}
	log.Print(string(append([]byte(`{"event":"provider_reconciliation_failure","diagnostic":`), append(body, '}')...)))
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
		line, _ := json.Marshal(struct {
			Event             string                      `json:"event"`
			RunID             string                      `json:"run_id"`
			Provider          string                      `json:"provider"`
			ProviderAttemptID string                      `json:"provider_attempt_id"`
			Attempt           int                         `json:"launch_attempt"`
			ExecutionARN      string                      `json:"execution_arn"`
			CorrelationID     string                      `json:"correlation_id"`
			Phase             string                      `json:"phase"`
			Code              string                      `json:"code"`
			OriginalPhase     string                      `json:"original_phase"`
			OriginalCode      string                      `json:"original_code"`
			Service           artifacts.ServiceDiagnostic `json:"service"`
		}{"provider_reconciliation_diagnostic_persistence_failed", record.RunID, record.Provider, record.ProviderAttemptID, record.LaunchAttempt, record.ExecutionARN, correlation, "diagnostic_persistence", "write_failed", phase, code, persistence})
		log.Print(string(line))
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

func safeCorrelation(value string) bool {
	return value != "" && len(value) <= 128 && strings.IndexFunc(value, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-')
	}) < 0
}

func (r Reconciler) loadOrCreateEvidence(ctx context.Context, event Event, cause taskCause, failures []ecsFailure, now time.Time, key string) ([]byte, error) {
	if existing, found, err := readExisting(ctx, r.Store, event.Bucket, key); err != nil {
		return nil, failure("launch_evidence_existence", "existence_check_failed", fmt.Errorf("launch evidence existence check failed: %w", err))
	} else if found {
		if err := validateExistingEvidence(existing, event, cause, failures); err != nil {
			return nil, failure("launch_evidence_validation", "invalid_existing_evidence", err)
		}
		return existing, nil
	}
	evidence := makeEvidence(event, cause, failures, r.probe(ctx, event, now), now)
	raw, err := json.MarshalIndent(evidence, "", "  ")
	if err != nil {
		return nil, failure("launch_evidence_encoding", "encoding_failed", fmt.Errorf("launch evidence could not be encoded"))
	}
	raw = append(raw, '\n')
	size, sum := artifacts.HashBytes(raw)
	err = r.Store.PutImmutable(ctx, event.Bucket, key, bytes.NewReader(raw), size, sum, "application/json")
	if err == nil {
		return raw, nil
	}
	if !errors.Is(err, artifacts.ErrAlreadyExists) {
		return nil, failure("launch_evidence_persistence", "evidence_write_failed", fmt.Errorf("launch evidence could not be retained: %w", err))
	}
	existing, found, readErr := readExisting(ctx, r.Store, event.Bucket, key)
	if readErr != nil || !found {
		return nil, failure("launch_evidence_persistence", "conflict_verification_failed", fmt.Errorf("launch evidence conflict could not be verified"))
	}
	if err := validateExistingEvidence(existing, event, cause, failures); err != nil {
		return nil, failure("launch_evidence_validation", "conflicting_existing_evidence", err)
	}
	return existing, nil
}

func validateExistingEvidence(raw []byte, event Event, cause taskCause, failures []ecsFailure) error {
	var evidence launchEvidence
	if err := manifests.DecodeJSON(raw, &evidence); err != nil {
		return fmt.Errorf("existing launch evidence is invalid")
	}
	retryable, retryReason := retryDecision(cause, failures, evidence.ECRProbe)
	if evidence.SchemaVersion != evidenceSchema || evidence.RunID != event.RunID || evidence.Provider != event.Provider || evidence.ProviderAttemptID != event.ProviderAttemptID || evidence.LaunchAttempt != event.LaunchAttempt || evidence.ExecutionARN != event.ExecutionARN || evidence.Error != event.Error || evidence.OriginalRequestID != "unavailable" || evidence.ExpectedCluster != event.ExpectedCluster || evidence.ExpectedTaskDefinition != event.ExpectedTaskDefinition || evidence.ExpectedExecutionRole != event.ExpectedExecutionRole || evidence.ExpectedImage != event.ExpectedImage || evidence.Retryable != retryable || evidence.RetryReason != retryReason {
		return fmt.Errorf("existing launch evidence conflicts with the terminal task")
	}
	if len(failures) > 0 {
		if evidence.Task != nil || !sameFailures(evidence.Failures, failures) {
			return fmt.Errorf("existing launch evidence conflicts with the terminal task")
		}
		return nil
	}
	if evidence.Task == nil || len(cause.Containers) != 1 {
		return fmt.Errorf("existing launch evidence conflicts with the terminal task")
	}
	c := cause.Containers[0]
	if evidence.Task.TaskARN != cause.TaskARN || evidence.Task.TaskDefinitionARN != cause.TaskDefinitionARN || evidence.Task.ClusterARN != cause.ClusterARN || evidence.Task.StopCode != cause.StopCode || evidence.Task.StoppedAt != stamp(cause.StoppedAt) || evidence.Task.ContainerImage != c.Image {
		return fmt.Errorf("existing launch evidence conflicts with the terminal task")
	}
	return nil
}

func validateEvent(e Event) error {
	if !artifacts.ValidID(e.RunID) || !artifacts.ValidID(e.ProviderAttemptID) || !reviewsettings.Known(e.Provider) || !artifacts.ValidBucket(e.Bucket) || e.LaunchAttempt < 0 || e.LaunchAttempt > maxLaunchTry {
		return fmt.Errorf("launch reconciliation identity is invalid")
	}
	if e.ExpectedCluster == "" || e.ExpectedTaskDefinition == "" || e.ExpectedExecutionRole == "" || e.ExpectedImage == "" || e.ImageRepository == "" || e.ImageRepositoryURI == "" || !strings.HasPrefix(e.ImageDigest, "sha256:") || e.ExpectedImage != e.ImageRepositoryURI+"@"+e.ImageDigest {
		return fmt.Errorf("launch reconciliation evidence is invalid")
	}
	if !safe(e.ExecutionARN, 2048) || !safe(e.ExpectedCluster, 2048) || !safe(e.ExpectedTaskDefinition, 2048) || !safe(e.ExpectedExecutionRole, 2048) || !safe(e.ExpectedImage, 2048) || !safe(e.ImageRepository, 256) || !safe(e.ImageRepositoryURI, 2048) || !artifacts.ValidSHA256(strings.TrimPrefix(e.ImageDigest, "sha256:")) {
		return fmt.Errorf("launch reconciliation evidence is invalid")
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

func authoritativeCause(e Event) (taskCause, []ecsFailure, error) {
	if !launchErrorName(e.Error) || len(e.Cause) == 0 || len(e.Cause) > maxCauseBytes {
		return taskCause{}, nil, fmt.Errorf("terminal task failure evidence is invalid")
	}
	raw := []byte(e.Cause)
	if e.Error != "States.TaskFailed" {
		if failures, ok, err := parseECSFailures(raw); err != nil {
			return taskCause{}, nil, err
		} else if ok {
			return taskCause{}, failures, nil
		}
	}
	var cause taskCause
	if err := json.Unmarshal(raw, &cause); err != nil {
		return taskCause{}, nil, fmt.Errorf("terminal task cause is malformed")
	}
	if cause.StopCode != "TaskFailedToStart" || cause.TaskARN == "" || cause.TaskDefinitionARN != e.ExpectedTaskDefinition || cause.ClusterARN != e.ExpectedCluster || cause.StoppedAt.IsZero() || cause.CreatedAt.IsZero() || !cause.StartedAt.IsZero() || len(cause.Containers) != 1 {
		return taskCause{}, nil, fmt.Errorf("terminal task cause does not prove a pre-start failure")
	}
	c := cause.Containers[0]
	if c.Name != "host" || c.Image != e.ExpectedImage || c.ExitCode != nil || !c.StartedAt.IsZero() || (c.LastStatus != "STOPPED" && c.LastStatus != "PENDING") || !safe(cause.TaskARN, 2048) || !safe(cause.StoppedReason, 2048) || c.Reason != "" && !safe(c.Reason, 2048) {
		return taskCause{}, nil, fmt.Errorf("terminal task cause does not prove a pre-start failure")
	}
	request, err := causeReviewRequest(cause)
	if err != nil || request.RunID != e.RunID || request.Bucket != e.Bucket || request.Provider != e.Provider || manifests.ReviewerKey(request.Provider, request.ReviewerID) != manifests.ReviewerKey(e.Provider, e.ReviewerID) || request.ProviderAttemptID != e.ProviderAttemptID {
		return taskCause{}, nil, fmt.Errorf("terminal task cause does not match the provider attempt")
	}
	return cause, nil, nil
}

func parseECSFailures(raw []byte) ([]ecsFailure, bool, error) {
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

func decodeFailureList(raw []byte) ([]ecsFailure, error) {
	var items []map[string]any
	if err := json.Unmarshal(raw, &items); err != nil || len(items) == 0 || len(items) > 16 {
		return nil, fmt.Errorf("terminal task cause is malformed")
	}
	out := make([]ecsFailure, 0, len(items))
	for _, item := range items {
		failure := ecsFailure{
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
	var raw string
	for _, override := range cause.Overrides.ContainerOverrides {
		for _, environment := range override.Environment {
			if environment.Name != "MAR_CLOUD_REQUEST" {
				continue
			}
			if override.Name != "host" || raw != "" || environment.Value == "" {
				return causeRequest{}, fmt.Errorf("terminal task cause request is ambiguous")
			}
			raw = environment.Value
		}
	}
	if raw == "" {
		return causeRequest{}, fmt.Errorf("terminal task cause request is missing")
	}
	var request causeRequest
	if err := manifests.DecodeJSON([]byte(raw), &request); err != nil {
		return causeRequest{}, fmt.Errorf("terminal task cause request is invalid")
	}
	return request, nil
}

func (r Reconciler) probe(ctx context.Context, e Event, at time.Time) ecrProbe {
	identity := r.Identity
	if !safe(identity, 2048) {
		identity = "unavailable"
	}
	p := ecrProbe{At: at.Format(time.RFC3339Nano), Identity: identity, Status: "error", RequestID: "unavailable"}
	started := time.Now()
	if r.ECR == nil {
		p.ErrorCode = "unavailable"
		return p
	}
	probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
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
	var body bytes.Buffer
	key, err := artifacts.RunKey(runID, manifest.LaunchEvidence.Path)
	if err != nil {
		return fmt.Errorf("provider launch evidence identity is invalid")
	}
	if err := store.GetVerified(ctx, bucket, key, &body, manifest.LaunchEvidence.SizeBytes, manifest.LaunchEvidence.SHA256); err != nil {
		return fmt.Errorf("provider launch evidence could not be verified: %w", err)
	}
	if err := manifests.VerifyProviderLaunchEvidence(body.Bytes(), manifest); err != nil {
		return err
	}
	return nil
}

func makeEvidence(e Event, cause taskCause, failures []ecsFailure, probe ecrProbe, now time.Time) launchEvidence {
	retryable, retryReason := retryDecision(cause, failures, probe)
	evidence := launchEvidence{SchemaVersion: evidenceSchema, RecordedAt: now.Format(time.RFC3339Nano), RunID: e.RunID, Provider: e.Provider, ProviderAttemptID: e.ProviderAttemptID, LaunchAttempt: e.LaunchAttempt, ExecutionARN: e.ExecutionARN, Error: e.Error, OriginalRequestID: "unavailable", ExpectedCluster: e.ExpectedCluster, ExpectedTaskDefinition: e.ExpectedTaskDefinition, ExpectedExecutionRole: e.ExpectedExecutionRole, ExpectedImage: e.ExpectedImage, ECRProbe: probe, Retryable: retryable, RetryReason: retryReason}
	if len(failures) > 0 {
		evidence.Failures = failures
		return evidence
	}
	c := cause.Containers[0]
	evidence.Task = &retainedTask{TaskARN: cause.TaskARN, TaskDefinitionARN: cause.TaskDefinitionARN, ClusterARN: cause.ClusterARN, AvailabilityZone: safeOrUnavailable(cause.AvailabilityZone, 128), LaunchType: safeOrUnavailable(cause.LaunchType, 64), PlatformVersion: safeOrUnavailable(cause.PlatformVersion, 64), CreatedAt: stamp(cause.CreatedAt), PullStartedAt: stamp(cause.PullStartedAt), PullStoppedAt: stamp(cause.PullStoppedAt), ExecutionStoppedAt: stamp(cause.ExecutionStoppedAt), StartedAt: stampOrUnavailable(cause.StartedAt), StoppingAt: stamp(cause.StoppingAt), StoppedAt: stamp(cause.StoppedAt), StopCode: cause.StopCode, StoppedReason: safeOrUnavailable(cause.StoppedReason, 2048), ContainerARN: safeOrUnavailable(c.ContainerARN, 2048), ContainerImage: c.Image, ContainerImageDigest: safeOrUnavailable(c.ImageDigest, 128), ContainerLastStatus: c.LastStatus, ContainerStartedAt: stampOrUnavailable(c.StartedAt), ContainerExitCode: c.ExitCode, ContainerReason: diagnosticOrUnavailable(c.Reason, 2048)}
	return evidence
}

func retryDecision(cause taskCause, failures []ecsFailure, probe ecrProbe) (bool, string) {
	if len(failures) > 0 {
		for _, item := range failures {
			if strings.HasPrefix(item.Reason, "RESOURCE:") || strings.Contains(item.Reason, "CannotPullContainerError") || strings.Contains(item.Detail, "CannotPullContainerError") {
				if probe.Status == "not_found" && !strings.HasPrefix(item.Reason, "RESOURCE:") {
					continue
				}
				return true, "pre-start placement or image pull failed and current image state does not prove deterministic absence"
			}
		}
		return false, "pre-start API failure is not a transient capacity or image-pull candidate"
	}
	retryable := strings.Contains(cause.StoppedReason, "CannotPullContainerError") && probe.Status != "not_found"
	if retryable {
		return true, "pre-start image pull failed and current image state does not prove deterministic absence"
	}
	return false, "pre-start failure is not a transient image-pull candidate"
}

func sameFailures(got, want []ecsFailure) bool {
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

func readExisting(ctx context.Context, store artifacts.Store, bucket, key string) ([]byte, bool, error) {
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
	_, _, err = store.GetExact(ctx, bucket, key, &buf, artifacts.MaxManifestBytes)
	if err == nil {
		return buf.Bytes(), true, nil
	}
	return nil, false, err
}

func putCanonical(ctx context.Context, store artifacts.Store, bucket, key string, raw []byte, contentType string) error {
	size, sum := artifacts.HashBytes(raw)
	err := store.PutImmutable(ctx, bucket, key, bytes.NewReader(raw), size, sum, contentType)
	if err == nil {
		return nil
	}
	if !errors.Is(err, artifacts.ErrAlreadyExists) {
		return err
	}
	var existing bytes.Buffer
	existingSize, existingSHA, readErr := store.GetExact(ctx, bucket, key, &existing, artifacts.MaxManifestBytes)
	if readErr != nil || existingSize != size || existingSHA != sum || !bytes.Equal(existing.Bytes(), raw) {
		return fmt.Errorf("immutable object conflicts with canonical content")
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
	s := reviewsettings.Defaults().Reviewers[provider].Selection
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
