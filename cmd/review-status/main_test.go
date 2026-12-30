package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-lambda-go/lambda/messages"
	"github.com/aws/aws-lambda-go/lambdacontext"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dynamotypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	sfntypes "github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/credential"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"github.com/conn-castle/multi-agent-reviewer/internal/launchreconcile"
	"github.com/conn-castle/multi-agent-reviewer/internal/licensing"
	"github.com/conn-castle/multi-agent-reviewer/internal/lifecycle"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget/logbudgettest"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
	"github.com/conn-castle/multi-agent-reviewer/internal/management"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewstatus"
	"github.com/conn-castle/multi-agent-reviewer/internal/statusqueue"
	"github.com/conn-castle/multi-agent-reviewer/internal/testevidence"
)

const testBucket = "test-artifacts"

func TestCompletionStartupNamesMalformedConfiguration(t *testing.T) {
	for _, mode := range []string{"ecs-completion", "ecs-stopped"} {
		for _, variable := range []string{"MAR_COMPLETION_DEFINITIONS", "MAR_COMPLETION_EXECUTIONS"} {
			for _, bad := range []string{"invalid PRIVATE_CONFIG", "null", "{}", "[]"} {
				t.Run(mode+"/"+variable+"/"+bad, func(t *testing.T) {
					values := map[string]string{"MAR_COMPLETION_DEFINITIONS": `{"version":1,"prefix":"arn:aws:ecs:us-east-1:123456789012:task-definition/","images":["pinned"],"definitions":[{"name":"review:1","stage":"review","image":0}]}`, "MAR_COMPLETION_EXECUTIONS": `["namespace-"]`}
					values[variable] = bad
					_, err := testOperationHandler(mode, env(values), awsClients{})
					var startup *startupError
					want := "ecs_completion_definitions_invalid"
					if variable == "MAR_COMPLETION_EXECUTIONS" {
						want = "ecs_completion_executions_invalid"
					}
					if !errors.As(err, &startup) || startup.Reason != want || strings.Contains(err.Error(), "PRIVATE_CONFIG") {
						t.Fatalf("configuration diagnostic=%v, want %s", err, want)
					}
				})
			}
		}
		_, err := testOperationHandler(mode, env(map[string]string{"MAR_COMPLETION_DEFINITIONS": `{"version":1,"prefix":"arn:aws:ecs:us-east-1:123456789012:task-definition/","images":["pinned"],"definitions":[{"name":"review:1","stage":"review","image":0}]}`, "MAR_COMPLETION_EXECUTIONS": `["namespace-"]`, "MAR_COMPLETION_CANARY_EXECUTION": "foreign-prefix-"}), awsClients{})
		var startup *startupError
		if !errors.As(err, &startup) || startup.Reason != "ecs_completion_canary_execution_invalid" {
			t.Fatalf("untrusted canary namespace accepted: %v", err)
		}
	}
}

// captureLogs installs the production slog JSON handler into a buffer.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(logctx.New(&logs, "review-status"))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &logs
}

func records(t *testing.T, logs *bytes.Buffer, msg string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var record map[string]any
		if err := json.Unmarshal(line, &record); err != nil {
			t.Fatalf("log line is not JSON: %s", line)
		}
		if record["msg"] == msg {
			out = append(out, record)
		}
	}
	return out
}

func env(values map[string]string) func(string) string {
	return func(key string) string { return values[key] }
}

var githubEnv = map[string]string{"MAR_GITHUB_APP_ID": "17", "MAR_GITHUB_INSTALLATION_ID": "42", "MAR_BUCKET": testBucket,
	"MAR_EXECUTION_PREFIX": "arn:aws:states:us-east-1:123456789012:execution:review:"}

func TestNewHandlerDispatchesByMode(t *testing.T) {
	t.Run("reconcile-launch needs no GitHub identity", func(t *testing.T) {
		handler, err := testOperationHandler("reconcile-launch", env(nil), awsClients{})
		if err != nil {
			t.Fatal(err)
		}
		reconcile, ok := handler.(func(context.Context, json.RawMessage) (launchreconcile.Result, error))
		if !ok {
			t.Fatalf("reconcile mode handler is %T", handler)
		}
		captureLogs(t)
		if _, err := reconcile(context.Background(), json.RawMessage(`{`)); invokeError(t, err).Type != "ReconciliationFailed.invalid_request" {
			t.Fatalf("reconcile mode did not reach the reconciler: %v", err)
		}
	})
	t.Run("admission", func(t *testing.T) {
		handler, err := testOperationHandler("admission", env(githubEnv), awsClients{})
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := handler.(func(context.Context, json.RawMessage) (cloudstage.AdmissionResult, error)); !ok {
			t.Fatalf("admission mode handler is %T", handler)
		}
	})
	// Any other mode value is the reporter, bound to the configured workflow.
	for _, mode := range []string{"", "report"} {
		t.Run("reporter "+mode, func(t *testing.T) {
			handler, err := testOperationHandler(mode, env(githubEnv), awsClients{})
			if err != nil {
				t.Fatal(err)
			}
			report, ok := handler.(func(context.Context, reviewstatus.Event) (reviewstatus.Result, error))
			if !ok {
				t.Fatalf("reporter mode handler is %T", handler)
			}
			logs := captureLogs(t)
			_, err = report(context.Background(), reviewstatus.Event{ExecutionARN: "arn:aws:states:us-east-1:123456789012:execution:other:run"})
			if lambdaErr := invokeError(t, err); lambdaErr.Type != "ReportFailed.invalid_request" || lambdaErr.Message != "reviewer report: invalid_request: reporting execution is outside the configured workflow" {
				t.Fatalf("reporter was not bound to the configured prefix: %#v", lambdaErr)
			}
			// A deterministic refusal is not retried.
			failed := records(t, logs, "review_status_update_failed")
			if len(failed) != 1 || failed[0]["level"] != "ERROR" || failed[0]["will_retry"] != false {
				t.Fatalf("records = %v", failed)
			}
		})
	}
}

func TestNormalizationHandlerAcceptsOnlyBranchBookkeeping(t *testing.T) {
	logs := captureLogs(t)
	objects := &objectStub{}
	handler, err := testOperationHandler("extraction", env(map[string]string{
		"MAR_BUCKET": testBucket, "MAR_EXECUTION_PREFIX": githubEnv["MAR_EXECUTION_PREFIX"],
	}), awsClients{S3: objects})
	if err != nil {
		t.Fatal(err)
	}
	report := handler.(func(context.Context, reviewstatus.Event) (reviewstatus.Result, error))
	arn := githubEnv["MAR_EXECUTION_PREFIX"] + "run"
	branch := &reviewstatus.NormalizationReport{ReviewerID: "codex", Provider: "codex", ProviderAttemptID: "codexattempt0001",
		TaskFailure: &reviewstatus.TaskFailure{Error: "States.TaskFailed", Cause: "invalid cause"},
		RetryProbe:  &reviewstatus.NormalizationRetryProbe{ClusterARN: "cluster", TaskDefinitionARN: "task", Image: "image"}}
	events := []reviewstatus.Event{
		{ExecutionARN: arn},
		{ExecutionARN: arn, Normalization: branch, Failed: true},
		{ExecutionARN: arn, Normalization: branch, ProviderBranch: &reviewstatus.BranchIdentity{}},
		{ExecutionARN: arn, Normalization: branch, CheckAction: &reviewstatus.CheckActionRequest{}},
		{ExecutionARN: arn, Normalization: branch, Join: &reviewstatus.JoinObservation{}},
		{ExecutionARN: arn, Normalization: branch, WorkflowFailure: &reviewstatus.WorkflowFailure{}},
		{ExecutionARN: arn, Normalization: branch, FixtureJoin: true},
	}
	consolidation := &reviewstatus.ConsolidationRetryProbe{TaskFailure: branch.TaskFailure, Task: *branch.RetryProbe}
	mixedEvents := events[1:]
	for _, event := range mixedEvents {
		event.Normalization = nil
		event.Consolidation = consolidation
		events = append(events, event)
	}
	publication := &reviewstatus.PublicationRetryProbe{TaskFailure: branch.TaskFailure, Task: *branch.RetryProbe}
	for _, event := range mixedEvents {
		event.Normalization = nil
		event.Publish = publication
		events = append(events, event)
	}
	for _, event := range mixedEvents {
		event.Normalization = nil
		event.Preparation = consolidation
		events = append(events, event)
	}
	events = append(events, reviewstatus.Event{ExecutionARN: arn, Preparation: consolidation, Publish: publication}, reviewstatus.Event{ExecutionARN: arn, Normalization: branch, Consolidation: consolidation}, reviewstatus.Event{ExecutionARN: arn, Normalization: branch, Publish: publication}, reviewstatus.Event{ExecutionARN: arn, Consolidation: consolidation, Publish: publication})
	for _, event := range events {
		ctx := lambdacontext.NewContext(context.Background(), &lambdacontext.LambdaContext{AwsRequestID: "extraction-rejection-request"})
		if _, err := logctxtest.Invoke(t, ctx, invocation("extraction", report, aws.Config{}, ""), event); invokeError(t, err).Type != "ReportFailed.invalid_request" {
			t.Fatalf("Check-writing event accepted: %+v: %v", event, err)
		}
	}
	rejections := records(t, logs, "review_extraction_request_rejected")
	if len(rejections) != len(events) || objects.gets != 0 || objects.lists != 0 || objects.puts != 0 || objects.heads != 0 || strings.Contains(logs.String(), "PRIVATE_DETAIL_ARN") || strings.Contains(logs.String(), "invalid cause") {
		t.Fatal("rejected event performed reporting work")
	}
	for _, record := range rejections {
		if record["level"] != "ERROR" || record["classification"] != "invalid_request" || record["reason"] != "mixed_or_missing_extraction" || record["lambda_request_id"] != "extraction-rejection-request" || record["handler_mode"] != "extraction" {
			t.Fatalf("unusable rejection record: %v", record)
		}
	}
	probeHandler, err := testOperationHandler("extraction", env(map[string]string{
		"MAR_BUCKET": testBucket, "MAR_EXECUTION_PREFIX": githubEnv["MAR_EXECUTION_PREFIX"],
	}), awsClients{S3: objects, SFN: executionStub{input: reportInput(t)}})
	if err != nil {
		t.Fatal(err)
	}
	result, err := probeHandler.(func(context.Context, reviewstatus.Event) (reviewstatus.Result, error))(context.Background(), reviewstatus.Event{ExecutionARN: arn, Normalization: branch})
	if err != nil || result.NormalizationRetry == nil || *result.NormalizationRetry || result.Branch != nil {
		t.Fatalf("retry probe result = %+v, %v", result, err)
	}
	result, err = probeHandler.(func(context.Context, reviewstatus.Event) (reviewstatus.Result, error))(context.Background(), reviewstatus.Event{ExecutionARN: arn, Consolidation: consolidation})
	if err != nil || result.ConsolidationRetry == nil || *result.ConsolidationRetry || result.Branch != nil {
		t.Fatalf("normalization probe = %+v, %v", result, err)
	}

	result, err = probeHandler.(func(context.Context, reviewstatus.Event) (reviewstatus.Result, error))(context.Background(), reviewstatus.Event{ExecutionARN: arn, Publish: publication})
	if err != nil || result.PublicationRetry == nil || *result.PublicationRetry || result.Branch != nil {
		t.Fatalf("Publish probe = %+v, %v", result, err)
	}
	result, err = probeHandler.(func(context.Context, reviewstatus.Event) (reviewstatus.Result, error))(context.Background(), reviewstatus.Event{ExecutionARN: arn, Preparation: consolidation})
	if err != nil || result.PreparationRetry == nil || *result.PreparationRetry || result.Branch != nil {
		t.Fatalf("Prepare probe = %+v, %v", result, err)
	}
}

