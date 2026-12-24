package launchreconcile

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
	"github.com/conn-castle/multi-agent-reviewer/internal/testevidence"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-lambda-go/lambdacontext"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
	ecrtypes "github.com/aws/aws-sdk-go-v2/service/ecr/types"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget/logbudgettest"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

type memoryStore struct {
	objects map[string][]byte
	getErr  map[string]error
	putErr  error
}

func (s *memoryStore) HeadBucket(context.Context, string) error { return nil }
func (s *memoryStore) ExactObjectExists(_ context.Context, _, key string) (bool, error) {
	if err := s.getErr[key]; err != nil {
		return false, artifacts.ServiceFailure(context.Background(), "S3", "ListObjectsV2", key, err)
	}
	_, ok := s.objects[key]
	return ok, nil
}
func (s *memoryStore) PutImmutable(_ context.Context, _, key string, body io.Reader, size int64, sha, _ string) error {
	if s.putErr != nil {
		return s.putErr
	}
	if _, ok := s.objects[key]; ok {
		return artifacts.ErrAlreadyExists
	}
	raw, err := io.ReadAll(body)
	if err != nil || int64(len(raw)) != size {
		return errors.New("bad body")
	}
	_, got := artifacts.HashBytes(raw)
	if got != sha {
		return errors.New("bad digest")
	}
	s.objects[key] = raw
	return nil
}
func (s *memoryStore) GetVerified(_ context.Context, _, key string, dest io.Writer, size int64, sha string) error {
	raw, ok := s.objects[key]
	if !ok {
		return testAPIError{code: "NoSuchKey", status: 404}
	}
	gotSize, gotSHA := artifacts.HashBytes(raw)
	if gotSize != size || gotSHA != sha {
		return errors.New("identity mismatch")
	}
	_, err := dest.Write(raw)
	return err
}
func (s *memoryStore) GetExact(_ context.Context, _, key string, dest io.Writer, max int64) (int64, string, error) {
	if err := s.getErr[key]; err != nil {
		return 0, "", err
	}
	raw, ok := s.objects[key]
	if !ok {
		return 0, "", testAPIError{code: "NoSuchKey", status: 404}
	}
	if int64(len(raw)) > max {
		return 0, "", errors.New("too large")
	}
	_, _ = dest.Write(raw)
	size, sha := artifacts.HashBytes(raw)
	return size, sha, nil
}

type testAPIError struct {
	code   string
	status int
}

func (e testAPIError) Error() string                 { return e.code }
func (e testAPIError) ErrorCode() string             { return e.code }
func (e testAPIError) ErrorMessage() string          { return "redacted" }
func (e testAPIError) ErrorFault() smithy.ErrorFault { return smithy.FaultClient }
func (e testAPIError) HTTPStatusCode() int           { return e.status }
func (e testAPIError) ServiceRequestID() string      { return "request-123" }

type fakeECR struct {
	err       error
	notFound  bool
	nilOutput bool
	mismatch  bool
	bounded   *bool
}

func (f fakeECR) DescribeImages(ctx context.Context, in *ecr.DescribeImagesInput, optFns ...func(*ecr.Options)) (*ecr.DescribeImagesOutput, error) {
	options := ecr.Options{}
	for _, fn := range optFns {
		fn(&options)
	}
	if f.bounded != nil {
		_, hasDeadline := ctx.Deadline()
		*f.bounded = hasDeadline && options.RetryMaxAttempts == probeAttempts
	}
	if f.err != nil {
		return nil, f.err
	}
	if f.nilOutput {
		return nil, nil
	}
	if f.notFound {
		return &ecr.DescribeImagesOutput{}, nil
	}
	if f.mismatch {
		return &ecr.DescribeImagesOutput{ImageDetails: []ecrtypes.ImageDetail{{ImageDigest: aws.String("sha256:" + strings.Repeat("e", 64))}}}, nil
	}
	return &ecr.DescribeImagesOutput{ImageDetails: []ecrtypes.ImageDetail{{ImageDigest: in.ImageIds[0].ImageDigest}}}, nil
}

func TestReconcilePreservesCommittedNativeFailureAfterProcessStarted(t *testing.T) {
	store, event := fixture(t)
	loaded, err := stage.LoadRunManifest(t.Context(), store, event.Bucket, event.RunID)
	if err != nil {
		t.Fatal(err)
	}
	runRaw := loaded.Raw
	runSize, runSHA := artifacts.HashBytes(runRaw)
	settings := reviewsettings.DefaultReviewer(event.Provider).Selection
	exitCode := 1
	manifest := manifests.ProviderAttempt{
		CheckoutIntegrity: "unknown",
		SchemaVersion:     manifests.ProviderAttemptSchema, RunID: event.RunID,
		Provider: event.Provider, ProviderAttemptID: event.ProviderAttemptID,
		Input: manifests.InputIdentity{RunManifestPath: "run-manifest.json", RunManifestSHA256: runSHA, RunManifestSizeBytes: runSize},
		Model: settings.Model, Reasoning: settings.Reasoning,
		Outcome: "failed", Classification: "native_failed", NativeExitCode: &exitCode,
		StartedAt: "2026-09-12T03:46:00Z", CompletedAt: "2026-09-12T03:47:00Z", ElapsedMS: 60000,
	}
	raw, err := manifests.EncodeReviewResult(manifests.ReviewResult{Manifest: manifest, Measurements: telemetry.UnstartedMeasurements()})
	if err != nil {
		t.Fatal(err)
	}
	key, _ := artifacts.RunKey(event.RunID, manifests.ReviewResultPath(event.Provider, event.Provider, event.ProviderAttemptID))
	store.objects[key] = raw
	var cause map[string]any
	if err := json.Unmarshal([]byte(event.Cause), &cause); err != nil {
		t.Fatal(err)
	}
	cause["StopCode"] = "EssentialContainerExited"
	cause["StartedAt"] = "2026-09-12T03:46:00Z"
	cause["Containers"].([]any)[0].(map[string]any)["ExitCode"] = exitCode
	causeRaw, err := json.Marshal(cause)
	if err != nil {
		t.Fatal(err)
	}
	event.Cause = string(causeRaw)
	got, err := (Reconciler{Store: store}).Handle(context.Background(), event)
	_, wantSHA := artifacts.HashBytes(raw)
	if err != nil || got.Status != "recorded" || got.ManifestSHA256 != wantSHA || len(store.objects) != 2 || string(store.objects[key]) != string(raw) {
		t.Fatalf("committed native outcome was replaced or rejected: result=%+v err=%v objects=%d", got, err, len(store.objects))
	}
	for _, name := range []string{"States.Timeout", "ECS.AmazonECSException"} {
		event.Error, event.Cause = name, ""
		got, err := (Reconciler{Store: store}).Handle(context.Background(), event)
		if err != nil || got.Status != "recorded" || got.ManifestSHA256 != wantSHA || len(store.objects) != 2 {
			t.Fatalf("%s rejected canonical completion: %+v %v", name, got, err)
		}
	}
	delete(store.objects, key)
	event.Error, event.Cause = "States.Timeout", ""
	if _, err := (Reconciler{Store: store}).Handle(context.Background(), event); err == nil || len(store.objects) != 1 {
		t.Fatalf("non-task failure synthesized an absent outcome: %v", err)
	}
}

func TestReconcileAbsentManifestRetriesThenCommitsFailedOutcome(t *testing.T) {
	store, event := fixture(t)
	r := Reconciler{Store: store, ECR: fakeECR{}, Now: func() time.Time { return time.Date(2026, 9, 12, 4, 0, 0, 0, time.UTC) }}
	for attempt := 0; attempt < 3; attempt++ {
		event.LaunchAttempt = attempt
		got, err := r.Handle(context.Background(), event)
		if err != nil {
			t.Fatalf("attempt %d: %v", attempt, err)
		}
		want := "retry"
		if attempt == 2 {
			want = "recorded"
		}
		if got.Status != want {
			t.Fatalf("attempt %d status=%q want %q", attempt, got.Status, want)
		}
		if attempt == 0 {
			duplicate, duplicateErr := r.Handle(context.Background(), event)
			if duplicateErr != nil || duplicate.Status != "retry" || len(store.objects) != 2 {
				t.Fatalf("lost-response retry was not idempotent: %+v %v objects=%d", duplicate, duplicateErr, len(store.objects))
			}
		}
	}
	manifestKey, _ := artifacts.RunKey(event.RunID, manifests.ReviewResultPath(event.Provider, manifests.ReviewerKey(event.Provider, event.ReviewerID), event.ProviderAttemptID))
	result, err := manifests.DecodeReviewResult(store.objects[manifestKey])
	m := result.Manifest
	if err != nil {
		t.Fatal(err)
	}
	if m.RecordedBy != "orchestration" || m.LaunchEvidence == nil || m.ExecutionEvidence != nil || m.NativeOutput != nil || m.Outcome != "failed" {
		t.Fatalf("invalid orchestration manifest: %+v", m)
	}
	if len(store.objects) != 5 { // run manifest, three launch records, completion manifest
		t.Fatalf("objects=%d want 5", len(store.objects))
	}
	for key, raw := range store.objects {
		if strings.Contains(key, "/evidence/launch/") {
			assertEvidenceSchema(t, "provider-launch-evidence.v1", raw)
		}
	}
	before := len(store.objects)
	got, err := r.Handle(context.Background(), event)
	if err != nil || got.Status != "recorded" || len(store.objects) != before {
		t.Fatalf("duplicate delivery was not idempotent: %+v %v objects=%d", got, err, len(store.objects))
	}
}

