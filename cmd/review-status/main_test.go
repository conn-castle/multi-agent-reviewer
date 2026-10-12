package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/lambda/messages"
	"github.com/aws/aws-lambda-go/lambdacontext"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	sfntypes "github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"github.com/conn-castle/multi-agent-reviewer/internal/launchreconcile"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewstatus"
)

const testBucket = "test-artifacts"

// captureLogs installs the production slog JSON handler into a buffer.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(logctx.NewJSONLogger(&logs))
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
		handler, err := newHandler("reconcile-launch", env(nil), awsClients{})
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
		handler, err := newHandler("admission", env(githubEnv), awsClients{})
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
			handler, err := newHandler(mode, env(githubEnv), awsClients{})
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

func TestExtractionHandlerAcceptsOnlyBranchBookkeeping(t *testing.T) {
	logs := captureLogs(t)
	objects := &objectStub{}
	handler, err := newHandler("extraction", env(map[string]string{
		"MAR_BUCKET": testBucket, "MAR_EXECUTION_PREFIX": githubEnv["MAR_EXECUTION_PREFIX"],
	}), awsClients{S3: objects})
	if err != nil {
		t.Fatal(err)
	}
	report := handler.(func(context.Context, reviewstatus.Event) (reviewstatus.Result, error))
	arn := githubEnv["MAR_EXECUTION_PREFIX"] + "run"
	branch := &reviewstatus.ExtractionReport{ReviewerID: "codex", Provider: "codex", ProviderAttemptID: "codexattempt0001",
		TaskFailure: &reviewstatus.TaskFailure{Error: "States.TaskFailed", Cause: "invalid cause"},
		RetryProbe:  &reviewstatus.ExtractionRetryProbe{ClusterARN: "cluster", TaskDefinitionARN: "task", Image: "image"}}
	detail := reviewstatus.Event{ExecutionARN: arn, Extraction: branch}
	detail.Detail.ExecutionARN = "PRIVATE_DETAIL_ARN"
	events := []reviewstatus.Event{
		{ExecutionARN: arn},
		{ExecutionARN: arn, Extraction: branch, Failed: true},
		{ExecutionARN: arn, Extraction: branch, ProviderBranch: &reviewstatus.BranchIdentity{}},
		{ExecutionARN: arn, Extraction: branch, CheckAction: &reviewstatus.CheckActionRequest{}},
		{ExecutionARN: arn, Extraction: branch, Join: &reviewstatus.JoinObservation{}},
		{ExecutionARN: arn, Extraction: branch, WorkflowFailure: &reviewstatus.WorkflowFailure{}},
		{ExecutionARN: arn, Extraction: branch, FixtureJoin: true},
		detail,
	}
	normalization := &reviewstatus.NormalizationRetryProbe{TaskFailure: branch.TaskFailure, Task: *branch.RetryProbe}
	for _, event := range events[1:] {
		event.Extraction = nil
		event.Normalization = normalization
		events = append(events, event)
	}
	events = append(events, reviewstatus.Event{ExecutionARN: arn, Extraction: branch, Normalization: normalization})
	for _, event := range events {
		ctx := lambdacontext.NewContext(context.Background(), &lambdacontext.LambdaContext{AwsRequestID: "extraction-rejection-request"})
		if _, err := report(ctx, event); invokeError(t, err).Type != "ReportFailed.invalid_request" {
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
	probeHandler, err := newHandler("extraction", env(map[string]string{
		"MAR_BUCKET": testBucket, "MAR_EXECUTION_PREFIX": githubEnv["MAR_EXECUTION_PREFIX"],
	}), awsClients{S3: objects, SFN: executionStub{input: reportInput(t)}})
	if err != nil {
		t.Fatal(err)
	}
	result, err := probeHandler.(func(context.Context, reviewstatus.Event) (reviewstatus.Result, error))(context.Background(), reviewstatus.Event{ExecutionARN: arn, Extraction: branch})
	if err != nil || result.ExtractionRetry == nil || *result.ExtractionRetry || result.Branch != nil {
		t.Fatalf("retry probe result = %+v, %v", result, err)
	}
	result, err = probeHandler.(func(context.Context, reviewstatus.Event) (reviewstatus.Result, error))(context.Background(), reviewstatus.Event{ExecutionARN: arn, Normalization: normalization})
	if err != nil || result.NormalizationRetry == nil || *result.NormalizationRetry || result.Branch != nil {
		t.Fatalf("normalization probe = %+v, %v", result, err)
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
				handler, err := newHandler(mode, env(values), awsClients{})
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
	bodies  map[string][]byte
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
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(s.bodies[aws.ToString(in.Key)]))}, nil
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

type apiError struct {
	code   string
	status int
}

func (e apiError) Error() string                 { return "PRIVATE_SDK_TEXT" }
func (e apiError) ErrorCode() string             { return e.code }
func (e apiError) ErrorMessage() string          { return "PRIVATE_SDK_TEXT" }
func (e apiError) ErrorFault() smithy.ErrorFault { return smithy.FaultClient }
func (e apiError) HTTPStatusCode() int           { return e.status }

// Under the prefix-conditioned ListBucket grant an absent key's GetObject is
// 403, so only the exact-key listing may report absence.
func TestStatusReaderProvesAbsenceByExactListing(t *testing.T) {
	const key = "runs/testrun000000001/preparation.json"
	captureLogs(t)
	t.Run("absent", func(t *testing.T) {
		stub := &objectStub{listed: []string{key + ".bak"}, getErr: apiError{"AccessDenied", 403}}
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
		stub := &objectStub{listErr: apiError{"AccessDenied", 403}}
		body, err := statusReader(stub, testBucket)(context.Background(), key)
		d, ok := artifacts.ServiceDetails(err)
		if body != nil || !ok || d.Operation != "ListObjectsV2" || d.Code != "AccessDenied" || d.HTTPStatus != 403 || stub.gets != 0 {
			t.Fatalf("denied listing: body=%q err=%v", body, err)
		}
	})
	t.Run("listed object read failure is a failure", func(t *testing.T) {
		stub := &objectStub{listed: []string{key}, getErr: apiError{"NoSuchKey", 404}}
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
		if body != nil || reviewer.FailureMessage(err) != "reporting artifact "+key+" exceeds the status read limit" {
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
	for _, tc := range []struct {
		name, typ, message string
		report             func(context.Context, reviewstatus.Event) (reviewstatus.Result, error)
	}{
		{"out-of-prefix execution", "ReportFailed.invalid_request", "reviewer report: invalid_request: reporting execution is outside the configured workflow",
			reviewstatus.Reporter{ExecutionPrefix: githubEnv["MAR_EXECUTION_PREFIX"]}.ReportResult},
		{"unauthored failure", "ReportFailed.unclassified", "execution failed; inspect correlated stage diagnostics",
			func(context.Context, reviewstatus.Event) (reviewstatus.Result, error) {
				return reviewstatus.Result{}, fmt.Errorf("record reviewed commit: %w", errors.New("PRIVATE_SDK_TEXT"))
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLogs(t)
			_, err := reportHandler{report: tc.report}.handle(context.Background(), event)
			lambdaErr := invokeError(t, err)
			if lambdaErr.Type != tc.typ || lambdaErr.Message != tc.message || strings.Contains(err.Error(), "PRIVATE_SDK_TEXT") || strings.Contains(logs.String(), "PRIVATE_SDK_TEXT") {
				t.Fatalf("err = %#v", lambdaErr)
			}
		})
	}
}

func TestReportFailureLogCarriesScreenedGitHubFields(t *testing.T) {
	logs := captureLogs(t)
	err := githubcli.HTTPFailure("POST", "repos/acme/widget/check-runs", 503,
		map[string][]string{"X-Github-Request-Id": {"request-123"}}, []byte(`{"message":"PRIVATE_GITHUB_TEXT"}`), nil)
	event := reviewstatus.Event{ExecutionARN: githubEnv["MAR_EXECUTION_PREFIX"] + "run"}
	logUpdateFailure(context.Background(), event, reviewstatus.Result{RunID: "testrun000000001"}, err)
	got := records(t, logs, "review_status_update_failed")
	if len(got) != 1 || got[0]["classification"] != "github" || got[0]["github_operation"] != "POST" ||
		got[0]["github_endpoint"] != "repos/acme/widget/check-runs" || got[0]["github_status"] != float64(503) ||
		got[0]["github_request_id"] != "request-123" || strings.Contains(logs.String(), "PRIVATE_GITHUB_TEXT") {
		t.Fatalf("GitHub failure record=%v", got)
	}
}

// Storage failures remain final ERROR records joined to the invocation.
func TestReportServiceFailuresAreFinal(t *testing.T) {
	const key = "runs/testrun000000001/preparation.json"
	logs := captureLogs(t)
	stub := &objectStub{listed: []string{key}, getErr: apiError{"SlowDown", 503}}
	event := reviewstatus.Event{ExecutionARN: githubEnv["MAR_EXECUTION_PREFIX"] + "run"}
	ctx := lambdacontext.NewContext(context.Background(), &lambdacontext.LambdaContext{AwsRequestID: "report-request-2"})
	reporter := reviewstatus.Reporter{SFN: executionStub{input: reportInput(t)}, ExecutionPrefix: githubEnv["MAR_EXECUTION_PREFIX"], Bucket: testBucket, Read: statusReader(stub, testBucket)}
	r := reportHandler{report: reporter.ReportResult}
	if _, err := r.handle(ctx, event); err == nil {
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
		if record["lambda_request_id"] != "report-request-2" || record["execution_arn"] != event.ExecutionARN || record["operation"] != "GetObject" {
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
	input, err := json.Marshal(cloudstage.PrepareRequest{RunID: "testrun000000001", Repository: "acme/widget", PullNumber: 7, Bucket: testBucket, NormalizationAttemptID: "testnorm00000001",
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
		handler, err := newHandler("", env(values), awsClients{S3: &objectStub{bodies: map[string][]byte{}}, SFN: executionStub{input: string(input)}, SSM: parameters})
		if err != nil {
			t.Fatal(err)
		}
		report := handler.(func(context.Context, reviewstatus.Event) (reviewstatus.Result, error))
		_, err = report(reporting, reviewstatus.Event{ExecutionARN: githubEnv["MAR_EXECUTION_PREFIX"] + "run", Failed: true})
		if err == nil || parameters.calls == 0 {
			t.Fatalf("reporter did not reach the private key: calls=%d err=%v", parameters.calls, err)
		}
		failed := records(t, logs, "review_status_update_failed")
		service, _ := failed[0]["service"].(map[string]any)
		if failed[0]["failure"] != "reporting GitHub App private key could not be read; check SSM permissions" || service["service"] != "SSM" || service["operation"] != "GetParameter" || service["code"] != "AccessDeniedException" {
			t.Fatalf("private key failure lost its diagnosis: %v", failed[0])
		}
		if strings.Contains(logs.String(), "PRIVATE_SDK_TEXT") || strings.Contains(err.Error(), "PRIVATE_SDK_TEXT") {
			t.Fatalf("SDK text leaked: %s", logs)
		}
	})
	t.Run("admission", func(t *testing.T) {
		logs := captureLogs(t)
		handler, err := newHandler("admission", env(values), awsClients{S3: &objectStub{}, SSM: &parameterStub{err: denied}})
		if err != nil {
			t.Fatal(err)
		}
		admit := handler.(func(context.Context, json.RawMessage) (cloudstage.AdmissionResult, error))
		_, err = admit(ctx, input)
		var response messages.InvokeResponse_Error
		if !errors.As(err, &response) || response.Type != "AdmissionFailed.mint_github_token_failed" || response.Message != "admission GitHub App private key could not be read; check SSM permissions" {
			t.Fatalf("admission error = %v", err)
		}
		failures := records(t, logs, "service_failure")
		if len(failures) != 1 || failures[0]["service"] != "SSM" || failures[0]["error_code"] != "AccessDeniedException" || failures[0]["lambda_request_id"] != "request-ssm" {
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
	input, err := json.Marshal(cloudstage.PrepareRequest{RunID: "testrun000000001", Repository: "acme/widget", PullNumber: 7, Bucket: testBucket, NormalizationAttemptID: "testnorm00000001",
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
			return reviewstatus.Result{RunID: "testrun000000001"}, &reviewer.Error{Classification: reviewer.ArtifactTransfer, Phase: "evidence", Message: "extraction record could not be read from storage"}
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

// A report with several failures names one primary failure: the Lambda error
// type and message, and the final record's classification and failure, all
// describe it, and the other failures are listed by their MAR-authored text.
func TestJoinedReportFailureNamesOnePrimaryFailure(t *testing.T) {
	const key = "runs/testrun000000001/preparation.json"
	logs := captureLogs(t)
	// The status read is oversized (primary); retaining the join evidence
	// fails afterwards as a transfer failure (secondary).
	stub := &objectStub{listed: []string{key}, bodies: map[string][]byte{key: bytes.Repeat([]byte("a"), maxStatusRead+1)}}
	handler, err := newHandler("", env(githubEnv), awsClients{S3: stub, SFN: executionStub{input: reportInput(t)}})
	if err != nil {
		t.Fatal(err)
	}
	report := handler.(func(context.Context, reviewstatus.Event) (reviewstatus.Result, error))
	_, err = report(context.Background(), reviewstatus.Event{ExecutionARN: githubEnv["MAR_EXECUTION_PREFIX"] + "run", Join: &reviewstatus.JoinObservation{Decision: "passed"}})
	const primary = "reviewer evidence: invalid_output: reporting artifact runs/testrun000000001/preparation.json exceeds the status read limit"
	if lambdaErr := invokeError(t, err); lambdaErr.Type != "ReportFailed.invalid_output" || lambdaErr.Message != primary {
		t.Fatalf("err = %#v", lambdaErr)
	}
	got := records(t, logs, "review_status_update_failed")
	if len(got) != 1 || got[0]["classification"] != "invalid_output" || got[0]["failure"] != primary {
		t.Fatalf("records = %v", got)
	}
	if completed := records(t, logs, "review_report_completed"); len(completed) != 1 || completed[0]["failure"] != primary {
		t.Fatalf("completion records = %v", completed)
	}
	secondary, _ := got[0]["secondary_failures"].([]any)
	found := false
	for _, message := range secondary {
		found = found || message == "reviewer evidence: artifact_transfer_failed: join evidence could not be retained"
	}
	if !found {
		t.Fatalf("secondary failures = %v", got[0]["secondary_failures"])
	}
}

func TestOriginalStageBudgetCannotResetAcrossInvocations(t *testing.T) {
	captureLogs(t)
	entered := time.Now().Add(-20 * time.Second).UTC()
	event := reviewstatus.Event{StageStartedAt: entered.Format(time.RFC3339Nano)}
	want := entered.Add(90*time.Second - reportReserve)
	for _, invocation := range []time.Duration{80 * time.Second, 90 * time.Second} {
		ctx, cancel := context.WithTimeout(context.Background(), invocation)
		calls := 0
		r := reportHandler{report: func(work context.Context, _ reviewstatus.Event) (reviewstatus.Result, error) {
			calls++
			deadline, _ := work.Deadline()
			if !deadline.Equal(want) {
				t.Errorf("retry deadline = %v, want original %v", deadline, want)
			}
			return reviewstatus.Result{}, nil
		}}
		_, err := r.handle(ctx, event)
		cancel()
		if err != nil || calls != 1 {
			t.Fatalf("calls=%d error=%v", calls, err)
		}
	}
}

func TestHandlersRejectExhaustedOrInvalidStageBeforeDependencies(t *testing.T) {
	captureLogs(t)
	for _, mode := range []string{"", "extraction", "admission", "reconcile-launch"} {
		for _, tc := range []struct{ started, want string }{
			{time.Now().Add(-2 * time.Minute).Format(time.RFC3339Nano), "StageBudget.timed_out"},
			{"invalid", "StageBudget.invalid_request"},
		} {
			started := tc.started
			h, err := newHandler(mode, env(githubEnv), awsClients{})
			if err != nil {
				t.Fatal(err)
			}
			if raw, ok := h.(func(context.Context, json.RawMessage) (cloudstage.AdmissionResult, error)); ok {
				_, err = raw(context.Background(), json.RawMessage(fmt.Sprintf(`{"stage_started_at":%q}`, started)))
			} else if raw, ok := h.(func(context.Context, json.RawMessage) (launchreconcile.Result, error)); ok {
				_, err = raw(context.Background(), json.RawMessage(fmt.Sprintf(`{"stage_started_at":%q}`, started)))
			} else {
				e := reviewstatus.Event{StageStartedAt: started}
				if mode == "extraction" {
					e.Extraction = &reviewstatus.ExtractionReport{}
				}
				_, err = h.(func(context.Context, reviewstatus.Event) (reviewstatus.Result, error))(context.Background(), e)
			}

			if got := invokeError(t, err).Type; got != tc.want {
				t.Fatalf("%s %s: error=%s want %s", mode, started, got, tc.want)
			}
		}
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

func TestReportExpiredReserveNamesOnlyItsEffectiveBound(t *testing.T) {
	for _, global := range []bool{false, true} {
		t.Run(fmt.Sprintf("execution=%t", global), func(t *testing.T) {
			captureLogs(t)
			event := reviewstatus.Event{StageStartedAt: time.Now().Add(-time.Second).Format(time.RFC3339Nano)}
			if global {
				event.ExecutionDeadline = time.Now().Add(reportReserve + 50*time.Millisecond).Format(time.RFC3339Nano)
			} else {
				event.StageStartedAt = time.Now().Add(-90*time.Second + reportReserve + 50*time.Millisecond).Format(time.RFC3339Nano)
				event.ExecutionDeadline = time.Now().Add(time.Minute).Format(time.RFC3339Nano)
			}
			h := reportHandler{report: func(ctx context.Context, _ reviewstatus.Event) (reviewstatus.Result, error) {
				<-ctx.Done()
				return reviewstatus.Result{}, context.Cause(ctx)
			}}
			_, err := h.handle(context.Background(), event)
			want := "ReportFailed.timed_out"
			if global {
				want = cloudstage.ExecutionDeadlineFailure
			}
			if got := invokeError(t, err).Type; got != want {
				t.Fatalf("error=%s want %s", got, want)
			}
		})
	}
}

func TestReportEarlyBudgetFailuresAreLogged(t *testing.T) {
	for _, tc := range []struct {
		name  string
		event reviewstatus.Event
		phase string
	}{
		{"stage expired", reviewstatus.Event{StageStartedAt: time.Now().Add(-2 * time.Minute).Format(time.RFC3339Nano)}, "stage_budget"},
		{"hour expired", reviewstatus.Event{ExecutionDeadline: time.Now().Add(-time.Second).Format(time.RFC3339Nano)}, "execution_deadline"},
		{"reserve expired", reviewstatus.Event{ExecutionDeadline: time.Now().Add(time.Second).Format(time.RFC3339Nano)}, "execution_deadline"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLogs(t)
			h := reportHandler{report: func(context.Context, reviewstatus.Event) (reviewstatus.Result, error) {
				t.Fatal("expired work reached a dependency")
				return reviewstatus.Result{}, nil
			}}
			_, err := h.handle(context.Background(), tc.event)
			got := records(t, logs, "review_status_update_failed")
			if err == nil || len(got) != 1 || got[0]["level"] != "ERROR" ||
				got[0]["classification"] != "timed_out" || got[0]["phase"] != tc.phase {
				t.Fatalf("error=%v logs=%v", err, got)
			}
		})
	}
}

func TestRawHandlerMetadataErrorsNameTheirOperation(t *testing.T) {
	for _, mode := range []string{"admission", "reconcile-launch"} {
		for _, value := range []string{`17`, `"invalid"`} {
			h, err := newHandler(mode, env(githubEnv), awsClients{})
			if err != nil {
				t.Fatal(err)
			}
			raw := json.RawMessage(`{"execution_deadline":` + value + `}`)
			want := "AdmissionFailed.invalid_request"
			if mode == "admission" {
				_, err = h.(func(context.Context, json.RawMessage) (cloudstage.AdmissionResult, error))(context.Background(), raw)
			} else {
				want = "ReconciliationFailed.invalid_request"
				_, err = h.(func(context.Context, json.RawMessage) (launchreconcile.Result, error))(context.Background(), raw)
			}
			if got := invokeError(t, err).Type; got != want {
				t.Fatalf("mode=%s metadata=%s error=%s", mode, value, got)
			}
		}
	}
}

func TestFutureOrchestrationStageStartCannotExtendBudget(t *testing.T) {
	for _, skew := range []time.Duration{time.Millisecond, time.Hour, 24 * time.Hour} {
		before := time.Now()
		ctx, cancel, err := stageContext(context.Background(), before.Add(skew).Format(time.RFC3339Nano), 90*time.Second, "")
		if err != nil {
			t.Fatal(err)
		}
		end, _ := ctx.Deadline()
		cancel()
		if end.After(time.Now().Add(90*time.Second)) || end.Before(before.Add(90*time.Second)) {
			t.Fatalf("skew=%s budget=%s", skew, end)
		}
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
		// Simulate the existing detached evidence/timing tail outliving work.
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

func TestEarlierInvocationTimeoutDoesNotClaimOriginalHour(t *testing.T) {
	captureLogs(t)
	ctx, cancel := context.WithTimeout(context.Background(), reportReserve+50*time.Millisecond)
	defer cancel()
	h := reportHandler{report: func(ctx context.Context, _ reviewstatus.Event) (reviewstatus.Result, error) {
		<-ctx.Done()
		return reviewstatus.Result{}, context.Cause(ctx)
	}}
	_, err := h.handle(ctx, reviewstatus.Event{ExecutionDeadline: time.Now().Add(time.Minute).Format(time.RFC3339Nano)})
	if got := invokeError(t, err).Type; got != "ReportFailed.timed_out" {
		t.Fatalf("earlier invocation timeout=%s", got)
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
		handler, err := newHandler("", env(githubEnv), awsClients{SFN: client})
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

func TestStageCancellationRemainsDistinctFromTimeout(t *testing.T) {
	captureLogs(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	calls := 0
	h := reportHandler{report: func(context.Context, reviewstatus.Event) (reviewstatus.Result, error) {
		calls++
		return reviewstatus.Result{}, nil
	}}
	_, err := h.handle(ctx, reviewstatus.Event{})
	if got := invokeError(t, err).Type; got != "StageBudget.cancelled" || calls != 0 {
		t.Fatalf("calls=%d type=%s", calls, got)
	}
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		h.report = func(context.Context, reviewstatus.Event) (reviewstatus.Result, error) {
			return reviewstatus.Result{}, cause
		}
		_, err := h.handle(context.Background(), reviewstatus.Event{})
		want := "ReportFailed.cancelled"
		if cause == context.DeadlineExceeded {
			want = "ReportFailed.timed_out"
		}
		if got := invokeError(t, err).Type; got != want {
			t.Fatalf("type=%s want %s", got, want)
		}
	}
}

func TestExpiredExecutionRejectsEveryWorkflowLambdaBeforeEffects(t *testing.T) {
	captureLogs(t)
	deadline := time.Now().Add(-time.Minute).Format(time.RFC3339Nano)
	started := time.Now().Add(-time.Second).Format(time.RFC3339Nano) // fresh redrive stage
	for _, mode := range []string{"", "extraction", "admission", "reconcile-launch"} {
		h, err := newHandler(mode, env(githubEnv), awsClients{}) // nil dependencies would panic if used
		if err != nil {
			t.Fatal(err)
		}
		raw := json.RawMessage(fmt.Sprintf(`{"execution_deadline":%q,"stage_started_at":%q}`, deadline, started))
		switch handler := h.(type) {
		case func(context.Context, json.RawMessage) (cloudstage.AdmissionResult, error):
			_, err = handler(context.Background(), raw)
		case func(context.Context, json.RawMessage) (launchreconcile.Result, error):
			_, err = handler(context.Background(), raw)
		case func(context.Context, reviewstatus.Event) (reviewstatus.Result, error):
			e := reviewstatus.Event{ExecutionDeadline: deadline, StageStartedAt: started}
			if mode == "extraction" {
				e.Extraction = &reviewstatus.ExtractionReport{}
			}
			_, err = handler(context.Background(), e)
		}
		if got := invokeError(t, err).Type; got != cloudstage.ExecutionDeadlineFailure {
			t.Fatalf("mode=%s error=%s", mode, got)
		}
	}
}

func TestHandlersRejectInvalidExecutionDeadlineBeforeEffects(t *testing.T) {
	captureLogs(t)
	for _, mode := range []string{"", "extraction", "admission", "reconcile-launch"} {
		for _, value := range []string{
			time.Now().Add(time.Hour + 6*time.Second).Format(time.RFC3339Nano),
			"3000-01-01T00:00:00Z",
			"invalid",
		} {
			h, err := newHandler(mode, env(githubEnv), awsClients{}) // dependencies must never be reached
			if err != nil {
				t.Fatal(err)
			}
			raw := json.RawMessage(fmt.Sprintf(`{"execution_deadline":%q}`, value))
			want := "ReportFailed.invalid_request"
			switch handler := h.(type) {
			case func(context.Context, json.RawMessage) (cloudstage.AdmissionResult, error):
				want = "AdmissionFailed.invalid_request"
				_, err = handler(context.Background(), raw)
			case func(context.Context, json.RawMessage) (launchreconcile.Result, error):
				want = "ReconciliationFailed.invalid_request"
				_, err = handler(context.Background(), raw)
			case func(context.Context, reviewstatus.Event) (reviewstatus.Result, error):
				event := reviewstatus.Event{ExecutionDeadline: value}
				if mode == "extraction" {
					event.Extraction = &reviewstatus.ExtractionReport{}
				}
				_, err = handler(context.Background(), event)
			}
			if got := invokeError(t, err).Type; got != want {
				t.Fatalf("mode=%s deadline=%s error=%s want=%s", mode, value, got, want)
			}
		}
	}
}

func TestReportingAcceptsBoundarySkewWithoutExtraBudget(t *testing.T) {
	captureLogs(t)
	before := time.Now()
	original := before.Add(time.Hour + 5*time.Second)
	calls := 0
	h := reportHandler{report: func(ctx context.Context, _ reviewstatus.Event) (reviewstatus.Result, error) {
		calls++
		end, _ := ctx.Deadline()
		captured, ok := cloudstage.ExecutionBound(ctx)
		if !ok || !captured.Equal(original) || end.After(time.Now().Add(90*time.Second-reportReserve)) {
			t.Fatalf("original=%s captured=%s work=%s", original, captured, end)
		}
		return reviewstatus.Result{}, nil
	}}
	_, err := h.handle(context.Background(), reviewstatus.Event{ExecutionDeadline: original.Format(time.RFC3339Nano)})
	if err != nil || calls != 1 {
		t.Fatalf("boundary skew: calls=%d error=%v", calls, err)
	}
}

func TestInvocationBudgetUsesEarlierOriginalStageOrExecutionDeadline(t *testing.T) {
	captureLogs(t)
	entered := time.Now().Add(-20 * time.Second).UTC()
	for _, remaining := range []time.Duration{30 * time.Second, 80 * time.Second} {
		executionEnd := time.Now().Add(remaining).UTC()
		want := entered.Add(90 * time.Second)
		if executionEnd.Before(want) {
			want = executionEnd
		}
		want = want.Add(-reportReserve)
		for retry := 0; retry < 3; retry++ {
			calls := 0
			h := reportHandler{report: func(ctx context.Context, _ reviewstatus.Event) (reviewstatus.Result, error) {
				calls++
				if got, _ := ctx.Deadline(); !got.Equal(want) {
					t.Errorf("attempt=%d deadline=%s want %s", retry, got, want)
				}
				return reviewstatus.Result{}, nil
			}}
			_, err := h.handle(context.Background(), reviewstatus.Event{StageStartedAt: entered.Format(time.RFC3339Nano), ExecutionDeadline: executionEnd.Format(time.RFC3339Nano)})
			if err != nil || calls != 1 {
				t.Fatalf("calls=%d error=%v", calls, err)
			}
		}
	}
	// Terminal events deliberately omit workflow budget metadata: an ended
	// execution can still receive its truthful Check update afterward.
	calls := 0
	h := reportHandler{report: func(context.Context, reviewstatus.Event) (reviewstatus.Result, error) {
		calls++
		return reviewstatus.Result{}, nil
	}}
	if _, err := h.handle(context.Background(), reviewstatus.Event{}); err != nil || calls != 1 {
		t.Fatalf("terminal calls=%d error=%v", calls, err)
	}
}

func TestProactiveOriginalExecutionTimeoutIsTypedAndDoesNoWork(t *testing.T) {
	calls := 0
	h := reportHandler{report: func(context.Context, reviewstatus.Event) (reviewstatus.Result, error) {
		calls++
		return reviewstatus.Result{}, nil
	}}
	// Preserve the existing reporter's five-second reserve, without a new
	// global reserve. A redrive cannot turn this no-work timeout into success.
	_, err := h.handle(context.Background(), reviewstatus.Event{StageStartedAt: time.Now().Add(-time.Second).Format(time.RFC3339Nano), ExecutionDeadline: time.Now().Add(time.Second).Format(time.RFC3339Nano)})
	if got := invokeError(t, err).Type; got != cloudstage.ExecutionDeadlineFailure || calls != 0 {
		t.Fatalf("calls=%d type=%s", calls, got)
	}
}