func TestNewHandlerRejectsInvalidGitHubIdentity(t *testing.T) {
	for _, mode := range []string{"admission", ""} {
		for _, tc := range []struct {
			name, key, value, reason string
		}{
			{"missing app", "MAR_GITHUB_APP_ID", "", "github_app_id_invalid"},
			{"zero app", "MAR_GITHUB_APP_ID", "0", "github_app_id_invalid"},
			{"text app", "MAR_GITHUB_APP_ID", "app", "github_app_id_invalid"},
			{"missing installation", "MAR_GITHUB_INSTALLATION_ID", "", "github_installation_id_invalid"},
			{"negative installation", "MAR_GITHUB_INSTALLATION_ID", "-4", "github_installation_id_invalid"},
		} {
			t.Run(mode+" "+tc.name, func(t *testing.T) {
				values := map[string]string{}
				for k, v := range githubEnv {
					values[k] = v
				}
				values[tc.key] = tc.value
				handler, err := testOperationHandler(mode, env(values), awsClients{})
				var startup *startupError
				if handler != nil || !errors.As(err, &startup) || startup.Reason != tc.reason {
					t.Fatalf("handler=%T err=%v want %s", handler, err, tc.reason)
				}
			})
		}
	}
}

func TestStartupFailureLogIsClassifiedWithoutCauseText(t *testing.T) {
	logs := captureLogs(t)
	logStartupFailure("reconcile-launch", &startupError{Reason: "aws_config_load_failed", Cause: errors.New("PRIVATE_SDK_TEXT")})
	got := records(t, logs, "review_status_startup_failed")
	if len(got) != 1 || got[0]["level"] != "ERROR" || got[0]["reason"] != "aws_config_load_failed" || got[0]["handler_mode"] != "reconcile-launch" || got[0]["error_type"] != "*errors.errorString" {
		t.Fatalf("startup failure record = %v", got)
	}
	if strings.Contains(logs.String(), "PRIVATE_SDK_TEXT") {
		t.Fatalf("startup failure leaked cause text: %s", logs)
	}
}

func TestReportHandlerDoesNotReplayApplicationFailures(t *testing.T) {
	for _, err := range []error{
		&reviewer.Error{Classification: reviewer.ArtifactTransfer, Message: "storage failure"},
		artifacts.ServiceFailure(context.Background(), "StepFunctions", "DescribeExecution", "execution", &smithy.GenericAPIError{Code: "ThrottlingException"}),
		githubcli.HTTPFailure("POST", "/repos/acme/widget/check-runs", 502, nil, nil, nil),
		githubcli.HTTPFailure("GET", "/repos/acme/widget/pulls/1", 403, nil, nil, nil),
		context.DeadlineExceeded,
	} {
		calls := 0
		logs := captureLogs(t)
		r := reportHandler{report: func(context.Context, reviewstatus.Event) (reviewstatus.Result, error) {
			calls++
			return reviewstatus.Result{}, err
		}}
		_, got := r.handle(context.Background(), reviewstatus.Event{})
		if got == nil || calls != 1 {
			t.Fatalf("calls=%d error=%v", calls, got)
		}
		failed := records(t, logs, "review_status_update_failed")
		if len(failed) != 1 || failed[0]["level"] != "ERROR" || failed[0]["will_retry"] != false {
			t.Fatalf("records=%v", failed)
		}
	}
}

// objectStub is the reporting S3 surface. listed names keys the exact-key
// listing returns; getErr and bodies drive GetObject.
type objectStub struct {
	listed  []string
	listErr error
	bodies  testevidence.S3Objects
	getErr  error
	gets    int
	lists   int
	puts    int
	heads   int
}

func (s *objectStub) HeadBucket(context.Context, *s3.HeadBucketInput, ...func(*s3.Options)) (*s3.HeadBucketOutput, error) {
	s.heads++
	return &s3.HeadBucketOutput{}, nil
}
func (s *objectStub) PutObject(context.Context, *s3.PutObjectInput, ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	s.puts++
	return nil, errors.New("unexpected write")
}
func (s *objectStub) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	s.gets++
	if s.getErr != nil {
		return nil, s.getErr
	}
	return s.bodies.GetObject(in)
}
func (s *objectStub) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	s.lists++
	if s.listErr != nil {
		return nil, s.listErr
	}
	if aws.ToString(in.Bucket) != testBucket || aws.ToInt32(in.MaxKeys) != 1 {
		return nil, errors.New("unexpected listing")
	}
	out := &s3.ListObjectsV2Output{}
	for _, key := range s.listed {
		if strings.HasPrefix(key, aws.ToString(in.Prefix)) {
			out.Contents = append(out.Contents, s3types.Object{Key: aws.String(key)})
		}
	}
	return out, nil
}

// Under the prefix-conditioned ListBucket grant an absent key's GetObject is
// 403, so only the exact-key listing may report absence.
func TestStatusReaderProvesAbsenceByExactListing(t *testing.T) {
	const key = "runs/testrun000000001/admission.json"
	captureLogs(t)
	t.Run("absent", func(t *testing.T) {
		stub := &objectStub{listed: []string{key + ".bak"}, getErr: testevidence.APIError{Code: "AccessDenied", Status: 403}}
		body, err := statusReader(stub, testBucket)(context.Background(), key)
		if body != nil || err != nil || stub.gets != 0 {
			t.Fatalf("absent key: body=%q err=%v gets=%d", body, err, stub.gets)
		}
	})
	t.Run("present", func(t *testing.T) {
		stub := &objectStub{listed: []string{key}, bodies: map[string][]byte{key: []byte(`{"ok":true}`)}}
		body, err := statusReader(stub, testBucket)(context.Background(), key)
		if string(body) != `{"ok":true}` || err != nil {
			t.Fatalf("present key: body=%q err=%v", body, err)
		}
	})
	t.Run("denied listing is a failure", func(t *testing.T) {
		stub := &objectStub{listErr: testevidence.APIError{Code: "AccessDenied", Status: 403}}
		body, err := statusReader(stub, testBucket)(context.Background(), key)
		d, ok := artifacts.ServiceDetails(err)
		if body != nil || !ok || d.Operation != "ListObjectsV2" || d.Code != "AccessDenied" || d.HTTPStatus != 403 || stub.gets != 0 {
			t.Fatalf("denied listing: body=%q err=%v", body, err)
		}
	})
	t.Run("listed object read failure is a failure", func(t *testing.T) {
		stub := &objectStub{listed: []string{key}, getErr: testevidence.APIError{Code: "NoSuchKey", Status: 404}}
		_, err := statusReader(stub, testBucket)(context.Background(), key)
		if d, ok := artifacts.ServiceDetails(err); !ok || d.Operation != "GetObject" || strings.Contains(err.Error(), "PRIVATE_SDK_TEXT") {
			t.Fatalf("read failure: %v", err)
		}
	})
	t.Run("read limit", func(t *testing.T) {
		stub := &objectStub{listed: []string{key}, bodies: map[string][]byte{key: bytes.Repeat([]byte("a"), maxStatusRead)}}
		if body, err := statusReader(stub, testBucket)(context.Background(), key); err != nil || len(body) != maxStatusRead {
			t.Fatalf("limit-sized read: %d %v", len(body), err)
		}
		stub.bodies[key] = append(stub.bodies[key], 'a')
		body, err := statusReader(stub, testBucket)(context.Background(), key)
		if body != nil || reviewer.FailureMessage(err) != "the saved file "+key+" is too large to read for the GitHub status" {
			t.Fatalf("oversized read: %d %v", len(body), err)
		}
	})
}

// invokeError returns err as the Lambda error aws-lambda-go reports as is.
func invokeError(t *testing.T, err error) messages.InvokeResponse_Error {
	t.Helper()
	lambdaErr, ok := err.(messages.InvokeResponse_Error)
	if !ok {
		t.Fatalf("error %T is not a Lambda invoke error: %v", err, err)
	}
	return lambdaErr
}

// The final failure's Lambda error type is the Step Functions error name the
// workflow retains, so it names a stable class and never raw error text.
func TestFinalReportFailureIsAStableLambdaError(t *testing.T) {
	event := reviewstatus.Event{ExecutionARN: "arn:aws:states:us-east-1:123456789012:execution:other:run"}
	objects := &objectStub{getErr: &testevidence.APIError{Code: "NoSuchKey", Status: 404}}
	for _, tc := range []struct {
		name, typ, message string
		report             func(context.Context, reviewstatus.Event) (reviewstatus.Result, error)
	}{
		{"out-of-prefix execution", "ReportFailed.invalid_request", "reviewer report: invalid_request: reporting execution is outside the configured workflow",
			reviewstatus.Reporter{ExecutionPrefix: githubEnv["MAR_EXECUTION_PREFIX"],
				ReadProviderManifest: providerManifestReader(&artifacts.S3{Client: objects}, testBucket)}.ReportResult},
		{"unauthored failure", "ReportFailed.unclassified", "an unexpected error occurred; check the MAR logs for details",
			func(context.Context, reviewstatus.Event) (reviewstatus.Result, error) {
				return reviewstatus.Result{}, fmt.Errorf("record reviewed commit: %w", errors.New("PRIVATE_SDK_TEXT"))
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLogs(t)
			_, err := reportHandler{report: tc.report}.handle(context.Background(), event)
			lambdaErr := invokeError(t, err)
			if objects.gets != 0 || objects.lists != 0 {
				t.Fatal("a rejected report read artifacts")
			}
			if lambdaErr.Type != tc.typ || lambdaErr.Message != tc.message || strings.Contains(err.Error(), "PRIVATE_SDK_TEXT") || strings.Contains(logs.String(), "PRIVATE_SDK_TEXT") {
				t.Fatalf("err = %#v", lambdaErr)
			}
		})
	}
}