// The Cause was captured from a dev Step Functions ECS .sync TaskFailed event
// on 2026-09-12. Identifiers, image values, networking details, and the
// MAR_CLOUD_REQUEST were replaced with test values; field presence and numeric
// timestamp encoding come from the live record.
func TestReconcileSanitizedLiveTaskFailedToStart(t *testing.T) {
	store, event := fixture(t)
	raw, err := os.ReadFile(filepath.Join("testdata", "live-task-failed-to-start.json"))
	if err != nil {
		t.Fatal(err)
	}
	event.Cause = string(raw)
	r := Reconciler{Store: store, ECR: fakeECR{}}
	manifestKey, _ := artifacts.RunKey(event.RunID, manifests.ReviewResultPath(event.Provider, manifests.ReviewerKey(event.Provider, event.ReviewerID), event.ProviderAttemptID))
	for attempt := 0; attempt < maxLaunchTry; attempt++ {
		event.LaunchAttempt = attempt
		got, err := r.Handle(context.Background(), event)
		if err != nil || got.Status != "retry" || got.LaunchAttempt != attempt+1 || got.EvidencePath == "" {
			t.Fatalf("live pre-start cause attempt %d did not retry: %+v %v", attempt, got, err)
		}
		if _, exists := store.objects[manifestKey]; exists {
			t.Fatalf("live pre-start cause attempt %d recorded a completion before retries were exhausted", attempt)
		}
		assertEvidenceSchema(t, "provider-launch-evidence.v1", store.objects["runs/"+event.RunID+"/"+got.EvidencePath])
	}
	event.LaunchAttempt = maxLaunchTry
	got, err := r.Handle(context.Background(), event)
	if err != nil || got.Status != "recorded" || got.EvidencePath == "" {
		t.Fatalf("live pre-start cause did not produce a failed outcome: %+v %v", got, err)
	}
	result, err := manifests.DecodeReviewResult(store.objects[manifestKey])
	manifest := result.Manifest
	if err != nil || manifest.RecordedBy != "orchestration" || manifest.Classification != "launch_failed" || manifest.StartedAt != "2026-09-12T03:45:59.913Z" || manifest.CompletedAt != "2026-09-12T03:47:04.142Z" {
		t.Fatalf("live pre-start cause produced wrong manifest: %+v %v", manifest, err)
	}
	evidence := store.objects["runs/"+event.RunID+"/"+got.EvidencePath]
	assertEvidenceSchema(t, "provider-launch-evidence.v1", evidence)
	var recorded manifests.ProviderLaunchEvidence
	if err := json.Unmarshal(evidence, &recorded); err != nil {
		t.Fatal(err)
	}
	if recorded.Task == nil || recorded.Task.StopCode != "TaskFailedToStart" || recorded.Task.StartedAt != "unavailable" || recorded.Task.ContainerStartedAt != "unavailable" || recorded.Task.ContainerReason != "unavailable" {
		t.Fatalf("live pre-start cause lost task evidence: %+v", recorded.Task)
	}
	if bytes.Contains(evidence, []byte("MAR_CLOUD_REQUEST")) || bytes.Contains(evidence, []byte("Environment")) {
		t.Fatal("private container request was retained in launch evidence")
	}
}

func TestReconcileExistingOrchestrationManifestRequiresVerifiedEvidence(t *testing.T) {
	store, event := fixture(t)
	r := Reconciler{Store: store, ECR: fakeECR{}}
	for attempt := 0; attempt <= maxLaunchTry; attempt++ {
		event.LaunchAttempt = attempt
		if _, err := r.Handle(context.Background(), event); err != nil {
			t.Fatal(err)
		}
	}
	delete(store.objects, "runs/"+event.RunID+"/"+manifests.ReviewPrefix(event.Provider, manifests.ReviewerKey(event.Provider, event.ReviewerID), event.ProviderAttemptID)+"/evidence/launch/2.json")
	_, err := r.Handle(context.Background(), event)
	var classified *reconciliationFailure
	if !errors.As(err, &classified) || classified.Phase != "launch_evidence_verification" || classified.Code != "verify_failed" || classified.Detail != "provider launch evidence could not be verified" {
		t.Fatalf("existing manifest bypassed launch evidence verification: %v", err)
	}
}

func TestReconcileDoesNotInventOutcomesForDeniedCorruptOrStartedTasks(t *testing.T) {
	t.Run("denied existence", func(t *testing.T) {
		store, event := fixture(t)
		key, _ := artifacts.RunKey(event.RunID, manifests.ReviewResultPath(event.Provider, event.Provider, event.ProviderAttemptID))
		store.getErr[key] = testAPIError{code: "AccessDenied", status: 403}
		if _, err := (Reconciler{Store: store, ECR: fakeECR{}}).Handle(context.Background(), event); err == nil || !strings.Contains(err.Error(), "existence check") {
			t.Fatalf("AccessDenied was hidden: %v", err)
		}
	})
	t.Run("corrupt existing", func(t *testing.T) {
		store, event := fixture(t)
		key, _ := artifacts.RunKey(event.RunID, manifests.ReviewResultPath(event.Provider, event.Provider, event.ProviderAttemptID))
		store.objects[key] = []byte("not-json")
		if _, err := (Reconciler{Store: store, ECR: fakeECR{}}).Handle(context.Background(), event); err == nil || !strings.Contains(err.Error(), "invalid") {
			t.Fatalf("corrupt manifest was hidden: %v", err)
		}
	})
	t.Run("native started", func(t *testing.T) {
		store, event := fixture(t)
		var cause map[string]any
		_ = json.Unmarshal([]byte(event.Cause), &cause)
		cause["StartedAt"] = "2026-09-12T03:46:12Z"
		raw, _ := json.Marshal(cause)
		event.Cause = string(raw)
		if _, err := (Reconciler{Store: store, ECR: fakeECR{}}).Handle(context.Background(), event); err == nil || !strings.Contains(err.Error(), "does not prove") {
			t.Fatalf("started task was reconciled: %v", err)
		}
		if len(store.objects) != 1 {
			t.Fatalf("started task wrote %d objects", len(store.objects)-1)
		}
	})
}

func TestReconcileEvidenceIsSanitizedAndProbeFailureDoesNotReplaceCause(t *testing.T) {
	store, event := fixture(t)
	probeErr := testAPIError{code: "AccessDeniedException", status: 403}
	r := Reconciler{Store: store, ECR: fakeECR{err: probeErr}}
	got, err := r.Handle(context.Background(), event)
	if err != nil || got.Status != "retry" {
		t.Fatalf("result=%+v err=%v", got, err)
	}
	raw := store.objects["runs/"+event.RunID+"/"+got.EvidencePath]
	text := string(raw)
	for _, forbidden := range []string{"registryToken", "signedLayerUrl", "secret-value", "Environment"} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("evidence leaked %q: %s", forbidden, text)
		}
	}
	if !strings.Contains(text, `"stop_code": "TaskFailedToStart"`) || !strings.Contains(text, `"error_code": "AccessDeniedException"`) {
		t.Fatalf("primary cause or probe failure missing: %s", text)
	}
}

func TestReconcileDoesNotRetryDeterministicallyAbsentImage(t *testing.T) {
	store, event := fixture(t)
	result, err := (Reconciler{Store: store, ECR: fakeECR{notFound: true}}).Handle(context.Background(), event)
	if err != nil || result.Status != "recorded" {
		t.Fatalf("deterministic absence was retried: %+v %v", result, err)
	}
	if len(store.objects) != 3 {
		t.Fatalf("deterministic absence objects=%d want run/evidence/manifest", len(store.objects))
	}
}

func TestReconcileProbeIsBoundedAndMalformedResponsesDoNotProveAbsence(t *testing.T) {
	for _, tc := range []struct {
		name string
		ecr  fakeECR
	}{
		{name: "nil", ecr: fakeECR{nilOutput: true}},
		{name: "mismatched", ecr: fakeECR{mismatch: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, event := fixture(t)
			bounded := false
			tc.ecr.bounded = &bounded
			result, err := (Reconciler{Store: store, ECR: tc.ecr}).Handle(context.Background(), event)
			if err != nil || result.Status != "retry" || !bounded {
				t.Fatalf("malformed probe became definitive or was unbounded: result=%+v err=%v bounded=%v", result, err, bounded)
			}
		})
	}
}

func TestReconcileRawRequestRejectsUnknownFields(t *testing.T) {
	store, event := fixture(t)
	raw, _ := json.Marshal(event)
	raw = append(raw[:len(raw)-1], []byte(`,"token":"secret-value"}`)...)
	if _, err := (Reconciler{Store: store, ECR: fakeECR{}}).HandleRaw(context.Background(), raw); err == nil || strings.Contains(err.Error(), "secret-value") {
		t.Fatalf("unknown field was accepted or leaked: %v", err)
	}
}

func TestHandleRawRetainsActionableSafeFailures(t *testing.T) {
	for _, tc := range []struct {
		name, phase, code, detail string
		mutate                    func(*memoryStore, *Event)
	}{
		{name: "denied", phase: "provider_manifest_existence", code: "existence_check_failed", detail: "provider completion existence check failed", mutate: func(store *memoryStore, event *Event) {
			key, _ := artifacts.RunKey(event.RunID, manifests.ReviewResultPath(event.Provider, event.Provider, event.ProviderAttemptID))
			store.getErr[key] = testAPIError{code: "AccessDenied", status: 403}
		}},
		{name: "corrupt", phase: "provider_manifest_validation", code: "invalid_existing_manifest", detail: "existing provider completion manifest is invalid", mutate: func(store *memoryStore, event *Event) {
			key, _ := artifacts.RunKey(event.RunID, manifests.ReviewResultPath(event.Provider, event.Provider, event.ProviderAttemptID))
			store.objects[key] = []byte("not-json")
		}},
		{name: "malformed", phase: "launch_evidence", code: "malformed_cause", detail: "terminal task cause is malformed", mutate: func(_ *memoryStore, event *Event) {
			event.Cause = "{"
		}},
		{name: "non-launch error", phase: "launch_evidence", code: "non_launch_error", detail: "workflow error is not a task launch failure", mutate: func(_ *memoryStore, event *Event) {
			event.Error = "States.Timeout"
		}},
		{name: "started task", phase: "launch_evidence", code: "task_started", detail: "terminal task cause does not prove a pre-start failure", mutate: func(_ *memoryStore, event *Event) {
			event.Cause = mutateCause(t, event.Cause, func(cause map[string]any) { cause["StartedAt"] = "2026-09-12T03:46:12Z" })
		}},
		{name: "wrong task definition", phase: "launch_evidence", code: "cause_identity_mismatch", detail: "terminal task cause does not match the expected task", mutate: func(_ *memoryStore, event *Event) {
			event.Cause = mutateCause(t, event.Cause, func(cause map[string]any) {
				cause["TaskDefinitionArn"] = "arn:aws:ecs:us-east-1:123456789012:task-definition/other:1"
			})
		}},
		{name: "missing request", phase: "launch_evidence", code: "cause_request_missing", detail: "terminal task cause request is missing", mutate: func(_ *memoryStore, event *Event) {
			event.Cause = mutateCause(t, event.Cause, func(cause map[string]any) { delete(cause, "Overrides") })
		}},
		{name: "ambiguous request", phase: "launch_evidence", code: "cause_request_ambiguous", detail: "terminal task cause request is ambiguous", mutate: func(_ *memoryStore, event *Event) {
			event.Cause = mutateCause(t, event.Cause, func(cause map[string]any) {
				override := cause["Overrides"].(map[string]any)["ContainerOverrides"].([]any)[0].(map[string]any)
				environment := override["Environment"].([]any)
				override["Environment"] = append(environment, environment[0])
			})
		}},
		{name: "invalid request", phase: "launch_evidence", code: "cause_request_invalid", detail: "terminal task cause request is invalid", mutate: func(_ *memoryStore, event *Event) {
			event.Cause = mutateCause(t, event.Cause, func(cause map[string]any) {
				override := cause["Overrides"].(map[string]any)["ContainerOverrides"].([]any)[0].(map[string]any)
				override["Environment"].([]any)[0].(map[string]any)["Value"] = `{"secret-value":true}`
			})
		}},
		{name: "malformed failures", phase: "launch_evidence", code: "malformed_failures", detail: "terminal task cause Failures are malformed", mutate: func(_ *memoryStore, event *Event) {
			event.Error, event.Cause = "AmazonECS.Unknown", `{"Failures":[{"reason":""}]}`
		}},
		{name: "unselected", phase: "canonical_run", code: "unselected_provider", detail: "provider is not selected by the canonical run manifest", mutate: func(_ *memoryStore, event *Event) {
			event.Provider = "grok"
		}},
		{name: "invalid identity", phase: "request", code: "invalid_identity", detail: "launch reconciliation identity is invalid", mutate: func(_ *memoryStore, event *Event) {
			event.LaunchAttempt = -1
			event.Bucket = "Invalid_Bucket"
		}},
		{name: "invalid image evidence", phase: "request", code: "invalid_image_evidence", detail: "launch reconciliation image evidence is invalid", mutate: func(_ *memoryStore, event *Event) {
			event.ExpectedImage = "other@" + event.ImageDigest
		}},
		// An unsafe or absent execution ARN is an identity problem, not image evidence.
		{name: "unsafe execution arn", phase: "request", code: "invalid_identity", detail: "launch reconciliation identity is invalid", mutate: func(_ *memoryStore, event *Event) {
			event.ExecutionARN = "arn:aws:states:us-east-1:123456789012:execution:review:ghp_" + strings.Repeat("a", 36)
		}},
		{name: "missing execution arn", phase: "request", code: "invalid_identity", detail: "launch reconciliation identity is invalid", mutate: func(_ *memoryStore, event *Event) {
			event.ExecutionARN = ""
		}},
		{name: "missing expected cluster", phase: "request", code: "invalid_launch_configuration", detail: "launch reconciliation expected launch configuration is invalid", mutate: func(_ *memoryStore, event *Event) {
			event.ExpectedCluster = ""
		}},
		{name: "unsafe expected execution role", phase: "request", code: "invalid_launch_configuration", detail: "launch reconciliation expected launch configuration is invalid", mutate: func(_ *memoryStore, event *Event) {
			event.ExpectedExecutionRole = "arn:aws:iam::123456789012:role/ghp_" + strings.Repeat("a", 36)
		}},
		{name: "provider mismatch", phase: "canonical_run", code: "provider_mismatch", detail: "reviewer provider differs from frozen run settings", mutate: func(store *memoryStore, event *Event) {
			rewriteRun(t, store, event.RunID, func(run *prepare.Manifest) {
				run.Settings.Settings.Instances = []reviewsettings.Instance{{ID: "antigravity", Label: "Antigravity", Provider: "grok", Reviewer: reviewsettings.Reviewer{Enabled: true, Selection: reviewsettings.Selection{Model: "grok-4.6", Reasoning: "low"}}}}

			})
		}},
		// A disabled selected instance fails canonical manifest validation, so
		// the later selection_failed branch is unreachable from a stored run.
		{name: "run manifest disables the reviewer", phase: "canonical_run", code: "run_manifest_invalid", detail: "Prepare result: run settings disable selected reviewer antigravity", mutate: func(store *memoryStore, event *Event) {
			rewriteRun(t, store, event.RunID, func(run *prepare.Manifest) {
				reviewer := run.Settings.Settings.Instances[providerIndex("antigravity")].Reviewer
				reviewer.Enabled = false
				run.Settings.Settings.Instances[providerIndex("antigravity")].Reviewer = reviewer
			})
		}},
		{name: "invalid existing evidence", phase: "launch_evidence_validation", code: "invalid_existing_evidence", detail: "existing launch evidence is invalid", mutate: func(store *memoryStore, event *Event) {
			key, _ := artifacts.RunKey(event.RunID, "review/antigravity/antigravity/"+event.ProviderAttemptID+"/evidence/launch/0.json")
			store.objects[key] = []byte("not-json")
		}},
		{name: "run manifest for another run", phase: "canonical_run", code: "run_manifest_invalid", detail: "Prepare result: run manifest identity is invalid", mutate: func(store *memoryStore, event *Event) {
			rewriteRun(t, store, event.RunID, func(run *prepare.Manifest) { run.RunID = "qrstuvwxyzabcdef" })
		}},
		{name: "run manifest not JSON", phase: "canonical_run", code: "run_manifest_invalid", detail: "Prepare result gzip header is invalid", mutate: func(store *memoryStore, event *Event) {
			store.objects["runs/"+event.RunID+"/"+artifacts.PrepareResultPath] = []byte("{")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, event := fixture(t)
			tc.mutate(store, &event)
			raw, _ := json.Marshal(event)
			ctx := lambdacontext.NewContext(context.Background(), &lambdacontext.LambdaContext{AwsRequestID: "lambda-request-1"})
			logs := captureReconcileLogs(t)
			_, err := logctx.Lambda((Reconciler{Store: store, ECR: fakeECR{}}).HandleRaw).Invoke(ctx, raw)
			if err == nil {
				t.Fatal("failure unexpectedly succeeded")
			}
			var classified *reconciliationFailure
			if !errors.As(err, &classified) || classified.Phase != tc.phase || classified.Code != tc.code || reflect.TypeOf(err).Elem().Name() == "ReconciliationTransient" {
				t.Fatalf("wrong or retryable classification: %T %v", err, err)
			}
			record := logs.one(t, "provider_reconciliation_failure")
			want := map[string]any{"level": "ERROR", "phase": tc.phase, "code": tc.code, "detail": tc.detail, "provider_attempt_id": event.ProviderAttemptID,
				"execution_arn": event.ExecutionARN, "correlation_id": "lambda-request-1", "lambda_request_id": "lambda-request-1", "workflow_error": event.Error, "retryable": false}
			if tc.name != "invalid identity" {
				want["run_id"] = event.RunID
			}
			if tc.name == "unsafe execution arn" || tc.name == "missing execution arn" {
				want["execution_arn"] = ""
			}
			assertFields(t, record, want)
			// Only a validated event's launch attempt is logged.
			if attempt, logged := record["launch_attempt"]; tc.phase == "request" && logged || tc.phase != "request" && attempt != float64(event.LaunchAttempt) {
				t.Fatalf("launch_attempt=%v logged=%v for phase %s", attempt, logged, tc.phase)
			}
			if strings.Contains(logs.raw(), "secret-value") || strings.Contains(logs.raw(), "registryToken") {
				t.Fatalf("unsafe failure log: %s", logs.raw())
			}
			if tc.name == "invalid identity" {
				// An unbindable identity has no retained location.
				if record["path"] != "" || record["run_id"] != event.RunID {
					t.Fatalf("invalid identity was retained or lost its run: %v", record)
				}
				return
			}
			diagnostic := retainedDiagnostic(t, store)
			assertEvidenceSchema(t, "provider-reconciliation-failure.v2", []byte(diagnostic))
			var retained struct {
				Detail     string `json:"detail"`
				ReviewerID string `json:"reviewer_id"`
			}
			if err := json.Unmarshal([]byte(diagnostic), &retained); err != nil || retained.Detail != tc.detail || retained.ReviewerID != event.Provider {
				t.Fatalf("retained diagnostic lacks the detail or reviewer: %+v %v", retained, err)
			}
			if !strings.Contains(diagnostic, `"workflow_error":"`+event.Error+`"`) {
				t.Fatalf("original workflow error name missing: %s", diagnostic)
			}
			if !strings.Contains(diagnostic, `"phase":"`+tc.phase+`"`) || !strings.Contains(diagnostic, `"code":"`+tc.code+`"`) || !strings.Contains(diagnostic, `"correlation_id":"lambda-request-1"`) || !strings.Contains(diagnostic, safeExecution(event.ExecutionARN)) {
				t.Fatalf("retained diagnostic is incomplete: %s", diagnostic)
			}
			if tc.name == "denied" {
				if record["error_code"] != "AccessDenied" || record["service_request_id"] != "request-123" || record["aws_operation"] != "ListObjectsV2" || !strings.Contains(diagnostic, `"code":"AccessDenied"`) {
					t.Fatalf("service diagnosis missing: %v %s", record, diagnostic)
				}
			}
		})
	}
}