func TestNormalizationFailureLogNamesBranchAndTask(t *testing.T) {
	logs := captureLogs(t)
	objects := &queuedReportStore{objectStub{bodies: map[string][]byte{}}}
	input := strings.Replace(reportInput(t), `"provider":"codex"`, `"reviewer_id":"codex-security","provider":"codex"`, 1)
	handler, err := testOperationHandler("extraction", env(map[string]string{
		"MAR_BUCKET": testBucket, "MAR_EXECUTION_PREFIX": githubEnv["MAR_EXECUTION_PREFIX"],
	}), awsClients{S3: objects, SFN: executionStub{input: input}})
	if err != nil {
		t.Fatal(err)
	}
	report := handler.(func(context.Context, reviewstatus.Event) (reviewstatus.Result, error))
	arn := githubEnv["MAR_EXECUTION_PREFIX"] + "run"
	event := reviewstatus.Event{ExecutionARN: arn, Normalization: &reviewstatus.NormalizationReport{
		ReviewerID: "codex-security", Provider: "codex", ProviderAttemptID: "codexattempt0001",
		TaskFailure: &reviewstatus.TaskFailure{Error: "States.TaskFailed", Cause: fmt.Sprintf(`{"TaskArn":%q,"Detail":"PRIVATE_CAUSE_TEXT"}`, logbudget.TaskARN)},
	}}
	if _, err := logctxtest.Invoke(t, context.Background(), invocation("extraction", report, aws.Config{}, ""), event); err == nil {
		t.Fatal("Normalize status unexpectedly succeeded")
	}
	var got []map[string]any
	for _, record := range logctxtest.Lines(t, logs.Bytes()) {
		if record["level"] == "ERROR" {
			got = append(got, record)
		}
	}
	branch := records(t, logs, "review_normalize_branch")
	update := records(t, logs, "review_status_update_failed")
	if len(got) != 2 || len(branch) != 1 || len(update) != 1 || branch[0]["level"] != "ERROR" || branch[0]["derivation_failed"] != true ||
		branch[0]["run_id"] != "testrun000000001" || branch[0]["reviewer_id"] != "codex-security" || branch[0]["provider"] != "codex" ||
		branch[0]["provider_attempt_id"] != "codexattempt0001" || branch[0]["task_arn"] != logbudget.TaskARN ||
		branch[0]["task_failure"] != true || branch[0]["failure_recorded"] == nil ||
		update[0]["execution_arn"] != arn || update[0]["failure"] != "normalize s3-download: artifact_transfer_failed: MAR could not verify this run's saved record" ||
		strings.Contains(logs.String(), "PRIVATE_CAUSE_TEXT") {
		t.Fatalf("unusable Normalize failure records: %s", logs)
	}
}

func TestReportFailureLogCarriesScreenedGitHubFields(t *testing.T) {
	logs := captureLogs(t)
	err := githubcli.HTTPFailure("POST", "repos/acme/widget/check-runs", 503,
		map[string][]string{"X-Github-Request-Id": {"request-123"}}, []byte(`{"message":"PRIVATE_GITHUB_TEXT"}`), nil)
	event := reviewstatus.Event{ExecutionARN: githubEnv["MAR_EXECUTION_PREFIX"] + "run"}
	handler := reportHandler{report: func(context.Context, reviewstatus.Event) (reviewstatus.Result, error) {
		return reviewstatus.Result{RunID: "testrun000000001"}, err
	}}
	if _, returned := handler.handle(context.Background(), event); invokeError(t, returned).Type != "ReportFailed.github" {
		t.Fatalf("returned error = %v", returned)
	}
	got := records(t, logs, "review_status_update_failed")
	if len(got) != 1 || got[0]["classification"] != "github" || got[0]["github_operation"] != "POST" ||
		got[0]["github_endpoint"] != "repos/acme/widget/check-runs" || got[0]["github_status"] != float64(503) ||
		got[0]["github_request_id"] != "request-123" || got[0]["message_id"] != nil || got[0]["report_error_type"] != nil ||
		strings.Contains(logs.String(), "PRIVATE_GITHUB_TEXT") {
		t.Fatalf("GitHub failure record=%v", got)
	}
}

// Storage failures remain final ERROR records joined to the invocation.
func TestReportServiceFailuresAreFinal(t *testing.T) {
	const key = "runs/testrun000000001/admission.json"
	logs := captureLogs(t)
	stub := &objectStub{listed: []string{key}, getErr: testevidence.APIError{Code: "SlowDown", Status: 503}}
	event := reviewstatus.Event{ExecutionARN: githubEnv["MAR_EXECUTION_PREFIX"] + "run"}
	ctx := lambdacontext.NewContext(context.Background(), &lambdacontext.LambdaContext{AwsRequestID: "report-request-2"})
	reporter := reviewstatus.Reporter{SFN: executionStub{input: reportInput(t)}, ExecutionPrefix: githubEnv["MAR_EXECUTION_PREFIX"], Bucket: testBucket, Read: statusReader(stub, testBucket),
		ReadProviderManifest: providerManifestReader(&artifacts.S3{Client: stub}, testBucket)}
	r := reportHandler{report: reporter.ReportResult}
	if _, err := logctxtest.Invoke(t, ctx, invocation("", r.handle, aws.Config{}, ""), event); err == nil {
		t.Fatal("storage failure succeeded")
	}
	got := records(t, logs, "service_failure")
	if len(got) != 1 {
		t.Fatalf("service_failure records = %v", got)
	}
	for i, record := range got {
		if record["level"] != "ERROR" || record["expected_failure"] == true {
			t.Fatalf("attempt %d record = %v", i+1, record)
		}
		if record["lambda_request_id"] != "report-request-2" || record["execution_arn"] != event.ExecutionARN || record["aws_operation"] != "GetObject" {
			t.Fatalf("attempt %d record lacks correlation: %v", i+1, record)
		}
	}
}

type parameterStub struct {
	err   error
	calls int
	// after runs once the read has failed (a test ends the invocation there).
	after func()
}

func (s *parameterStub) GetParameter(context.Context, *ssm.GetParameterInput, ...func(*ssm.Options)) (*ssm.GetParameterOutput, error) {
	s.calls++
	if s.after != nil {
		defer s.after()
	}
	return nil, s.err
}

type executionStub struct{ input string }

func (s executionStub) DescribeExecution(context.Context, *sfn.DescribeExecutionInput, ...func(*sfn.Options)) (*sfn.DescribeExecutionOutput, error) {
	return &sfn.DescribeExecutionOutput{Input: aws.String(s.input), Status: sfntypes.ExecutionStatusFailed}, nil
}

func (s executionStub) GetExecutionHistory(context.Context, *sfn.GetExecutionHistoryInput, ...func(*sfn.Options)) (*sfn.GetExecutionHistoryOutput, error) {
	return &sfn.GetExecutionHistoryOutput{}, nil
}

// A denied private-key read keeps its SSM diagnosis in both modes, and the
// SDK text never reaches logs or the returned error.
func TestPrivateKeyReadFailureKeepsServiceDiagnosis(t *testing.T) {
	denied := &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "PRIVATE_SDK_TEXT"}
	values := map[string]string{"MAR_GITHUB_PRIVATE_KEY_PARAMETER": "/mar/github/private-key"}
	for k, v := range githubEnv {
		values[k] = v
	}
	input, err := json.Marshal(cloudstage.PrepareRequest{RunID: "testrun000000001", Repository: "acme/widget", PullNumber: 7, Bucket: testBucket, ConsolidationAttemptID: "testnorm00000001",
		Providers: []cloudstage.ProviderWork{{Provider: "codex", ProviderAttemptID: "codexattempt0001"}}})
	if err != nil {
		t.Fatal(err)
	}
	ctx := lambdacontext.NewContext(context.Background(), &lambdacontext.LambdaContext{AwsRequestID: "request-ssm"})
	t.Run("reporter", func(t *testing.T) {
		logs := captureLogs(t)
		// Ending the invocation after the first read skips the retry backoff.
		reporting, cancel := context.WithCancel(ctx)
		defer cancel()
		parameters := &parameterStub{err: denied, after: cancel}
		handler, err := testOperationHandler("", env(values), awsClients{S3: &objectStub{bodies: map[string][]byte{}}, SFN: executionStub{input: string(input)}, SSM: parameters})
		if err != nil {
			t.Fatal(err)
		}
		report := handler.(func(context.Context, reviewstatus.Event) (reviewstatus.Result, error))
		_, err = logctxtest.Invoke(t, reporting, invocation("", report, aws.Config{}, ""), reviewstatus.Event{ExecutionARN: githubEnv["MAR_EXECUTION_PREFIX"] + "run", Failed: true})
		if err == nil || parameters.calls == 0 {
			t.Fatalf("reporter did not reach the private key: calls=%d err=%v", parameters.calls, err)
		}
		failed := records(t, logs, "review_status_update_failed")
		if failed[0]["failure"] != "reporting GitHub App private key could not be read; check SSM permissions" || failed[0]["aws_service"] != "SSM" || failed[0]["aws_operation"] != "GetParameter" || failed[0]["error_code"] != "AccessDeniedException" {
			t.Fatalf("private key failure lost its diagnosis: %v", failed[0])
		}
		if strings.Contains(logs.String(), "PRIVATE_SDK_TEXT") || strings.Contains(err.Error(), "PRIVATE_SDK_TEXT") {
			t.Fatalf("SDK text leaked: %s", logs)
		}
	})
	t.Run("admission", func(t *testing.T) {
		logs := captureLogs(t)
		handler, err := testOperationHandler("admission", env(values), awsClients{S3: &objectStub{}, SSM: &parameterStub{err: denied}})
		if err != nil {
			t.Fatal(err)
		}
		admit := handler.(func(context.Context, json.RawMessage) (cloudstage.AdmissionResult, error))
		_, err = invocation("admission", admit, aws.Config{}, "").Invoke(ctx, input)
		var response messages.InvokeResponse_Error
		if !errors.As(err, &response) || response.Type != "AdmissionFailed.mint_github_token_failed" || response.Message != "admission GitHub App private key could not be read; check SSM permissions" {
			t.Fatalf("admission error = %v", err)
		}
		failures := records(t, logs, "service_failure")
		if len(failures) != 1 || failures[0]["aws_service"] != "SSM" || failures[0]["error_code"] != "AccessDeniedException" || failures[0]["lambda_request_id"] != "request-ssm" {
			t.Fatalf("service_failure = %v", failures)
		}
		if strings.Contains(logs.String(), "PRIVATE_SDK_TEXT") {
			t.Fatalf("SDK text leaked: %s", logs)
		}
	})
}