func TestHandleRawLogsDiagnosticPersistenceFailureAndReturnsOriginalError(t *testing.T) {
	store, event := fixture(t)
	logs := captureReconcileLogs(t)
	store.putErr = artifacts.ServiceFailure(context.Background(), "S3", "PutObject", "diagnostic-target", &smithy.GenericAPIError{Code: "AccessDenied", Message: "secret-value"})
	raw, _ := json.Marshal(event)
	_, err := (Reconciler{Store: store, ECR: fakeECR{}}).HandleRaw(context.Background(), raw)
	service, diagnosed := artifacts.ServiceDetails(err)
	if err == nil || !strings.Contains(err.Error(), "launch evidence could not be retained") || !diagnosed || service.Code != "AccessDenied" || strings.Contains(err.Error(), "secret-value") {
		t.Fatalf("original persistence failure was replaced or unsafe: %v", err)
	}
	assertFields(t, logs.one(t, "provider_reconciliation_failure"), map[string]any{"level": "ERROR", "phase": "launch_evidence_persistence", "code": "evidence_write_failed", "run_id": event.RunID, "provider_attempt_id": event.ProviderAttemptID})
	persistence := logs.one(t, "provider_reconciliation_diagnostic_persistence_failed")
	assertFields(t, persistence, map[string]any{"level": "ERROR", "phase": "diagnostic_persistence", "code": "write_failed", "original_phase": "launch_evidence_persistence",
		"original_code": "evidence_write_failed", "run_id": event.RunID, "provider_attempt_id": event.ProviderAttemptID, "execution_arn": event.ExecutionARN})
	if persistence["error_code"] != "AccessDenied" || persistence["aws_operation"] != "PutObject" {
		t.Fatalf("persistence service diagnosis missing: %v", persistence)
	}
	if strings.Contains(logs.raw(), "secret-value") {
		t.Fatalf("persistence fallback log is unsafe: %s", logs.raw())
	}
}

// Only retryable S3 service failures surface as ReconciliationTransient, the
// errorType the workflow's Retry matches; deterministic failures are not retried.
func TestHandleRawReturnsTransientTypeOnlyForRetryableStorageFailures(t *testing.T) {
	for _, tc := range []struct {
		name      string
		err       error
		transient bool
	}{
		{name: "server error", err: testAPIError{code: "InternalError", status: 500}, transient: true},
		{name: "throttled", err: testAPIError{code: "SlowDown", status: 503}, transient: true},
		{name: "timeout after SDK retries", err: fmt.Errorf("exhausted: %w", context.DeadlineExceeded), transient: true},
		{name: "connection failure after SDK retries", err: &smithyhttp.RequestSendError{Err: errors.New("connection reset")}, transient: true},
		{name: "access denied", err: testAPIError{code: "AccessDenied", status: 403}},
		{name: "request failure without a response", err: errors.New("request could not be signed")},
		{name: "cancelled", err: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, event := fixture(t)
			key, _ := artifacts.RunKey(event.RunID, manifests.ReviewResultPath(event.Provider, event.Provider, event.ProviderAttemptID))
			store.getErr[key] = tc.err
			raw, _ := json.Marshal(event)
			logs := captureReconcileLogs(t)
			_, err := lambda.NewHandler((Reconciler{Store: store, ECR: fakeECR{}}).HandleRaw).Invoke(context.Background(), raw)
			if err == nil {
				t.Fatal("storage failure succeeded")
			}
			// aws-lambda-go reports a pointer error's element type name as errorType.
			errorType := reflect.TypeOf(err).Elem().Name()
			if (errorType == "ReconciliationTransient") != tc.transient {
				t.Fatalf("errorType=%s transient=%v: %v", errorType, tc.transient, err)
			}
			assertFields(t, logs.one(t, "provider_reconciliation_failure"), map[string]any{"level": "ERROR", "phase": "provider_manifest_existence", "code": "existence_check_failed", "retryable": tc.transient})
			if !tc.transient {
				return
			}
			var transient *ReconciliationTransient
			if !errors.As(err, &transient) || transient.Phase != "provider_manifest_existence" || transient.Code != "existence_check_failed" || !errors.Is(err, tc.err) {
				t.Fatalf("transient lost its classification or cause: %#v", err)
			}
			if !strings.Contains(err.Error(), "provider completion existence check failed") || strings.Contains(err.Error(), "redacted") {
				t.Fatalf("transient message is not MAR-authored: %s", err)
			}
		})
	}
}

func TestHandleRawCorrelatesRejectedRequests(t *testing.T) {
	store, event := fixture(t)
	valid, _ := json.Marshal(event)
	for _, tc := range []struct {
		name, raw, detail string
		identity          bool
	}{
		{name: "unknown field", raw: string(valid[:len(valid)-1]) + `,"token":"secret-value"}`, detail: "launch reconciliation request has an unknown field", identity: true},
		{name: "wrong type", raw: strings.Replace(string(valid), `"launch_attempt":0`, `"launch_attempt":"secret-value"`, 1), detail: "launch reconciliation request has a field of the wrong type", identity: true},
		{name: "malformed", raw: `{"run_id":"secret-value"`, detail: "launch reconciliation request is not one JSON object"},
		{name: "not an object", raw: `["secret-value"]`, detail: "launch reconciliation request is not one JSON object"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store.objects = map[string][]byte{"runs/" + event.RunID + "/" + artifacts.PrepareResultPath: store.objects["runs/"+event.RunID+"/"+artifacts.PrepareResultPath]}
			ctx := lambdacontext.NewContext(context.Background(), &lambdacontext.LambdaContext{AwsRequestID: "lambda-request-2"})
			logs := captureReconcileLogs(t)
			_, err := logctx.Lambda(func(ctx context.Context) error {
				// Lambda rejects malformed JSON before dispatch. Pass the inner
				// request to the reconciler to exercise its own rejection path.
				_, err := (Reconciler{Store: store, ECR: fakeECR{}}).HandleRaw(ctx, json.RawMessage(tc.raw))
				return err
			}).Invoke(ctx, nil)
			if err == nil || err.Error() != tc.detail {
				t.Fatalf("wrong rejection: %v", err)
			}
			want := map[string]any{"level": "ERROR", "phase": "request", "code": "invalid_request", "detail": tc.detail, "lambda_request_id": "lambda-request-2"}
			if tc.identity {
				for k, v := range map[string]any{"run_id": event.RunID, "provider": event.Provider, "provider_attempt_id": event.ProviderAttemptID, "execution_arn": event.ExecutionARN, "workflow_error": event.Error} {
					want[k] = v
				}
			}
			record := logs.one(t, "provider_reconciliation_failure")
			assertFields(t, record, want)
			for _, key := range []string{"launch_attempt", "run_id"} {
				if _, present := record[key]; present && (key == "launch_attempt" || !tc.identity) {
					t.Fatalf("untrusted %s was written: %v", key, record)
				}
			}
			if strings.Contains(logs.raw(), "secret-value") {
				t.Fatalf("rejected request leaked: %s", logs.raw())
			}
			found := false
			for key, body := range store.objects {
				if strings.Contains(key, "/evidence/reconciliation-failures/") {
					found = true
					assertEvidenceSchema(t, "provider-reconciliation-failure.v2", body)
				}
			}
			if found != tc.identity {
				t.Fatalf("retained=%v want %v", found, tc.identity)
			}
		})
	}
}

// The workflow always states the launch attempt. A request without it is
// reconciled as attempt 0 but is not logged as the first launch; a stated
// attempt is logged with the value the reconciler used, however it is spelled.
func TestHandleRawLogsLaunchAttemptOnlyWhenStated(t *testing.T) {
	for _, tc := range []struct {
		name, fields string
		logged       bool
		used         int
	}{
		{name: "omitted"},
		{name: "null", fields: `"launch_attempt":null,`},
		{name: "other case", fields: `"Launch_Attempt":1,`, logged: true, used: 1},
		{name: "duplicate null", fields: `"launch_attempt":1,"launch_attempt":null,`, logged: true, used: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, event := fixture(t)
			valid, _ := json.Marshal(event)
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(valid, &fields); err != nil || string(fields["launch_attempt"]) != "0" {
				t.Fatalf("fixture does not state the first launch: %s", valid)
			}
			delete(fields, "launch_attempt")
			rest, _ := json.Marshal(fields)
			raw := "{" + tc.fields + string(rest[1:])
			logs := captureReconcileLogs(t)
			ctx := lambdacontext.NewContext(context.Background(), &lambdacontext.LambdaContext{AwsRequestID: "lambda-request-9"})
			if _, err := logctx.Lambda((Reconciler{Store: store, ECR: fakeECR{}}).HandleRaw).Invoke(ctx, json.RawMessage(raw)); err != nil {
				t.Fatal(err)
			}
			record := logs.one(t, "provider_launch_reconciliation")
			attempt, logged := record["launch_attempt"]
			if logged != tc.logged || logged && attempt != float64(tc.used) || record["next_launch_attempt"] != float64(tc.used+1) {
				t.Fatalf("launch attempt logged=%v %v, want logged=%v used=%d: %v", logged, attempt, tc.logged, tc.used, record)
			}
		})
	}
}

func TestHandleRawLogsEverySuccessfulOutcome(t *testing.T) {
	ctx := lambdacontext.NewContext(context.Background(), &lambdacontext.LambdaContext{AwsRequestID: logbudget.RequestID})
	invoke := func(t *testing.T, r Reconciler, event Event) map[string]any {
		t.Helper()
		logs := captureReconcileLogs(t)
		raw, _ := json.Marshal(event)
		if _, err := logctx.LambdaWithStart(r.HandleRaw).Invoke(ctx, raw); err != nil {
			t.Fatal(err)
		}
		record := logs.one(t, "provider_launch_reconciliation")
		assertFields(t, record, map[string]any{"run_id": event.RunID, "reviewer_id": event.Provider, "provider": event.Provider, "provider_attempt_id": event.ProviderAttemptID,
			"execution_arn": event.ExecutionARN, "workflow_error": event.Error, "lambda_request_id": logbudget.RequestID})
		assertFields(t, record, map[string]any{"launch_attempt": float64(event.LaunchAttempt)})
		logbudgettest.Check(t, logbudget.Reconcile, logs.buf.Bytes())
		return record
	}
	probeStatus := func(record map[string]any) any {
		probe, _ := record["ecr_probe"].(map[string]any)
		return probe["status"]
	}
	t.Run("pull failure retries then records at the final attempt", func(t *testing.T) {
		store, event := fixture(t)
		r := Reconciler{Store: store, ECR: fakeECR{}}
		record := invoke(t, r, event)
		assertFields(t, record, map[string]any{"level": "DEBUG", "status": "retry", "reason": "pull_failure_retryable", "next_launch_attempt": float64(1), "evidence_path": "review/antigravity/antigravity/" + event.ProviderAttemptID + "/evidence/launch/0.json"})
		if probeStatus(record) != "found" {
			t.Fatalf("probe result missing: %v", record)
		}
		event.LaunchAttempt = maxLaunchTry
		assertFields(t, invoke(t, r, event), map[string]any{"level": "WARN", "status": "recorded", "reason": "final_attempt"})
		assertFields(t, invoke(t, r, event), map[string]any{"level": "DEBUG", "status": "recorded", "reason": "existing_completion"})
	})
	t.Run("deterministic absence records", func(t *testing.T) {
		store, event := fixture(t)
		record := invoke(t, Reconciler{Store: store, ECR: fakeECR{notFound: true}}, event)
		assertFields(t, record, map[string]any{"level": "WARN", "status": "recorded", "reason": "not_retryable"})
		if probeStatus(record) != "not_found" || record["manifest_sha256"] == "" {
			t.Fatalf("recorded outcome is not explained: %v", record)
		}
	})
	t.Run("initialization failure retries unless the image is absent", func(t *testing.T) {
		for notFound, want := range map[bool][2]string{false: {"retry", "initialization_failure_retryable"}, true: {"recorded", "not_retryable"}} {
			store, event := fixture(t)
			event.Cause = mutateCause(t, event.Cause, func(cause map[string]any) {
				cause["StoppedReason"] = "ResourceInitializationError: unable to pull secrets or registry auth: request send failed"
			})
			assertFields(t, invoke(t, Reconciler{Store: store, ECR: fakeECR{notFound: notFound}}, event), map[string]any{"status": want[0], "reason": want[1]})
		}
	})
	t.Run("placement failure retries", func(t *testing.T) {
		store, event := fixture(t)
		event.Error, event.Cause = "AmazonECS.Unknown", `{"Failures":[{"reason":"RESOURCE:MEMORY","detail":"no capacity"}]}`
		assertFields(t, invoke(t, Reconciler{Store: store, ECR: fakeECR{}}, event), map[string]any{"level": "DEBUG", "status": "retry", "reason": "placement_failure_retryable"})
	})
	t.Run("bare API error retries without evidence", func(t *testing.T) {
		store, event := fixture(t)
		event.Error, event.Cause = "ECS.ServerException", "An error occurred (ServerException) when calling the RunTask operation"
		record := invoke(t, Reconciler{Store: store, ECR: fakeECR{}}, event)
		assertFields(t, record, map[string]any{"level": "DEBUG", "status": "retry", "reason": "bare_ecs_api_error", "next_launch_attempt": float64(1)})
		if _, ok := record["ecr_probe"]; ok {
			t.Fatalf("bare API retry claimed a probe: %v", record)
		}
	})
}

// rewriteRun replaces the stored canonical run manifest with a mutated copy.
func rewriteRun(t *testing.T, store *memoryStore, runID string, mutate func(*prepare.Manifest)) {
	t.Helper()
	key := "runs/" + runID + "/" + artifacts.PrepareResultPath
	loaded, err := stage.LoadRunManifest(t.Context(), store, "mar-dev-bucket", runID)
	if err != nil {
		t.Fatal(err)
	}
	run := loaded.Manifest
	mutate(&run)
	raw, err := json.Marshal(run)
	if err != nil {
		t.Fatal(err)
	}
	store.objects[key] = testevidence.Preparation(t, raw, []byte("d"))
}

func assertEvidenceSchema(t *testing.T, name string, raw []byte) {
	t.Helper()
	path, err := filepath.Abs(filepath.Join("..", "..", "schemas", name+".schema.json"))
	if err != nil {
		t.Fatal(err)
	}
	schema, err := jsonschema.NewCompiler().Compile(path)
	if err != nil {
		t.Fatal(err)
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatal(err)
	}
	if err := schema.Validate(value); err != nil {
		t.Fatalf("produced %s violates shared contract: %v", name, err)
	}
}

func retainedDiagnostic(t *testing.T, store *memoryStore) string {
	t.Helper()
	for key, body := range store.objects {
		if strings.Contains(key, "/evidence/reconciliation-failures/") {
			return string(body)
		}
	}
	t.Fatal("reconciliation failure diagnostic was not retained")
	return ""
}

type capturedLogs struct{ buf *bytes.Buffer }

// captureReconcileLogs installs the production slog JSON handler into a buffer.
func captureReconcileLogs(t *testing.T) capturedLogs {
	t.Helper()
	var buf bytes.Buffer
	previous := slog.Default()
	t.Setenv("MAR_LOG_LEVEL", "DEBUG")
	logctx.Start(&buf, "launchreconcile")
	t.Cleanup(func() { slog.SetDefault(previous) })
	return capturedLogs{&buf}
}

func (l capturedLogs) raw() string { return l.buf.String() }

// one returns the single record with msg, failing on none or several.
func (l capturedLogs) one(t *testing.T, msg string) map[string]any {
	t.Helper()
	var found []map[string]any
	for _, line := range bytes.Split(bytes.TrimSpace(l.buf.Bytes()), []byte("\n")) {
		var record map[string]any
		if err := json.Unmarshal(line, &record); err != nil {
			t.Fatalf("log line is not JSON: %s", line)
		}
		if record["msg"] == msg {
			found = append(found, record)
		}
	}
	if len(found) != 1 {
		t.Fatalf("want one %s record, got %d: %s", msg, len(found), l.raw())
	}
	return found[0]
}

func assertFields(t *testing.T, record map[string]any, want map[string]any) {
	t.Helper()
	for key, value := range want {
		if got, ok := record[key]; !ok && value != "" || ok && got != value {
			t.Fatalf("%s=%v want %v in %v", key, got, value, record)
		}
	}
}