// reportInput is a valid review execution input in the test bucket.
func reportInput(t *testing.T) string {
	t.Helper()
	input, err := json.Marshal(cloudstage.PrepareRequest{RunID: "testrun000000001", Repository: "acme/widget", PullNumber: 7, Bucket: testBucket, ConsolidationAttemptID: "testnorm00000001",
		Providers: []cloudstage.ProviderWork{{Provider: "codex", ProviderAttemptID: "codexattempt0001"}}})
	if err != nil {
		t.Fatal(err)
	}
	return string(input)
}

// The reporter keeps reportReserve before the Lambda deadline for its own
// work. The final failure is logged and returned as the typed Lambda error while
// the invocation is still alive.
func TestReporterKeepsADeadlineReserve(t *testing.T) {
	logs := captureLogs(t)
	deadline := time.Now().Add(reportReserve + time.Minute)
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	var workDeadline time.Time
	calls := 0
	r := reportHandler{
		report: func(ctx context.Context, _ reviewstatus.Event) (reviewstatus.Result, error) {
			calls++
			workDeadline, _ = ctx.Deadline()
			return reviewstatus.Result{RunID: "testrun000000001"}, &reviewer.Error{Classification: reviewer.ArtifactTransfer, Phase: "evidence", Message: "normalization record could not be read from storage"}
		},
	}
	_, err := r.handle(ctx, reviewstatus.Event{ExecutionARN: githubEnv["MAR_EXECUTION_PREFIX"] + "run"})
	if lambdaErr := invokeError(t, err); lambdaErr.Type != "ReportFailed.artifact_transfer_failed" || calls != 1 {
		t.Fatalf("calls=%d err=%#v", calls, lambdaErr)
	}
	if !workDeadline.Equal(deadline.Add(-reportReserve)) {
		t.Fatalf("work deadline = %v, want %v", workDeadline, deadline.Add(-reportReserve))
	}
	got := records(t, logs, "review_status_update_failed")
	if len(got) != 1 || got[0]["level"] != "ERROR" || got[0]["will_retry"] != false {
		t.Fatalf("records = %v", got)
	}
}

func TestJoinedReportKeepsDecisionWhenCheckReadFails(t *testing.T) {
	const key = "runs/testrun000000001/admission.json"
	logs := captureLogs(t)
	stub := &objectStub{listed: []string{key}, bodies: map[string][]byte{key: bytes.Repeat([]byte("a"), maxStatusRead+1)}}
	handler, err := testOperationHandler("", env(githubEnv), awsClients{S3: stub, SFN: executionStub{input: reportInput(t)}})
	if err != nil {
		t.Fatal(err)
	}
	report := handler.(func(context.Context, reviewstatus.Event) (reviewstatus.Result, error))
	_, err = report(context.Background(), reviewstatus.Event{ExecutionARN: githubEnv["MAR_EXECUTION_PREFIX"] + "run", Join: &reviewstatus.JoinObservation{Decision: "passed"}})
	const primary = "reviewer evidence: invalid_output: the saved file runs/testrun000000001/admission.json is too large to read for the GitHub status"
	if lambdaErr := invokeError(t, err); lambdaErr.Type != "ReportFailed.invalid_output" || lambdaErr.Message != primary {
		t.Fatalf("err = %#v", lambdaErr)
	}
	got := records(t, logs, "review_status_update_failed")
	if len(got) != 1 || got[0]["classification"] != "invalid_output" || got[0]["failure"] != primary {
		t.Fatalf("records = %v", got)
	}
	if completed := records(t, logs, "review_report_completed"); len(completed) != 0 {
		t.Fatalf("completion records = %v", completed)
	}
	join := records(t, logs, "review_join")
	if len(join) != 1 || join[0]["decision"] != "passed" || got[0]["secondary_failures"] != nil {
		t.Fatalf("lost join verdict or added a failure: join=%v failure=%v", join, got)
	}
}

func TestReportDependencyTimeoutDoesNotExhaustLiveExecution(t *testing.T) {
	captureLogs(t)
	h := reportHandler{report: func(ctx context.Context, _ reviewstatus.Event) (reviewstatus.Result, error) {
		dependency, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
		defer cancel()
		<-dependency.Done()
		if ctx.Err() != nil {
			t.Fatal("work context expired before dependency timeout")
		}
		return reviewstatus.Result{}, fmt.Errorf("independent HTTP timeout: %w", dependency.Err())
	}}
	_, err := h.handle(context.Background(), reviewstatus.Event{
		StageStartedAt:    time.Now().Add(-time.Second).Format(time.RFC3339Nano),
		ExecutionDeadline: time.Now().Add(30 * time.Second).Format(time.RFC3339Nano),
	})
	if got := invokeError(t, err).Type; got != "ReportFailed.timed_out" {
		t.Fatalf("live execution error=%s", got)
	}
}

func TestDependencyTimeoutBeforeCleanupRetainsOperationFailure(t *testing.T) {
	captureLogs(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer server.Close()
	h := reportHandler{report: func(ctx context.Context, _ reviewstatus.Event) (reviewstatus.Result, error) {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
		_, err := (&http.Client{Timeout: 10 * time.Millisecond}).Do(req)
		if err == nil || ctx.Err() != nil {
			t.Fatalf("dependency error=%v work=%v", err, ctx.Err())
		}
		// Simulate cleanup continuing until the work context ends.
		<-ctx.Done()
		return reviewstatus.Result{}, err
	}}
	_, err := h.handle(context.Background(), reviewstatus.Event{ExecutionDeadline: time.Now().Add(reportReserve + 100*time.Millisecond).Format(time.RFC3339Nano)})
	if got := invokeError(t, err).Type; got != "ReportFailed.timed_out" {
		t.Fatalf("dependency timeout relabeled after cleanup: %s", got)
	}
}

func TestSharedReserveRequestTimeoutKeepsExecutionPhase(t *testing.T) {
	logs := captureLogs(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer server.Close()
	h := reportHandler{report: func(ctx context.Context, _ reviewstatus.Event) (reviewstatus.Result, error) {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
		_, err := http.DefaultClient.Do(req)
		return reviewstatus.Result{}, err
	}}
	_, err := h.handle(context.Background(), reviewstatus.Event{ExecutionDeadline: time.Now().Add(reportReserve + 50*time.Millisecond).Format(time.RFC3339Nano)})
	got := records(t, logs, "review_status_update_failed")
	if invokeError(t, err).Type != cloudstage.ExecutionDeadlineFailure || len(got) != 1 || got[0]["phase"] != "execution_deadline" {
		t.Fatalf("error=%v records=%v", err, got)
	}
}

func TestAWSReportingReserveCancellationRetainsOriginalHour(t *testing.T) {
	for _, originalFirst := range []bool{false, true} {
		logs := captureLogs(t)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.Copy(io.Discard, r.Body)
			<-r.Context().Done()
		}))
		client := sfn.New(sfn.Options{Region: "us-east-1", Credentials: aws.AnonymousCredentials{}, BaseEndpoint: aws.String(server.URL)})
		handler, err := testOperationHandler("", env(githubEnv), awsClients{SFN: client})
		if err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		cancel := func() {}
		remaining := reportReserve + 50*time.Millisecond
		if !originalFirst {
			ctx, cancel = context.WithTimeout(ctx, remaining)
			remaining = time.Minute
		}
		_, err = handler.(func(context.Context, reviewstatus.Event) (reviewstatus.Result, error))(ctx, reviewstatus.Event{
			ExecutionARN: githubEnv["MAR_EXECUTION_PREFIX"] + "run", ExecutionDeadline: time.Now().Add(remaining).Format(time.RFC3339Nano),
		})
		cancel()
		server.Close()
		want, phase := "ReportFailed.timed_out", "report"
		if originalFirst {
			want, phase = cloudstage.ExecutionDeadlineFailure, "execution_deadline"
		}
		got := records(t, logs, "review_status_update_failed")
		if invokeError(t, err).Type != want || len(got) != 1 || got[0]["phase"] != phase {
			t.Fatalf("original_first=%t error=%v logs=%v", originalFirst, err, got)
		}
	}
}

func TestRawStageMetadataDoesNotReachStrictDecoders(t *testing.T) {
	started := time.Now().Add(-10 * time.Second).UTC()
	for _, budget := range []time.Duration{30 * time.Second, 60 * time.Second} {
		ctx, raw, cancel, err := rawStageContext(context.Background(), json.RawMessage(fmt.Sprintf(`{"stage_started_at":%q,"run_id":"testrun000000001"}`, started.Format(time.RFC3339Nano))), budget)
		if err != nil {
			t.Fatal(err)
		}
		deadline, _ := ctx.Deadline()
		cancel()
		if !deadline.Equal(started.Add(budget)) || strings.Contains(string(raw), "stage_started_at") || !strings.Contains(string(raw), "testrun000000001") {
			t.Fatalf("deadline=%v raw=%s", deadline, raw)
		}
	}
}

// Operation tests exercise the configured reporter; deployment delivery is
// independently tested through newHandler's raw SQS public boundary.
func testOperationHandler(mode string, env func(string) string, c awsClients) (any, error) {
	h, err := configureHandler(mode, env, c)
	if report, ok := h.(reportHandler); ok {
		return report.handle, err
	}
	return h, err
}

func TestDeployedReporterAcceptsOnlySQS(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(logctx.New(&logs, "report"))
	defer slog.SetDefault(old)
	values := map[string]string{}
	for key, value := range githubEnv {
		values[key] = value
	}
	values["MAR_STATUS_QUEUE_ARN"] = "arn:aws:sqs:us-east-1:123456789012:status.fifo"
	client := sfn.New(sfn.Options{Region: "us-east-1", Credentials: aws.AnonymousCredentials{}})
	handler, err := newHandler("", env(values), awsClients{SFN: client})
	if err != nil {
		t.Fatal(err)
	}
	entry := invocation("", handler, aws.Config{}, "")
	ctx := lambdacontext.NewContext(context.Background(), &lambdacontext.LambdaContext{AwsRequestID: "report-invocation"})
	// A valid execution identity on the old direct boundary must never reach
	// even DescribeExecution (the nil storage dependencies would fail later).
	if _, err := entry.Invoke(ctx, []byte(`{"execution_arn":"arn:aws:states:us-east-1:123456789012:execution:review:one","task_token":"PRIVATE_CALLBACK"}`)); err != nil {
		t.Fatal(err)
	}
	lines := logctxtest.Lines(t, logs.Bytes())
	logctxtest.RequireCommon(t, lines, "report")
	for _, line := range lines {
		if line["lambda_request_id"] != "report-invocation" {
			t.Errorf("lost reporter invocation identity: %v", line)
		}
	}
	if !strings.Contains(logs.String(), "status_queue_rejected") || strings.Contains(logs.String(), "PRIVATE_CALLBACK") {
		t.Fatalf("unsafe rejection logging: %s", &logs)
	}
}

type queuedReportStore struct{ objectStub }