func mutateCause(t *testing.T, raw string, mutate func(map[string]any)) string {
	t.Helper()
	var cause map[string]any
	if err := json.Unmarshal([]byte(raw), &cause); err != nil {
		t.Fatal(err)
	}
	mutate(cause)
	out, err := json.Marshal(cause)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func TestReconcileAcceptsStepFunctionsECSMillisecondTimestamps(t *testing.T) {
	store, event := fixture(t)
	var cause map[string]any
	if err := json.Unmarshal([]byte(event.Cause), &cause); err != nil {
		t.Fatal(err)
	}
	cause["CreatedAt"] = int64(1789184759913)
	cause["PullStartedAt"] = int64(1789184770370)
	cause["PullStoppedAt"] = int64(1789184801158)
	cause["StoppedAt"] = int64(1789184824142)
	delete(cause["Containers"].([]any)[0].(map[string]any), "Reason")
	raw, _ := json.Marshal(cause)
	event.Cause = string(raw)
	result, err := (Reconciler{Store: store, ECR: fakeECR{}}).Handle(context.Background(), event)
	if err != nil || result.Status != "retry" {
		t.Fatalf("millisecond cause rejected: %+v %v", result, err)
	}
	evidence := string(store.objects["runs/"+event.RunID+"/"+result.EvidencePath])
	if !strings.Contains(evidence, "2026-09-12T03:45:59.913Z") || !strings.Contains(evidence, "2026-09-12T03:47:04.142Z") {
		t.Fatalf("millisecond timestamps were misread: %s", evidence)
	}
	if !strings.Contains(evidence, `"container_reason": "unavailable"`) {
		t.Fatalf("missing container reason was not explicit: %s", evidence)
	}
}

func TestReconcileRecordsAmazonECSUnknownFailuresWithoutTaskProof(t *testing.T) {
	store, event := fixture(t)
	event.Error = "AmazonECS.Unknown"
	event.Cause = `{"Failures":[{"arn":"arn:aws:ecs:us-east-1:123456789012:cluster/cluster","reason":"RESOURCE:MEMORY","detail":"no capacity"}]}`
	got, err := (Reconciler{Store: store, ECR: fakeECR{}}).Handle(context.Background(), event)
	if err != nil || got.Status != "retry" {
		t.Fatalf("capacity failure was not recorded for retry: %+v %v", got, err)
	}
	raw := store.objects["runs/"+event.RunID+"/"+got.EvidencePath]
	assertEvidenceSchema(t, "provider-launch-evidence.v1", raw)
	if !strings.Contains(string(raw), `"error": "AmazonECS.Unknown"`) || !strings.Contains(string(raw), `"reason": "RESOURCE:MEMORY"`) || strings.Contains(string(raw), `"task"`) {
		t.Fatalf("failures evidence missing or claimed task-start proof: %s", raw)
	}
	event.LaunchAttempt = maxLaunchTry
	recorded, err := (Reconciler{Store: store, ECR: fakeECR{}}).Handle(context.Background(), event)
	if err != nil || recorded.Status != "recorded" || recorded.ManifestSHA256 == "" {
		t.Fatalf("exhausted failures were not committed: %+v %v", recorded, err)
	}
}

func TestReconcileRetriesCapacityFailureWhenMixedWithDeterministicPullMiss(t *testing.T) {
	store, event := fixture(t)
	event.Error = "AmazonECS.Unknown"
	event.Cause = `{"Failures":[{"reason":"CannotPullContainerError: image manifest unavailable"},{"reason":"RESOURCE:MEMORY","detail":"no capacity"}]}`
	got, err := (Reconciler{Store: store, ECR: fakeECR{notFound: true}}).Handle(context.Background(), event)
	if err != nil || got.Status != "retry" {
		t.Fatalf("capacity failure after a not-found pull miss was not retried: %+v %v", got, err)
	}
}

func TestReconcileRejectsFailuresPayloadUnderStatesTaskFailed(t *testing.T) {
	store, event := fixture(t)
	event.Cause = `{"Failures":[{"reason":"RESOURCE:MEMORY","detail":"no capacity"}]}`
	if _, err := (Reconciler{Store: store, ECR: fakeECR{}}).Handle(context.Background(), event); err == nil {
		t.Fatal("States.TaskFailed failures payload was accepted")
	}
	if len(store.objects) != 1 {
		t.Fatalf("invalid TaskFailed cause wrote %d objects", len(store.objects)-1)
	}
}

func TestReconcileRecordsAmazonECSExceptionFailuresWithoutTreatingThemAsBareAPIErrors(t *testing.T) {
	store, event := fixture(t)
	event.Error = "ECS.AmazonECSException"
	event.Cause = `{"Failures":[{"reason":"RESOURCE:MEMORY","detail":"no capacity"}]}`
	got, err := (Reconciler{Store: store, ECR: fakeECR{}}).Handle(context.Background(), event)
	if err != nil || got.Status != "retry" || got.EvidencePath == "" {
		t.Fatalf("AmazonECSException failures were treated as a bare API error: %+v %v", got, err)
	}
}

func TestReconcileAcceptsBothECSFailureJSONCasings(t *testing.T) {
	for _, cause := range []string{
		`{"failures":[{"arn":"arn:aws:ecs:us-east-1:123456789012:cluster/cluster","reason":"RESOURCE:MEMORY","detail":"no capacity"}]}`,
		`{"Failures":[{"Arn":"arn:aws:ecs:us-east-1:123456789012:cluster/cluster","Reason":"RESOURCE:MEMORY","Detail":"no capacity"}]}`,
	} {
		store, event := fixture(t)
		event.Error = "AmazonECS.Unknown"
		event.Cause = cause
		got, err := (Reconciler{Store: store, ECR: fakeECR{}}).Handle(context.Background(), event)
		if err != nil || got.Status != "retry" {
			t.Fatalf("failure casing was rejected: %+v %v cause=%s", got, err, cause)
		}
		raw := store.objects["runs/"+event.RunID+"/"+got.EvidencePath]
		if !strings.Contains(string(raw), `"reason": "RESOURCE:MEMORY"`) || strings.Contains(string(raw), `"task"`) {
			t.Fatalf("retained failures were not canonical: %s", raw)
		}
	}
}

func TestReconcileRetriesAPILaunchErrorsWithoutInventingOutcome(t *testing.T) {
	for _, name := range []string{"ECS.ServerException", "ECS.AmazonECSException"} {
		store, event := fixture(t)
		event.Error, event.Cause = name, "An error occurred (ServerException) when calling the RunTask operation"
		got, err := (Reconciler{Store: store, ECR: fakeECR{}}).Handle(context.Background(), event)
		if err != nil || got.Status != "retry" || got.EvidencePath != "" || got.ManifestSHA256 != "" || len(store.objects) != 1 {
			t.Fatalf("%s did not retry without evidence: %+v %v objects=%d", name, got, err, len(store.objects))
		}
		// At the final launch attempt no outcome can be proven: the branch stays
		// unreconciled with its own code rather than a generic cause failure.
		event.LaunchAttempt = maxLaunchTry
		_, err = (Reconciler{Store: store, ECR: fakeECR{}}).Handle(context.Background(), event)
		var classified *reconciliationFailure
		if !errors.As(err, &classified) || classified.Phase != "launch_evidence" || classified.Code != "launch_api_retries_exhausted" || len(store.objects) != 1 {
			t.Fatalf("exhausted %s synthesized an absent outcome or lost its classification: %v objects=%d", name, err, len(store.objects))
		}
	}
}

func TestReconcileDoesNotRetryOversizedOrJSONScalarAPICauses(t *testing.T) {
	oversized := strings.Repeat("x", maxCauseBytes+1)
	for _, name := range []string{"ECS.ServerException", "ECS.AmazonECSException"} {
		for _, cause := range []string{oversized, "null", `"message"`, "true", "1"} {
			store, event := fixture(t)
			event.Error, event.Cause = name, cause
			got, err := (Reconciler{Store: store, ECR: fakeECR{}}).Handle(context.Background(), event)
			if err == nil || got.Status == "retry" {
				t.Fatalf("%s cause %q was retried: %+v %v", name, cause[:min(len(cause), 32)], got, err)
			}
			if len(store.objects) != 1 {
				t.Fatalf("%s wrote %d objects", name, len(store.objects)-1)
			}
		}
		store, event := fixture(t)
		event.Error, event.Cause = name, strings.Repeat("x", maxCauseBytes)
		got, err := (Reconciler{Store: store, ECR: fakeECR{}}).Handle(context.Background(), event)
		if err != nil || got.Status != "retry" {
			t.Fatalf("max-sized bare %s was not retried: %+v %v", name, got, err)
		}
	}
}

func TestReconcileAPIErrorRetryClassification(t *testing.T) {
	assertBareRetry := func(t *testing.T, errName, cause string) {
		t.Helper()
		store, event := fixture(t)
		event.Error, event.Cause = errName, cause
		got, err := (Reconciler{Store: store, ECR: fakeECR{}}).Handle(context.Background(), event)
		if err != nil || got.Status != "retry" || got.EvidencePath != "" || len(store.objects) != 1 {
			t.Fatalf("%s: %+v %v objects=%d", errName, got, err, len(store.objects))
		}
	}
	assertUnreconciled := func(t *testing.T, errName, cause string) {
		t.Helper()
		store, event := fixture(t)
		event.Error, event.Cause = errName, cause
		got, err := (Reconciler{Store: store, ECR: fakeECR{}}).Handle(context.Background(), event)
		if err == nil || got.Status == "retry" {
			t.Fatalf("%s was retried: %+v %v", errName, got, err)
		}
		if len(store.objects) != 1 {
			t.Fatalf("%s wrote %d objects", errName, len(store.objects)-1)
		}
	}
	for _, errName := range []string{"ECS.ServerException", "ECS.AmazonECSException"} {
		t.Run("plaintext "+errName, func(t *testing.T) {
			assertBareRetry(t, errName, "An error occurred (ServerException) when calling the RunTask operation")
		})
		t.Run("rate envelope "+errName, func(t *testing.T) {
			assertBareRetry(t, errName, `{"Message":"Rate exceeded"}`)
		})
		t.Run("typed envelope "+errName, func(t *testing.T) {
			assertBareRetry(t, errName, `{"__type":"ServerException","message":"Service unavailable"}`)
		})
		t.Run("malformed object "+errName, func(t *testing.T) {
			assertUnreconciled(t, errName, `{not-json`)
		})
		t.Run("malformed array "+errName, func(t *testing.T) {
			assertUnreconciled(t, errName, `[broken`)
		})
		t.Run("json string "+errName, func(t *testing.T) {
			assertUnreconciled(t, errName, `"message"`)
		})
		t.Run("json null "+errName, func(t *testing.T) {
			assertUnreconciled(t, errName, "null")
		})
		t.Run("json true "+errName, func(t *testing.T) {
			assertUnreconciled(t, errName, "true")
		})
		t.Run("json number "+errName, func(t *testing.T) {
			assertUnreconciled(t, errName, "1")
		})
		t.Run("task identity "+errName, func(t *testing.T) {
			assertUnreconciled(t, errName, `{"TaskArn":"arn:aws:ecs:us-east-1:123456789012:task/cluster/task-id","StopCode":"TaskFailedToStart"}`)
		})
		t.Run("uppercase task identity "+errName, func(t *testing.T) {
			assertUnreconciled(t, errName, `{"TASKARN":"arn:aws:ecs:us-east-1:123456789012:task/cluster/task-id","STOPCODE":"TaskFailedToStart","CONTAINERS":[]}`)
		})
		t.Run("mixed-case task identity "+errName, func(t *testing.T) {
			assertUnreconciled(t, errName, `{"TaskARN":"arn:aws:ecs:us-east-1:123456789012:task/cluster/task-id","StopCODE":"EssentialContainerExited"}`)
		})
		t.Run("failures "+errName, func(t *testing.T) {
			assertUnreconciled(t, errName, `{"Failures":[{"reason":""}]}`)
		})
		t.Run("uppercase failures "+errName, func(t *testing.T) {
			assertUnreconciled(t, errName, `{"FAILURES":[{"REASON":"RESOURCE:MEMORY"}]}`)
		})
		t.Run("oversized "+errName, func(t *testing.T) {
			assertUnreconciled(t, errName, strings.Repeat("x", maxCauseBytes+1))
		})
	}
}

func TestReconcileDoesNotRetryStructuredAmazonECSExceptionThatFailsProof(t *testing.T) {
	t.Run("started task", func(t *testing.T) {
		store, event := fixture(t)
		event.Error = "ECS.AmazonECSException"
		var cause map[string]any
		if err := json.Unmarshal([]byte(event.Cause), &cause); err != nil {
			t.Fatal(err)
		}
		cause["StartedAt"] = "2026-09-12T03:46:12Z"
		raw, err := json.Marshal(cause)
		if err != nil {
			t.Fatal(err)
		}
		event.Cause = string(raw)
		got, err := (Reconciler{Store: store, ECR: fakeECR{}}).Handle(context.Background(), event)
		if err == nil || got.Status == "retry" || !strings.Contains(err.Error(), "does not prove") {
			t.Fatalf("started AmazonECSException cause was retried: %+v %v", got, err)
		}
		if len(store.objects) != 1 {
			t.Fatalf("started AmazonECSException wrote %d objects", len(store.objects)-1)
		}
	})
	t.Run("wrong run", func(t *testing.T) {
		store, event := fixture(t)
		event.Error = "ECS.AmazonECSException"
		var cause map[string]any
		if err := json.Unmarshal([]byte(event.Cause), &cause); err != nil {
			t.Fatal(err)
		}
		overrides := cause["Overrides"].(map[string]any)
		containers := overrides["ContainerOverrides"].([]any)
		environment := containers[0].(map[string]any)["Environment"].([]any)
		environment[0].(map[string]any)["Value"] = strings.Replace(environment[0].(map[string]any)["Value"].(string), event.RunID, "wrongrunidentity0", 1)
		raw, err := json.Marshal(cause)
		if err != nil {
			t.Fatal(err)
		}
		event.Cause = string(raw)
		got, handleErr := (Reconciler{Store: store, ECR: fakeECR{}}).Handle(context.Background(), event)
		if handleErr == nil || got.Status == "retry" || !strings.Contains(handleErr.Error(), "does not match") {
			t.Fatalf("mis-bound AmazonECSException cause was retried: %+v %v", got, handleErr)
		}
	})
}

func TestReconcileRejectsMalformedFailuresWithoutFallingThroughToTask(t *testing.T) {
	tooMany := make([]string, 17)
	for i := range tooMany {
		tooMany[i] = `{"reason":"RESOURCE:MEMORY"}`
	}
	for _, cause := range []string{
		`{"Failures":[{"reason":""}]}`,
		`{"Failures":[` + strings.Join(tooMany, ",") + `]}`,
		`{"failures":[{"reason":"` + strings.Repeat("x", 2049) + `"}]}`,
	} {
		store, event := fixture(t)
		event.Error = "AmazonECS.Unknown"
		event.Cause = cause
		if _, err := (Reconciler{Store: store, ECR: fakeECR{}}).Handle(context.Background(), event); err == nil {
			t.Fatalf("malformed Failures were accepted: %s", cause)
		}
		if len(store.objects) != 1 {
			t.Fatalf("malformed Failures wrote %d objects", len(store.objects)-1)
		}
	}
	store, event := fixture(t)
	event.Error = "ECS.AmazonECSException"
	event.Cause = `{"Failures":[{"reason":""}]}`
	got, err := (Reconciler{Store: store, ECR: fakeECR{}}).Handle(context.Background(), event)
	if err == nil || got.Status == "retry" {
		t.Fatalf("malformed AmazonECSException Failures were retried as a bare API error: %+v %v", got, err)
	}
}

func TestReconcileAcceptsAmazonECSUnknownTaskFailedToStartCause(t *testing.T) {
	store, event := fixture(t)
	event.Error = "AmazonECS.Unknown"
	got, err := (Reconciler{Store: store, ECR: fakeECR{}}).Handle(context.Background(), event)
	if err != nil || got.Status != "retry" {
		t.Fatalf("TaskFailedToStart under AmazonECS.Unknown rejected: %+v %v", got, err)
	}
}

func TestRetryableNormalizationPullFromLiveECSCause(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "live-task-failed-to-start.json"))
	if err != nil {
		t.Fatal(err)
	}
	var live map[string]any
	if err := json.Unmarshal(raw, &live); err != nil {
		t.Fatal(err)
	}
	expected := NormalizationPullFailure{
		RunID: "abcdefghijklmnop", Bucket: "mar-dev-bucket", Provider: "claude", ReviewerID: "claude-low",
		ProviderAttemptID: "claudeattempt01", ConsolidationAttemptID: "normalization0001",
		ClusterARN: live["ClusterArn"].(string), TaskDefinitionARN: live["TaskDefinitionArn"].(string),
		Image: live["Containers"].([]any)[0].(map[string]any)["Image"].(string),
	}
	request, _ := json.Marshal(map[string]any{
		"run_id": expected.RunID, "bucket": expected.Bucket, "provider": expected.Provider,
		"reviewer_id": expected.ReviewerID, "provider_attempt_id": expected.ProviderAttemptID,
		"normalization_attempt_id": expected.ConsolidationAttemptID, "fixture": false,
	})
	live["Overrides"].(map[string]any)["ContainerOverrides"].([]any)[0].(map[string]any)["Environment"].([]any)[0].(map[string]any)["Value"] = string(request)
	encoded, _ := json.Marshal(live)
	cause := string(encoded)
	if !RetryableNormalizationPull("States.TaskFailed", cause, expected) {
		t.Fatal("live pre-start image-pull cause was not retryable")
	}

	const prefix = "ResourceInitializationError: unable to pull secrets or registry auth: execution resource retrieval failed: "
	const ssmTLS = prefix + `unable to retrieve secrets from ssm: service call has been retried 2 time(s): operation error SSM: GetParameters, exceeded maximum number of attempts, 3, https response error StatusCode: 0, RequestID: , request send failed, Post "https://ssm.us-east-1.amazonaws.com/": tls: failed to verify certificate: x509: certificate is valid for ssm-fips.us-east-1.amazonaws.com, ssm-fips.us-east-1.api.aws, not ssm.us-east-1.amazonaws.com`
	for _, tc := range []struct{ reason, status string }{
		{ssmTLS, "retry"},
		{prefix + "unable to retrieve ecr registry auth: RequestError: send request failed: i/o timeout", "retry"},
		{prefix + "StatusCode: 503", "retry"},
		{prefix + "StatusCode: 400, ThrottlingException: Rate exceeded", "retry"},
		{prefix + "AccessDeniedException: request send failed", "recorded"},
		{prefix + "ParameterNotFound: missing secret", "recorded"},
		{prefix + "StatusCode: 400, ValidationException: context deadline exceeded", "recorded"},
		{"ResourceInitializationError: failed to initialize logging driver: i/o timeout", "recorded"},
	} {
		store, event := fixture(t)
		fail := func(task map[string]any) {
			task["StoppedReason"] = tc.reason
			delete(task, "PullStartedAt")
			delete(task, "PullStoppedAt")
		}
		event.Cause = mutateCause(t, string(raw), fail)
		if RetryableNormalizationPull("States.TaskFailed", mutateCause(t, cause, fail), expected) != (tc.status == "retry") {
			t.Errorf("wrong normalization retry verdict for %s", tc.reason)
		}
		got, err := (Reconciler{Store: store, ECR: fakeECR{}}).Handle(t.Context(), event)
		if err != nil || got.Status != tc.status {
			t.Fatalf("%s: got %+v %v, want %s", tc.reason, got, err, tc.status)
		}
		assertEvidenceSchema(t, "provider-launch-evidence.v1", store.objects["runs/"+event.RunID+"/"+got.EvidencePath])
	}
	for _, tc := range []struct {
		name   string
		change func(map[string]any, *NormalizationPullFailure)
	}{
		{"container started", func(task map[string]any, _ *NormalizationPullFailure) {
			task["Containers"].([]any)[0].(map[string]any)["StartedAt"] = 1789184801158
		}},
		{"task started", func(task map[string]any, _ *NormalizationPullFailure) { task["StartedAt"] = 1789184801158 }},
		{"container exited", func(task map[string]any, _ *NormalizationPullFailure) {
			task["Containers"].([]any)[0].(map[string]any)["ExitCode"] = 1
		}},
		{"different task definition", func(_ map[string]any, want *NormalizationPullFailure) { want.TaskDefinitionARN += ":other" }},
		{"different image", func(_ map[string]any, want *NormalizationPullFailure) { want.Image += "other" }},
		{"different branch", func(_ map[string]any, want *NormalizationPullFailure) { want.ProviderAttemptID = "otherattempt0001" }},
		{"not a pull failure", func(task map[string]any, _ *NormalizationPullFailure) { task["StoppedReason"] = "OutOfMemoryError" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, reason := range []string{live["StoppedReason"].(string), ssmTLS} {
				want := expected
				task := mutateCause(t, cause, func(task map[string]any) {
					task["StoppedReason"] = reason
					tc.change(task, &want)
				})
				if RetryableNormalizationPull("States.TaskFailed", task, want) {
					t.Fatalf("unproven pre-start launch failure was retried: %s", reason)
				}
			}
		})
	}
	if RetryableNormalizationPull("AmazonECS.Unknown", cause, expected) || RetryableNormalizationPull("States.TaskFailed", "{", expected) {
		t.Fatal("wrong error or malformed cause was retried")
	}
}