func (s *queuedReportStore) PutObject(_ context.Context, in *s3.PutObjectInput, _ ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	if aws.ToString(in.IfNoneMatch) != "*" {
		return nil, errors.New("queued report write must be immutable")
	}
	out, err := s.bodies.PutObject(in)
	if err == nil {
		s.listed = append(s.listed, aws.ToString(in.Key))
	}
	return out, err
}

type queuedReportExecution struct {
	executionStub
	failures []*sfn.SendTaskFailureInput
}

func (*queuedReportExecution) SendTaskHeartbeat(context.Context, *sfn.SendTaskHeartbeatInput, ...func(*sfn.Options)) (*sfn.SendTaskHeartbeatOutput, error) {
	return &sfn.SendTaskHeartbeatOutput{}, nil
}

func (*queuedReportExecution) SendTaskSuccess(context.Context, *sfn.SendTaskSuccessInput, ...func(*sfn.Options)) (*sfn.SendTaskSuccessOutput, error) {
	return nil, errors.New("failed report sent a success callback")
}

func (e *queuedReportExecution) SendTaskFailure(_ context.Context, input *sfn.SendTaskFailureInput, _ ...func(*sfn.Options)) (*sfn.SendTaskFailureOutput, error) {
	e.failures = append(e.failures, input)
	return &sfn.SendTaskFailureOutput{}, nil
}

func TestQueuedReportFailureCorrelatesHandlerLogReceiptAndCallback(t *testing.T) {
	const queueARN = "arn:aws:sqs:us-east-1:123456789012:status.fifo"
	const messageID = "queue-message-id"
	const key = "runs/testrun000000001/admission.json"
	const code = "ReportFailed.artifact_transfer_failed"
	const cause = "Ordered reporting failed; inspect reporter logs and private queue delivery evidence."
	logs := captureLogs(t)
	values := map[string]string{}
	for k, v := range githubEnv {
		values[k] = v
	}
	values["MAR_STATUS_QUEUE_ARN"] = queueARN
	values["MAR_STATUS_DLQ_ARN"] = queueARN + "-dlq"
	store := &queuedReportStore{objectStub{listed: []string{key}, getErr: testevidence.APIError{Code: "SlowDown", Status: 503}, bodies: map[string][]byte{}}}
	execution := &queuedReportExecution{executionStub: executionStub{input: reportInput(t)}}
	handler, err := newHandler("", env(values), awsClients{SFN: execution, S3: store})
	if err != nil {
		t.Fatal(err)
	}
	arn := values["MAR_EXECUTION_PREFIX"] + "run"
	envelope := statusqueue.Envelope{Version: statusqueue.Version, Kind: "workflow", TaskToken: "PRIVATE_CALLBACK_TOKEN",
		Deadline: time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano), Event: reviewstatus.Event{ExecutionARN: arn}}
	body, err := json.Marshal(envelope)
	if err != nil {
		t.Fatal(err)
	}
	batch := events.SQSEvent{Records: []events.SQSMessage{{MessageId: messageID, EventSource: "aws:sqs",
		Body: string(body), Attributes: map[string]string{"MessageGroupId": statusqueue.Group}}}}
	ctx := lambdacontext.NewContext(context.Background(), &lambdacontext.LambdaContext{AwsRequestID: "queue-report-request"})
	// Without a lifecycle table, the DLQ goes directly to the worker. A
	// subsequent main-queue delivery must reuse its receipt and callback.
	entry := invocation("", handler, aws.Config{}, "")
	for i, source := range []string{values["MAR_STATUS_DLQ_ARN"], queueARN} {
		batch.Records[0].EventSourceARN = source
		if _, err := logctxtest.Invoke(t, ctx, entry, batch); err != nil {
			t.Fatal(err)
		}
		if len(execution.failures) != i+1 || aws.ToString(execution.failures[i].Error) != code {
			t.Fatalf("source %s: expected callback %d with %s", source, i+1, code)
		}
		store.getErr = nil // Allow the retry to read the committed receipt.
	}
	callback := execution.failures[0]
	if aws.ToString(callback.Error) != code || aws.ToString(callback.Cause) != cause || aws.ToString(callback.TaskToken) != envelope.TaskToken {
		t.Fatalf("wrong callback code or cause: %q, %q", aws.ToString(callback.Error), aws.ToString(callback.Cause))
	}
	var receipt statusqueue.Receipt
	raw := store.bodies[statusqueue.ReceiptKey(queueARN, messageID, "")]
	_, digest := artifacts.HashBytes(body)
	if err := json.Unmarshal(raw, &receipt); err != nil || receipt.Version != statusqueue.Version || !receipt.Matches(messageID, digest, "") ||
		receipt.ErrorType != code || receipt.Cause != cause || receipt.Result.RunID != "testrun000000001" || receipt.Result.Status != "unknown" {
		t.Fatalf("receipt=%+v err=%v", receipt, err)
	}
	if _, err := time.Parse(time.RFC3339Nano, receipt.CompletedAt); err != nil {
		t.Fatal(err)
	}
	got := records(t, logs, "review_status_update_failed")
	if len(got) != 1 || len(records(t, logs, "status_queue_report_failed")) != 0 {
		t.Fatalf("missing or duplicated report failure: %s", logs)
	}
	for field, want := range map[string]any{"level": "ERROR", "run_id": "testrun000000001", "execution_arn": arn,
		"lambda_request_id": "queue-report-request", "message_id": messageID, "report_error_type": code, "error_type": "*reviewer.Error",
		"classification": "artifact_transfer_failed", "phase": "evidence", "aws_service": "S3", "aws_operation": "GetObject", "error_code": "SlowDown"} {
		if got[0][field] != want {
			t.Fatalf("%s=%v want %v in %v", field, got[0][field], want, got[0])
		}
	}
	if strings.Contains(logs.String(), "PRIVATE_") || bytes.Contains(raw, []byte("PRIVATE_")) {
		t.Fatal("private callback or dependency text leaked")
	}
}

func TestECSStoppedInvocationAddsRequestIDWithoutInvocationError(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(logctx.New(&logs, "ecs-stopped"))
	defer slog.SetDefault(old)
	// Deployed-width identity: the stack's cluster name and a 32-hex task ID.
	task := logbudget.TaskARN
	cluster := strings.Replace(task[:strings.LastIndexByte(task, '/')], ":task/", ":cluster/", 1)
	handler, err := newHandler("ecs-stopped", env(map[string]string{
		"MAR_COMPLETION_DEFINITIONS": `{"version":1,"prefix":"arn:aws:ecs:us-east-1:123456789012:task-definition/","images":["pinned"],"definitions":[{"name":"review:1","stage":"review","image":0}]}`,
		"MAR_COMPLETION_EXECUTIONS":  `["arn:aws:states:us-east-1:123456789012:execution:ReviewMachine-"]`,
		"MAR_STOP_ONLY_TASKS":        `{"prefix":"MultiAgentReviewer","workflows":[{"families":["PrepareTask07F4C9F1","FinalizeTaskC1F747AA"],"machines":["ReviewMachine"]}],"auth":{"CodexConnection":"CodexAuthTask"},"sql":{"family":"multi-agent-reviewer-lifecycle-sql","stack":"arn:aws:cloudformation:us-east-1:123456789012:stack/MultiAgentReviewer/a10ca680-74aa-11ed-afa5-12a876543210"}}`,
		"MAR_CLUSTER_ARN":            cluster,
	}), awsClients{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := lambdacontext.NewContext(context.Background(), &lambdacontext.LambdaContext{AwsRequestID: logbudget.RequestID})
	event := map[string]any{"source": "aws.ecs", "detail-type": "ECS Task State Change", "detail": map[string]any{
		"clusterArn": cluster, "taskArn": task, "group": "arn:aws:states:us-east-1:123456789012:execution:ReviewMachine-Test:run",
		"taskDefinitionArn": "arn:aws:ecs:us-east-1:123456789012:task-definition/review:1", "lastStatus": "STOPPED", "desiredStatus": "STOPPED",
		"stopCode": "UserInitiated", "stoppedAt": "2026-11-20T20:57:43Z",
		"containers": []any{map[string]any{"name": "host", "lastStatus": "STOPPED", "exitCode": 0}},
	}}
	response, err := logctxtest.Invoke(t, ctx, invocation("ecs-stopped", handler, aws.Config{}, ""), event)
	if err != nil || string(response) != "null" {
		t.Fatalf("response=%q err=%v", response, err)
	}
	lines := logctxtest.Lines(t, logctxtest.Without(t, logs.Bytes(), "work_phase"))
	logctxtest.RequireCommon(t, lines, "ecs-stopped")
	if len(lines) != 1 || lines[0]["msg"] != "task_killed" || lines[0]["level"] != "ERROR" || lines[0]["lambda_request_id"] != logbudget.RequestID || lines[0]["task_arn"] != task {
		t.Fatalf("got %v", lines)
	}
	if _, present := lines[0]["task_definition_family"]; present {
		t.Fatalf("native kill fields changed: %v", lines[0])
	}
	logbudgettest.Check(t, logbudget.TaskKilled, logs.Bytes())

	logs.Reset()
	detail := event["detail"].(map[string]any)
	otherTask := task[:len(task)-1] + "b"
	detail["taskArn"] = otherTask
	detail["stopCode"] = "EssentialContainerExited"
	response, err = logctxtest.Invoke(t, ctx, invocation("ecs-stopped", handler, aws.Config{}, ""), event)
	if err != nil || string(response) != "null" {
		t.Fatalf("ordinary STOPPED failed: response=%q err=%v", response, err)
	}
	logbudgettest.Check(t, logbudget.TaskStopped, logs.Bytes())
	detail["taskArn"] = task[:len(task)-1] + "c"
	detail["stopCode"] = "EssentialContainerExited"
	detail["stoppedReason"] = "Essential container in task exited"
	detail["containers"] = []any{map[string]any{"name": "host", "lastStatus": "STOPPED", "exitCode": 137, "reason": "OutOfMemoryError: Container killed due to memory usage"}}
	for delivery, c := range []struct {
		unit logbudget.Unit
		want []string
	}{{logbudget.TaskKilled, []string{"task_killed"}}, {logbudget.KillReplay, []string{"task_killed"}}} {
		logs.Reset()
		response, err = logctxtest.Invoke(t, ctx, invocation("ecs-stopped", handler, aws.Config{}, ""), event)
		if err != nil || string(response) != "null" {
			t.Fatalf("OOM STOPPED delivery %d failed: response=%q err=%v", delivery+1, response, err)
		}
		lines := logctxtest.Lines(t, logctxtest.Without(t, logs.Bytes(), "work_phase"))
		var got []string
		for _, line := range lines {
			got = append(got, line["msg"].(string))
		}
		if !slices.Equal(got, c.want) {
			t.Fatalf("OOM STOPPED delivery %d wrote %v, want %v: %v", delivery+1, got, c.want, lines)
		}
		if last := lines[len(lines)-1]; last["exit_code"] != float64(137) || last["level"] != "ERROR" {
			t.Fatalf("OOM STOPPED delivery %d kill record: %v", delivery+1, last)
		}
		logbudgettest.Check(t, c.unit, logs.Bytes())
	}

	detail["taskArn"] = task[:len(task)-1] + "d"
	detail["taskDefinitionArn"] = "arn:aws:ecs:us-east-1:123456789012:task-definition/MultiAgentReviewerFinalizeTaskC1F747AA:3"
	detail["stopCode"] = "EssentialContainerExited"
	detail["stoppedReason"] = "Essential container in task exited"
	detail["containers"] = []any{map[string]any{"name": "host", "lastStatus": "STOPPED", "exitCode": 0}}
	logs.Reset()
	response, err = logctxtest.Invoke(t, ctx, invocation("ecs-stopped", handler, aws.Config{}, ""), event)
	if err != nil || string(response) != "null" || len(logctxtest.Without(t, logs.Bytes(), "work_phase")) != 0 {
		t.Fatalf("log-only ordinary STOPPED: response=%q err=%v logs=%s", response, err, logs.Bytes())
	}
	detail["stopCode"] = "UserInitiated"
	detail["stoppedReason"] = "MAR: workflow run has ended"
	detail["containers"] = []any{map[string]any{"name": "host", "lastStatus": "STOPPED", "exitCode": 143}}
	logs.Reset()
	response, err = logctxtest.Invoke(t, ctx, invocation("ecs-stopped", handler, aws.Config{}, ""), event)
	lines = logctxtest.Lines(t, logctxtest.Without(t, logs.Bytes(), "work_phase"))
	if err != nil || string(response) != "null" || len(lines) != 1 || lines[0]["msg"] != "task_killed" ||
		lines[0]["level"] != "WARN" || lines[0]["task_definition_family"] != "MultiAgentReviewerFinalizeTaskC1F747AA" {
		t.Fatalf("log-only kill STOPPED: response=%q err=%v lines=%v", response, err, lines)
	}
	logbudgettest.Check(t, logbudget.TaskKilled, logs.Bytes())
}

func TestECSStoppedLogOnlyInvocations(t *testing.T) {
	const (
		cluster         = "arn:aws:ecs:us-east-1:123456789012:cluster/MultiAgentReviewer-Cluster-AbCdEf"
		task            = "arn:aws:ecs:us-east-1:123456789012:task/MultiAgentReviewer-Cluster-AbCdEf/a0b1c2d3e4f5a0b1c2d3e4f5a0b1c2d3"
		familyPrefix    = "arn:aws:ecs:us-east-1:123456789012:task-definition/"
		reviewGroup     = "arn:aws:states:us-east-1:123456789012:execution:ReviewMachine49B6703C-j2EExb6HMc0p:review-31"
		canaryGroup     = "arn:aws:states:us-east-1:123456789012:execution:ResumeCanaryMachine9EC194D0-CaNaRy:canary-31"
		fixtureGroup    = "arn:aws:states:us-east-1:123456789012:execution:FixtureMachine4389872B-FiXtUrE:fixture-31"
		connectionGroup = "arn:aws:states:us-east-1:123456789012:execution:CodexConnectionA0BDCA1D-CoNnEcT:connection-31"
		catalogGroup    = "arn:aws:states:us-east-1:123456789012:execution:ModelCatalogMachine1E2D3C4B-CaTaLoG:catalog-31"
		// Longer than Token's 128 characters, as a long stack name makes it.
		stackGroup    = "arn:aws:cloudformation:us-east-1:123456789012:stack/MultiAgentReviewer-Installation-With-A-Long-Stack-Name/a10ca680-74aa-11ed-afa5-12a876543210"
		prepareFamily = "MultiAgentReviewerPrepareTask07F4C9F1"
		publishFamily = "MultiAgentReviewerFinalizeTaskC1F747AA"
		authFamily    = "MultiAgentReviewerCodexAuthTaskB8995914"
		directGroup   = "family:" + authFamily
		sqlFamily     = "multi-agent-reviewer-lifecycle-sql"
	)
	settings := map[string]string{
		"MAR_COMPLETION_DEFINITIONS": `{"version":1,"prefix":"arn:aws:ecs:us-east-1:123456789012:task-definition/","images":["sha256:pinned"],"definitions":[{"name":"review:25","stage":"review","image":0}]}`,
		"MAR_COMPLETION_EXECUTIONS":  `["arn:aws:states:us-east-1:123456789012:execution:ReviewMachine49B6703C-","arn:aws:states:us-east-1:123456789012:execution:ResumeCanaryMachine9EC194D0-","arn:aws:states:us-east-1:123456789012:execution:FixtureMachine4389872B-"]`,
		"MAR_STOP_ONLY_TASKS": `{"prefix":"MultiAgentReviewer","workflows":[
			{"families":["PrepareTask07F4C9F1","FinalizeTaskC1F747AA"],"machines":["ReviewMachine49B6703C","ResumeCanaryMachine9EC194D0"]},
			{"families":["FixturePrepareTaskE83DB92B","FixtureFinalizeTaskCD0CA361","FixtureLaunchFailedTask1E917135"],"machines":["FixtureMachine4389872B"]},
			{"families":["CodexCatalogTask5D3B3E9F"],"machines":["ModelCatalogMachine1E2D3C4B"]}],
			"auth":{"CodexConnectionA0BDCA1D":"CodexAuthTaskB8995914","GrokConnection1E2D3C4B":"GrokAuthTaskA5ABA866"},
			"sql":{"family":"multi-agent-reviewer-lifecycle-sql","stack":"` + stackGroup + `"}}`,
		"MAR_CLUSTER_ARN": cluster,
	}
	handler, err := newHandler("ecs-stopped", func(name string) string {
		if name == "MAR_BUCKET" {
			t.Fatal("STOPPED observer read MAR_BUCKET")
		}
		return settings[name]
	}, awsClients{})
	if err != nil {
		t.Fatal(err)
	}
	invoke := invocation("ecs-stopped", handler, aws.Config{}, "")
	ctx := lambdacontext.NewContext(context.Background(), &lambdacontext.LambdaContext{AwsRequestID: "synthetic-stop-invocation"})
	host := func(fields map[string]any) []any {
		container := map[string]any{"name": "host", "lastStatus": "STOPPED"}
		for key, value := range fields {
			container[key] = value
		}
		return []any{container}
	}
	detail := func(family, group string) map[string]any {
		return map[string]any{
			"clusterArn": cluster, "taskArn": task, "group": group,
			"taskDefinitionArn": familyPrefix + family + ":3",
			"lastStatus":        "STOPPED", "desiredStatus": "STOPPED",
			"stopCode": "UserInitiated", "stoppedReason": "PRIVATE_OPERATOR_REASON",
			"stoppedAt":  "2026-11-20T20:57:43Z",
			"containers": host(map[string]any{"exitCode": 143}),
			"overrides": map[string]any{"containerOverrides": []any{map[string]any{
				"name": "host", "environment": []any{
					map[string]any{"name": "MAR_CLOUD_REQUEST", "value": `{"run_id":"PRIVATE_OVERRIDE","task_definition_family":"FORGED"}`},
				},
			}}},
		}
	}
	deliver := func(t *testing.T, observer lambda.Handler, fields map[string]any) {
		t.Helper()
		response, err := logctxtest.Invoke(t, ctx, observer, map[string]any{
			"version": "0", "id": "b486c563-7f87-49e1-a116-f83b31ca2338",
			"source": "aws.ecs", "detail-type": "ECS Task State Change", "account": "123456789012",
			"time": "2026-11-20T20:57:44Z", "region": "us-east-1", "resources": []string{task}, "detail": fields,
		})
		if err != nil || string(response) != "null" {
			t.Fatalf("response=%q err=%v", response, err)
		}
	}
	for _, tc := range []struct {
		name, family, group, reason, level, stoppedReason string
	}{
		{name: "live preparation", family: prepareFamily, group: reviewGroup},
		{name: "canary preparation", family: prepareFamily, group: canaryGroup},
		{name: "fixture preparation", family: "MultiAgentReviewerFixturePrepareTaskE83DB92B", group: fixtureGroup},
		{name: "live Publish", family: publishFamily, group: reviewGroup, reason: "MAR: workflow review-31 has ended", level: "WARN", stoppedReason: "workflow_ended"},
		{name: "canary Publish", family: publishFamily, group: canaryGroup},
		{name: "fixture finalization", family: "MultiAgentReviewerFixtureFinalizeTaskCD0CA361", group: fixtureGroup},
		{name: "fixture launch-failure task that started", family: "MultiAgentReviewerFixtureLaunchFailedTask1E917135", group: fixtureGroup},
		{name: "browser sign-in", family: authFamily, group: connectionGroup, reason: "hosted authentication aborted"},
		{name: "direct sign-in ended", family: authFamily, group: directGroup, reason: "hosted authentication aborted", level: "WARN", stoppedReason: "sign_in_ended"},
		{name: "near miss direct sign-in reason", family: authFamily, group: directGroup, reason: "hosted authentication aborted "},
		{name: "catalog", family: "MultiAgentReviewerCodexCatalogTask5D3B3E9F", group: catalogGroup},
		{name: "SQL", family: sqlFamily, group: stackGroup},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLogs(t)
			event := detail(tc.family, tc.group)
			if tc.reason != "" {
				event["stoppedReason"] = tc.reason
			}
			deliver(t, invoke, event)
			lines := logctxtest.Lines(t, logctxtest.Without(t, logs.Bytes(), "work_phase"))
			logctxtest.RequireCommon(t, lines, "review-status")
			if len(lines) != 1 || lines[0]["msg"] != "task_killed" {
				t.Fatalf("got %v", lines)
			}
			line := lines[0]
			level := tc.level
			if level == "" {
				level = "ERROR"
			}
			for key, want := range map[string]any{
				"level": level, "task_arn": task, "task_definition_family": tc.family,
				"lambda_request_id": "synthetic-stop-invocation", "stop_code": "UserInitiated", "exit_code": float64(143),
			} {
				if line[key] != want {
					t.Fatalf("%s=%v, want %v: %v", key, line[key], want, line)
				}
			}
			if got, present := line["stopped_reason"]; (tc.stoppedReason == "" && present) || (tc.stoppedReason != "" && got != tc.stoppedReason) {
				t.Fatalf("unexpected stopped_reason: %v", line)
			}
			for _, key := range []string{"group", "run_id", "execution_arn", "pr", "stoppedReason", "overrides", "container_reason"} {
				if _, present := line[key]; present {
					t.Fatalf("unexpected %s: %v", key, line)
				}
			}
			if strings.Contains(logs.String(), "PRIVATE_") || strings.Contains(logs.String(), "FORGED") ||
				(tc.reason != "" && strings.Contains(logs.String(), tc.reason)) {
				t.Fatalf("untrusted text in log: %s", logs)
			}
		})
	}

	// Use the same Lambda boundary for both native and other
	// families. Every replay observes its own trusted delivery.
	for _, family := range []struct {
		name, group, marStop string
		retained             bool
	}{
		{"review", reviewGroup, "MAR: workflow review-31 has ended", true},
		{"fixture-review", fixtureGroup, "MAR: workflow fixture-31 has ended", true},
		{"extract", reviewGroup, "MAR: workflow review-31 has ended", true},
		{"fixture-extract", fixtureGroup, "MAR: workflow fixture-31 has ended", true},
		{"normalize", reviewGroup, "MAR: workflow review-31 has ended", true},
		{"fixture-normalize", fixtureGroup, "MAR: workflow fixture-31 has ended", true},
		{prepareFamily, reviewGroup, "MAR: workflow review-31 has ended", false},
		{publishFamily, reviewGroup, "MAR: workflow review-31 has ended", false},
		{"MultiAgentReviewerFixturePrepareTaskE83DB92B", fixtureGroup, "MAR: workflow fixture-31 has ended", false},
		{"MultiAgentReviewerFixtureFinalizeTaskCD0CA361", fixtureGroup, "MAR: workflow fixture-31 has ended", false},
		{"MultiAgentReviewerFixtureLaunchFailedTask1E917135", fixtureGroup, "MAR: workflow fixture-31 has ended", false},
		{"MultiAgentReviewerCodexCatalogTask5D3B3E9F", catalogGroup, "MAR: workflow catalog-31 has ended", false},
		{authFamily, connectionGroup, "MAR: workflow connection-31 has ended", false},
		{authFamily, directGroup, logctx.HostedAuthECSStopReason, false},
		{sqlFamily, stackGroup, "", false},
	} {
		t.Run("unexplained kill classification/"+family.name+"/"+family.group[strings.LastIndexByte(family.group, ':')+1:], func(t *testing.T) {
			reasons := []string{"ordinary", "known_stop", "user_initiated", "oom", "unexplained"}
			if strings.Contains(family.group, ":execution:") {
				reasons = append(reasons, "step_functions_aborted")
			}
			for _, reason := range reasons {
				t.Run(reason, func(t *testing.T) {
					logs := captureLogs(t)
					event := detail(family.name, family.group)
					event["stopCode"] = "EssentialContainerExited"
					event["stoppedReason"] = "Essential container in task exited"
					fields := map[string]any{"exitCode": 137}
					switch reason {
					case "ordinary":
						fields["exitCode"] = 1
					case "known_stop":
						if family.marStop == "" {
							// Direct schema provisioning has no workflow stop
							// reason. ECS gives the independent stop category.
							event["stopCode"] = "TerminationNotice"
						} else {
							event["stopCode"], event["stoppedReason"] = "UserInitiated", family.marStop
						}
					case "user_initiated":
						event["stopCode"], event["stoppedReason"] = "UserInitiated", "manual stop"
					case "step_functions_aborted":
						event["stoppedReason"] = "The Task state in AWS Step Functions execution [" + family.group + "] which was managing this resource was aborted"
					case "oom":
						fields["reason"] = "OutOfMemoryError: credential and review text is private"
					case "unexplained":
						fields["reason"] = "https://example.invalid/secret-callback/ghp_abcdefghijklmnopqrstuvwxyz0123456789"
					}
					event["containers"] = host(fields)
					observer := invoke
					if family.retained {
						settings := maps.Clone(settings)
						settings["MAR_COMPLETION_DEFINITIONS"] = `{"version":1,"prefix":"arn:aws:ecs:us-east-1:123456789012:task-definition/","images":["sha256:pinned"],"definitions":[{"name":"` + family.name + `:1","stage":"review","image":0}]}`
						configured, err := newHandler("ecs-stopped", env(settings), awsClients{S3: struct{ objectClient }{}})
						if err != nil {
							t.Fatal(err)
						}
						observer = invocation("ecs-stopped", configured, aws.Config{}, "")
					}
					for range 2 {
						logs.Reset()
						deliver(t, observer, event)
						warnings := records(t, logs, "task_kill_unexplained")
						if reason != "unexplained" {
							if len(warnings) != 0 {
								t.Fatalf("a classified stop got an unexplained warning: %v", warnings)
							}
							if reason == "user_initiated" {
								kills := records(t, logs, "task_killed")
								if len(kills) != 1 || kills[0]["level"] != "ERROR" {
									t.Fatalf("wrong UserInitiated kill diagnostic: %v", kills)
								}
							}
							continue
						}
						if len(warnings) != 1 {
							t.Fatalf("expected one warning per unexplained STOPPED delivery, got %v", warnings)
						}
						warning := warnings[0]
						if warning["level"] != "WARN" || warning["operation"] != "observe_stopped_task" ||
							warning["exit_code"] != float64(137) || warning["task_arn"] != task ||
							warning["task_definition_family"] != family.name || warning["lambda_request_id"] != "synthetic-stop-invocation" ||
							credential.Contains(logs.Bytes()) || strings.Contains(logs.String(), "example.invalid") {
							t.Fatalf("incorrect or unsafe warning: %s", logs)
						}
						if family.group == stackGroup && warning["stack_arn"] != stackGroup {
							t.Fatalf("warning lost its stack: %v", warning)
						}
					}
				})
			}
		})
	}

	t.Run("redelivery after an incomplete event", func(t *testing.T) {
		logs := captureLogs(t)
		event := detail(authFamily, directGroup)
		event["stopCode"] = "EssentialContainerExited"
		event["containers"] = host(map[string]any{"exitCode": 137})
		deliver(t, invoke, event)
		if lines := records(t, logs, "task_kill_unexplained"); len(lines) != 1 || lines[0]["level"] != "WARN" {
			t.Fatalf("generic 137: %s", logs)
		}
		logs.Reset()
		event["containers"] = host(map[string]any{"exitCode": 137, "reason": "OutOfMemoryError: PRIVATE_DIAGNOSIS"})
		for range 2 {
			deliver(t, invoke, event)
		}
		lines := logctxtest.Lines(t, logctxtest.Without(t, logs.Bytes(), "work_phase"))
		if len(lines) != 2 {
			t.Fatalf("expected one line per qualifying delivery: %s", logs)
		}
		for _, line := range lines {
			if line["msg"] != "task_killed" || line["level"] != "ERROR" || line["container_reason"] != "out_of_memory" || line["exit_code"] != float64(137) || line["task_arn"] != task {
				t.Fatalf("unexpected OOM log: %v", line)
			}
		}
		if strings.Contains(logs.String(), "PRIVATE_") {
			t.Fatalf("untrusted text in log: %s", logs)
		}
	})

	for _, tc := range []struct {
		name, stopCode string
		containers     []any
	}{
		{name: "no host", stopCode: "TerminationNotice", containers: []any{map[string]any{"name": "sidecar", "lastStatus": "STOPPED", "exitCode": 137}}},
		{name: "no start", stopCode: "UserInitiated", containers: host(nil)},
		{name: "ordinary success", stopCode: "EssentialContainerExited", containers: host(map[string]any{"exitCode": 0})},
		{name: "failure before launch", stopCode: "TaskFailedToStart", containers: host(map[string]any{"exitCode": 137, "reason": "OutOfMemoryError"})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLogs(t)
			event := detail("MultiAgentReviewerFixtureLaunchFailedTask1E917135", fixtureGroup)
			event["stopCode"], event["containers"] = tc.stopCode, tc.containers
			deliver(t, invoke, event)
			if len(logctxtest.Without(t, logs.Bytes(), "work_phase")) != 0 {
				t.Fatalf("unexpected kill: %s", logs)
			}
		})
	}

	for _, tc := range []struct{ name, field, value string }{
		{"foreign event source", "source", "mar.custom"},
		{"wrong event type", "detail-type", "ECS Container Instance State Change"},
		{"foreign cluster", "clusterArn", cluster + "-foreign"},
		{"foreign task ARN", "taskArn", strings.Replace(task, "123456789012", "987654321098", 1)},
		{"noncanonical task ARN", "taskArn", strings.ToUpper(task)},
		{"foreign definition account", "taskDefinitionArn", strings.Replace(familyPrefix, "123456789012", "987654321098", 1) + authFamily + ":3"},
		{"foreign definition Region", "taskDefinitionArn", strings.Replace(familyPrefix, "us-east-1", "us-west-2", 1) + authFamily + ":3"},
		{"adjacent family", "taskDefinitionArn", familyPrefix + authFamily + "Other:3"},
		{"absent revision", "taskDefinitionArn", familyPrefix + authFamily},
		{"zero revision", "taskDefinitionArn", familyPrefix + authFamily + ":0"},
		{"noncanonical revision", "taskDefinitionArn", familyPrefix + authFamily + ":03"},
		{"signed revision", "taskDefinitionArn", familyPrefix + authFamily + ":+3"},
		{"foreign workflow", "group", reviewGroup},
		{"another provider's group", "group", "family:MultiAgentReviewerGrokAuthTaskA5ABA866"},
		{"another provider's workflow", "group", "arn:aws:states:us-east-1:123456789012:execution:GrokConnection1E2D3C4B-GrOk:connection-31"},
		{"malformed execution group", "group", connectionGroup + ":forged"},
		{"foreign workflow account", "group", strings.Replace(connectionGroup, "123456789012", "987654321098", 1)},
		{"missing stop time", "stoppedAt", ""},
		{"running task", "lastStatus", "RUNNING"},
		{"not stopped", "desiredStatus", "RUNNING"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLogs(t)
			fields := detail(authFamily, connectionGroup)
			event := map[string]any{"source": "aws.ecs", "detail-type": "ECS Task State Change", "detail": fields}
			if _, inEnvelope := event[tc.field]; inEnvelope {
				event[tc.field] = tc.value
			} else {
				fields[tc.field] = tc.value
			}
			_, err := logctxtest.Invoke(t, ctx, invoke, event)
			if err == nil || len(records(t, logs, "task_killed")) != 0 {
				t.Fatalf("untrusted event produced a kill or succeeded: err=%v logs=%s", err, logs)
			}
		})
	}
}