func TestReconcileAcceptsPendingContainerAndZeroStartedAt(t *testing.T) {
	store, event := fixture(t)
	var cause map[string]any
	if err := json.Unmarshal([]byte(event.Cause), &cause); err != nil {
		t.Fatal(err)
	}
	cause["StartedAt"] = 0
	container := cause["Containers"].([]any)[0].(map[string]any)
	container["LastStatus"] = "PENDING"
	container["StartedAt"] = 0
	raw, err := json.Marshal(cause)
	if err != nil {
		t.Fatal(err)
	}
	event.Cause = string(raw)
	got, err := (Reconciler{Store: store, ECR: fakeECR{}}).Handle(context.Background(), event)
	if err != nil || got.Status != "retry" {
		t.Fatalf("pending pre-start cause rejected: %+v %v", got, err)
	}
	evidence := string(store.objects["runs/"+event.RunID+"/"+got.EvidencePath])
	if !strings.Contains(evidence, `"container_last_status": "PENDING"`) || !strings.Contains(evidence, `"started_at": "unavailable"`) {
		t.Fatalf("pending zero-timestamp cause was not retained: %s", evidence)
	}
}

func TestReconcileRejectsCauseBoundToAnotherRun(t *testing.T) {
	store, event := fixture(t)
	var cause map[string]any
	if err := json.Unmarshal([]byte(event.Cause), &cause); err != nil {
		t.Fatal(err)
	}
	overrides := cause["Overrides"].(map[string]any)
	containers := overrides["ContainerOverrides"].([]any)
	environment := containers[0].(map[string]any)["Environment"].([]any)
	environment[0].(map[string]any)["Value"] = strings.Replace(environment[0].(map[string]any)["Value"].(string), event.RunID, "wrongrunidentity0", 1)
	raw, _ := json.Marshal(cause)
	event.Cause = string(raw)
	if _, err := (Reconciler{Store: store, ECR: fakeECR{}}).Handle(context.Background(), event); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("wrong-run cause was accepted: %v", err)
	}
}