type ssmValueStub struct {
	value string
}

func (s ssmValueStub) GetParameter(_ context.Context, in *ssm.GetParameterInput, _ ...func(*ssm.Options)) (*ssm.GetParameterOutput, error) {
	return &ssm.GetParameterOutput{Parameter: &ssmtypes.Parameter{Name: in.Name, Type: ssmtypes.ParameterTypeSecureString, Value: aws.String(s.value)}}, nil
}

func TestReadOnlyParametersRefusesMutations(t *testing.T) {
	ro := readOnlyParameters{ssm: ssmValueStub{value: "secret-key"}}
	out, err := ro.GetParameter(context.Background(), &ssm.GetParameterInput{Name: aws.String("/multi-agent-reviewer/license/key/1")})
	if err != nil || aws.ToString(out.Parameter.Value) != "secret-key" {
		t.Fatalf("GetParameter = %v, err=%v", out, err)
	}
	if _, err := ro.PutParameter(context.Background(), &ssm.PutParameterInput{Name: aws.String("/x")}); err == nil {
		t.Fatal("PutParameter unexpectedly succeeded on readOnlyParameters")
	}
	if _, err := ro.DeleteParameter(context.Background(), &ssm.DeleteParameterInput{Name: aws.String("/x")}); err == nil {
		t.Fatal("DeleteParameter unexpectedly succeeded on readOnlyParameters")
	}
}

func TestClassifyLicenseEvaluationError(t *testing.T) {
	if _, block := classifyLicenseEvaluationError(&smithy.GenericAPIError{Code: "AccessDeniedException", Message: "denied"}); block {
		t.Fatal("AWS API error should fail as service/internal error, not license_blocked")
	}
	if _, block := classifyLicenseEvaluationError(artifacts.ServiceFailure(context.Background(), "DynamoDB", "GetItem", "licensing", errors.New("boom"))); block {
		t.Fatal("artifacts AWS service failure should not classify as license_blocked")
	}
	if _, block := classifyLicenseEvaluationError(context.DeadlineExceeded); block {
		t.Fatal("DeadlineExceeded should not classify as license_blocked")
	}
	if res, block := classifyLicenseEvaluationError(fmt.Errorf("wrapped: %w", management.ErrMissing)); !block || res.Allowed || res.Reason != "disconnected" || res.ErrorCode != "invalid_installation_key" {
		t.Fatalf("ErrMissing = %+v, block=%v", res, block)
	}
	if res, block := classifyLicenseEvaluationError(&licensing.Error{Status: 409, Code: "commercial_use_required"}); !block || res.Allowed || res.Reason != "use_required" || res.ErrorCode != "commercial_use_required" {
		t.Fatalf("use_required = %+v, block=%v", res, block)
	}
	if res, block := classifyLicenseEvaluationError(&licensing.Error{Status: 401, Code: "invalid_installation_key"}); !block || res.Allowed || res.Reason != "disconnected" || res.ErrorCode != "invalid_installation_key" {
		t.Fatalf("revoked = %+v, block=%v", res, block)
	}
	if res, block := classifyLicenseEvaluationError(&licensing.ClientError{Category: "invalid_request"}); !block || res.Allowed || res.Reason != "licensing_unavailable" || res.ErrorCode != "invalid_request" {
		t.Fatalf("clientErr = %+v, block=%v", res, block)
	}
	if _, block := classifyLicenseEvaluationError(&licensing.ClientError{Category: "transport"}); block {
		t.Fatal("transient ClientError should not classify as license_blocked")
	}
}

const licenseAccount = "f7240b7e-86f9-4c0e-b0f7-6dfe3edb8c87"

type licenseTable struct {
	management.DynamoAPI
	state      string
	cacheReads int
}

func (d *licenseTable) GetItem(_ context.Context, in *dynamodb.GetItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	data := d.state
	if in.Key["sk"].(*dynamotypes.AttributeValueMemberS).Value == "cache" {
		d.cacheReads++
		data = `{"installation_id":"here","key_attempt":"current","outcome":"license","license":{"account_id":"` + licenseAccount + `","use":"commercial","status":"subscription_expired","paid_through":"2026-01-01T00:00:00Z"}}`
	}
	return &dynamodb.GetItemOutput{Item: map[string]dynamotypes.AttributeValue{"data": &dynamotypes.AttributeValueMemberS{Value: data}}}, nil
}

// Keep the stale snapshot so a second read cannot supply the live dates.
func (*licenseTable) PutItem(context.Context, *dynamodb.PutItemInput, ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	return &dynamodb.PutItemOutput{}, nil
}

type licenseResponse string

func (live licenseResponse) RoundTrip(*http.Request) (*http.Response, error) {
	if live == "" {
		return nil, errors.New("offline")
	}
	body := `{"account_id":"` + licenseAccount + `","use":"commercial",` + string(live) + `}`
	return &http.Response{StatusCode: 200, Header: http.Header{"Cache-Control": {"no-store"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func TestLicenseEvaluatorReportsOnlyEvaluatedLicenseDates(t *testing.T) {
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	state := func(connection, installation, attempt, account string) string {
		return fmt.Sprintf(`{"license":{"Connection":%q,"Installation":%q,"KeyAttempt":%q,"AccountID":%q}}`, connection, installation, attempt, account)
	}
	check := func(record string, live licenseResponse, want cloudstage.LicenseCheckResult, reads int) {
		t.Helper()
		http.DefaultTransport = live
		table := &licenseTable{state: record}
		evaluate := licenseEvaluator(&management.LicenseConnection{
			Store:      management.DynamoStore{API: table, Table: "auth"},
			Parameters: readOnlyParameters{ssm: ssmValueStub{value: "synthetic-installation-key"}},
			Client:     licensing.NewClient(),
		})
		got, err := evaluate(t.Context(), cloudstage.LicenseCheckRequest{AuthorID: 7, AuthorType: "User", AuthorLogin: "alice"})
		if err != nil || got != want || table.cacheReads != reads {
			t.Errorf("got %+v, err=%v, cache reads=%d; want %+v, %d", got, err, table.cacheReads, want, reads)
		}
	}

	connected := state("connected", "here", "current", licenseAccount)
	check(connected, `"status":"payment_recovery","recovery_ends_at":"2026-12-15T00:00:00Z","licensed_github_ids":[7]`,
		cloudstage.LicenseCheckResult{Allowed: true, Reason: "allowed", Use: "commercial", Status: "payment_recovery", PaymentWarning: true, RecoveryEndsAt: "2026-12-15T00:00:00Z"}, 1)
	check(connected, `"status":"payment_paused","recovery_ends_at":"2026-11-15T00:00:00Z"`,
		cloudstage.LicenseCheckResult{Reason: "payment_paused", Use: "commercial", Status: "payment_paused", RecoveryEndsAt: "2026-11-15T00:00:00Z"}, 1)
	check(connected, `"status":"trial_expired","trial_started_at":"2026-10-01T00:00:00Z","trial_ends_at":"2026-10-15T00:00:00Z"`,
		cloudstage.LicenseCheckResult{Reason: "trial_expired", Use: "commercial", Status: "trial_expired", TrialEndsAt: "2026-10-15T00:00:00Z"}, 1)
	check(connected, `"status":"subscription_expired","paid_through":"2026-11-15T00:00:00Z"`,
		cloudstage.LicenseCheckResult{Reason: "subscription_expired", Use: "commercial", Status: "subscription_expired", PaidThrough: "2026-11-15T00:00:00Z"}, 1)

	outage := cloudstage.LicenseCheckResult{Reason: "outage_no_cache", UsedOutageGrace: true}
	check(state("connected", "elsewhere", "current", licenseAccount), "", outage, 1)
	check(state("connected", "here", "other", licenseAccount), "", outage, 1)
	check(state("connected", "here", "current", "0c1283e7-a4d2-4757-87fa-8936d7a48189"), "", outage, 2)
	check(state("unlinked", "here", "current", licenseAccount), "", cloudstage.LicenseCheckResult{Reason: "never_connected"}, 0)
	check(state("disconnected", "here", "current", licenseAccount), "", cloudstage.LicenseCheckResult{Reason: "disconnected"}, 1)
}

func TestAdmissionModeExtractionAndDispatch(t *testing.T) {
	mode, stripped, err := extractAdmissionMode(json.RawMessage(`{"mode":"pre_agent","run_id":"testrun000000001"}`))
	if err != nil || mode != "pre_agent" || strings.Contains(string(stripped), `"mode"`) {
		t.Fatalf("mode=%q stripped=%s err=%v", mode, stripped, err)
	}
	mode, _, err = extractAdmissionMode(json.RawMessage(`{"run_id":"testrun000000001"}`))
	if err != nil || mode != "" {
		t.Fatalf("default mode=%q err=%v", mode, err)
	}
	if _, _, err := extractAdmissionMode(json.RawMessage(`{"mode":123}`)); err == nil {
		t.Fatal("expected invalid mode type error")
	}

	captureLogs(t)
	handler, err := testOperationHandler("admission", env(githubEnv), awsClients{S3: &objectStub{}, SSM: &parameterStub{}})
	if err != nil {
		t.Fatalf("testOperationHandler(admission): %v", err)
	}
	admit := handler.(func(context.Context, json.RawMessage) (cloudstage.AdmissionResult, error))
	_, err = invocation("admission", admit, aws.Config{}, "").Invoke(context.Background(), json.RawMessage(`{"mode":"bogus","run_id":"testrun000000001"}`))
	var invErr messages.InvokeResponse_Error
	if !errors.As(err, &invErr) || invErr.Type != "AdmissionFailed.invalid_request" {
		t.Fatalf("invalid mode err = %#v (type=%s)", err, invErr.Type)
	}
}

// The reporter that handles Check actions refuses to start without the
// lifecycle table, replay function and live workflow, so a misconfigured
// deployment fails at startup instead of on the first click.
func TestResumeReporterRequiresCheckActionConfiguration(t *testing.T) {
	client := sfn.New(sfn.Options{Region: "us-east-1", Credentials: aws.AnonymousCredentials{}})
	for missing, reason := range map[string]string{
		"MAR_LIFECYCLE_TABLE":   "manual_review_unavailable",
		"MAR_LIFECYCLE_REPLAY":  "manual_review_unavailable",
		"MAR_STATE_MACHINE_ARN": "review_workflow_unavailable",
	} {
		t.Run(missing, func(t *testing.T) {
			values := map[string]string{"MAR_RESUME_AUTHORIZER": "authorizer", "MAR_LIFECYCLE_TABLE": "lifecycle", "MAR_LIFECYCLE_REPLAY": "replay", "MAR_STATE_MACHINE_ARN": "machine"}
			for key, value := range githubEnv {
				values[key] = value
			}
			values["MAR_STATUS_QUEUE_ARN"] = "arn:aws:sqs:us-east-1:123456789012:status.fifo"
			delete(values, missing)
			built := false
			handler, err := newHandler("", env(values), awsClients{SFN: client, ManualReview: func(string, string) func(context.Context, lifecycle.Intent) error {
				built = true
				return nil
			}})
			var startup *startupError
			if handler != nil || !errors.As(err, &startup) || startup.Reason != reason || built {
				t.Fatalf("handler=%v err=%v built=%t", handler, err, built)
			}
		})
	}
}