func fixture(t *testing.T) (*memoryStore, Event) {
	t.Helper()
	runID, attemptID := "abcdefghijklmnop", "antigravity00001"
	run := prepare.Manifest{SchemaVersion: prepare.RunManifestSchema, RunID: runID, Repository: prepare.RepositoryIdentity{Owner: "acme", Name: "widget", ID: 1}, PullRequest: 1, BaseCommit: strings.Repeat("a", 40), HeadCommit: strings.Repeat("b", 40), MergeBaseCommit: strings.Repeat("a", 40), SelectedReviewers: []string{"antigravity"}, PreparedAt: "2026-09-12T03:45:00Z", Artifacts: []prepare.Artifact{{Path: "checkout.tar.gz", SizeBytes: 1, SHA256: strings.Repeat("a", 64)}, {Path: "diff.patch", SizeBytes: 1, SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte("d")))}}, Settings: &reviewsettings.Snapshot{Revision: 1, RepositoryID: 1, Settings: reviewsettings.Defaults()}}
	raw, err := json.Marshal(run)
	if err != nil {
		t.Fatal(err)
	}
	store := &memoryStore{objects: map[string][]byte{"runs/" + runID + "/" + artifacts.PrepareResultPath: testevidence.Preparation(t, raw, []byte("d"))}, getErr: map[string]error{}}
	digest := "sha256:" + strings.Repeat("d", 64)
	repoURI := "123456789012.dkr.ecr.us-east-1.amazonaws.com/mar-images"
	task := "arn:aws:ecs:us-east-1:123456789012:task/cluster/task-id"
	taskDef := "arn:aws:ecs:us-east-1:123456789012:task-definition/antigravity:29"
	cluster := "arn:aws:ecs:us-east-1:123456789012:cluster/cluster"
	reviewRequest, _ := json.Marshal(causeRequest{RunID: runID, Repository: "acme/widget", PullNumber: 1, Bucket: "mar-dev-bucket", Provider: "antigravity", ProviderAttemptID: attemptID})
	cause, _ := json.Marshal(map[string]any{"AvailabilityZone": "us-east-1a", "ClusterArn": cluster, "CreatedAt": "2026-09-12T03:46:09Z", "ExecutionStoppedAt": "2026-09-12T03:46:42Z", "LaunchType": "FARGATE", "PlatformVersion": "1.4.0", "PullStartedAt": "2026-09-12T03:46:10Z", "PullStoppedAt": "2026-09-12T03:46:41Z", "StopCode": "TaskFailedToStart", "StoppedAt": "2026-09-12T03:46:42Z", "StoppedReason": "CannotPullContainerError: image manifest unavailable", "TaskArn": task, "TaskDefinitionArn": taskDef, "Containers": []map[string]any{{"ContainerArn": task + "/host", "Image": repoURI + "@" + digest, "LastStatus": "STOPPED", "Name": "host", "Reason": "CannotPullContainerError"}}, "Overrides": map[string]any{"ContainerOverrides": []map[string]any{{"Command": []string{}, "Environment": []map[string]string{{"Name": "MAR_CLOUD_REQUEST", "Value": string(reviewRequest)}}, "EnvironmentFiles": []any{}, "Name": "host", "ResourceRequirements": []any{}}}}})
	return store, Event{RunID: runID, Bucket: "mar-dev-bucket", Provider: "antigravity", ProviderAttemptID: attemptID, ExecutionARN: "arn:aws:states:us-east-1:123456789012:execution:review:run", Error: "States.TaskFailed", Cause: string(cause), ExpectedCluster: cluster, ExpectedTaskDefinition: taskDef, ExpectedExecutionRole: "arn:aws:iam::123456789012:role/task-execution", ExpectedImage: repoURI + "@" + digest, ImageRepository: "mar-images", ImageRepositoryURI: repoURI, ImageDigest: digest}
}

var _ smithy.APIError = testAPIError{}

func TestReconcileLaunchScreensRootTokenFromECSCause(t *testing.T) {
	store, event := fixture(t)
	var cause map[string]any
	if err := json.Unmarshal([]byte(event.Cause), &cause); err != nil {
		t.Fatal(err)
	}
	overrides := cause["Overrides"].(map[string]any)["ContainerOverrides"].([]any)[0].(map[string]any)
	overrides["Environment"] = append(overrides["Environment"].([]any), map[string]any{"Name": "MAR_ECS_COMPLETION_TOKEN", "Value": "PRIVATE_COMPLETION_TOKEN"})
	cause["StoppedReason"] = cause["StoppedReason"].(string) + " PRIVATE_COMPLETION_TOKEN"
	raw, _ := json.Marshal(cause)
	event.Cause = string(raw)
	result, err := (Reconciler{Store: store, ECR: fakeECR{}}).Handle(context.Background(), event)
	if err != nil || result.Status != "retry" {
		t.Fatalf("old launch-failure path changed: %+v %v", result, err)
	}
	for _, body := range store.objects {
		if bytes.Contains(body, []byte("PRIVATE_COMPLETION_TOKEN")) || bytes.Contains(body, []byte("MAR_ECS_COMPLETION_TOKEN")) {
			t.Fatal("launch evidence leaked completion token")
		}
	}
}
