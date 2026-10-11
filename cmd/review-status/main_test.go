package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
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
			if len(failed) != 1 || failed[0]["level"] != "ERROR" || failed[0]["will_retry"] != false || failed[0]["retry_skipped"] != "not_transient" {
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

func TestRetryingReporterLogsEachFailedAttempt(t *testing.T) {
	classified := &reviewer.Error{Classification: reviewer.ArtifactTransfer, Phase: "evidence", Message: "extraction record could not be read from storage", Cause: errors.New("PRIVATE_CAUSE")}
	event := reviewstatus.Event{ExecutionARN: "arn:aws:states:us-east-1:123456789012:execution:review:run"}
	event.Detail.ExecutionARN = "arn:aws:states:us-east-1:123456789012:execution:review:detail"
	ctx := lambdacontext.NewContext(context.Background(), &lambdacontext.LambdaContext{AwsRequestID: "report-request"})
	reporter := func(failures int, err error) (retryingReporter, *[]int) {
		calls, delays := 0, []int{}
		return retryingReporter{
			report: func(context.Context, reviewstatus.Event) (reviewstatus.Result, error) {
				calls++
				if calls <= failures {
					return reviewstatus.Result{RunID: "testrun000000001", Status: "unknown"}, err
				}
				return reviewstatus.Result{RunID: "testrun000000001", Status: "completed"}, nil
			},
			backoff: func(attempt int) time.Duration { delays = append(delays, attempt); return 0 },
		}, &delays
	}
	t.Run("recovers after retries", func(t *testing.T) {
		logs := captureLogs(t)
		r, delays := reporter(2, classified)
		result, err := r.handle(ctx, event)
		if err != nil || result.Status != "completed" || len(*delays) != 2 || (*delays)[0] != 1 || (*delays)[1] != 2 {
			t.Fatalf("result=%+v err=%v delays=%v", result, err, *delays)
		}
		got := records(t, logs, "review_status_update_failed")
		if len(got) != 2 {
			t.Fatalf("records = %v", got)
		}
		for i, record := range got {
			want := map[string]any{"level": "WARN", "attempt": float64(i + 1), "max_attempts": float64(reportAttempts), "will_retry": true, "reason": "report_failed",
				"classification": "artifact_transfer_failed", "phase": "evidence", "failure": "reviewer evidence: artifact_transfer_failed: extraction record could not be read from storage", "run_id": "testrun000000001",
				"execution_arn": event.ExecutionARN, "event_execution_arn": event.Detail.ExecutionARN, "lambda_request_id": "report-request"}
			for key, value := range want {
				if record[key] != value {
					t.Fatalf("%s=%v want %v in %v", key, record[key], value, record)
				}
			}
		}
		if strings.Contains(logs.String(), "PRIVATE_CAUSE") {
			t.Fatalf("raw cause leaked: %s", logs)
		}
	})
	t.Run("final failure is an error", func(t *testing.T) {
		logs := captureLogs(t)
		storage := artifacts.ServiceFailure(ctx, "StepFunctions", "DescribeExecution", event.ExecutionARN, &smithy.GenericAPIError{Code: "ThrottlingException", Message: "PRIVATE_CAUSE"})
		r, _ := reporter(reportAttempts, storage)
		_, err := r.handle(ctx, event)
		const message = "StepFunctions DescribeExecution arn:aws:states:us-east-1:123456789012:execution:review:run failed: code=ThrottlingException http_status=0 request_id=unavailable transport=service cause_types=*smithy.GenericAPIError"
		if lambdaErr := invokeError(t, err); lambdaErr.Type != "ReportFailed.service" || lambdaErr.Message != message || strings.Contains(err.Error(), "PRIVATE_CAUSE") {
			t.Fatalf("final error = %#v", err)
		}
		got := records(t, logs, "review_status_update_failed")
		if len(got) != reportAttempts || got[1]["level"] != "WARN" {
			t.Fatalf("records = %v", got)
		}
		final := got[reportAttempts-1]
		service, _ := final["service"].(map[string]any)
		if final["level"] != "ERROR" || final["will_retry"] != false || final["retry_skipped"] != "attempts_exhausted" || final["classification"] != "service" || service["code"] != "ThrottlingException" || service["operation"] != "DescribeExecution" {
			t.Fatalf("final record = %v", final)
		}
		if strings.Contains(logs.String(), "PRIVATE_CAUSE") {
			t.Fatalf("raw cause leaked: %s", logs)
		}
	})
	// Invalid requests or evidence, a run without a matching admission, an
	// unclassified failure and a GitHub rejection end the same way again, so
	// they are not retried; a GitHub transport failure or 5xx is.
	for _, tc := range []struct {
		name  string
		err   error
		calls int
	}{
		{"invalid request", &reviewer.Error{Classification: reviewer.InvalidRequest, Phase: "report", Message: "review execution input is invalid"}, 1},
		{"no matching admission", &reviewer.Error{Classification: reviewer.InvalidRequest, Phase: "checkpoint", Message: "reviewed commit checkpoint has no matching accepted admission for this run"}, 1},
		{"invalid evidence", &reviewer.Error{Classification: reviewer.InvalidOutput, Phase: "evidence", Message: "provider attempt could not be verified: native source is missing"}, 1},
		{"unclassified", errors.New("PRIVATE_CAUSE"), 1},
		{"GitHub rejection", githubcli.HTTPFailure("PATCH", "/repos/acme/widget/check-runs/1", 422, nil, nil, nil), 1},
		{"GitHub 502", githubcli.HTTPFailure("PATCH", "/repos/acme/widget/check-runs/1", 502, nil, nil, nil), reportAttempts},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLogs(t)
			r, _ := reporter(reportAttempts, tc.err)
			calls := 0
			report := r.report
			r.report = func(ctx context.Context, e reviewstatus.Event) (reviewstatus.Result, error) {
				calls++
				return report(ctx, e)
			}
			if _, err := r.handle(ctx, event); err == nil || calls != tc.calls {
				t.Fatalf("calls=%d want %d err=%v", calls, tc.calls, err)
			}
			got := records(t, logs, "review_status_update_failed")
			want := map[bool]string{true: "not_transient", false: "attempts_exhausted"}[tc.calls == 1]
			if final := got[len(got)-1]; len(got) != tc.calls || final["level"] != "ERROR" || final["retry_skipped"] != want {
				t.Fatalf("records = %v", got)
			}
		})
	}
	t.Run("deadline during backoff", func(t *testing.T) {
		logs := captureLogs(t)
		cancelled, cancel := context.WithCancel(ctx)
		defer cancel()
		r := retryingReporter{
			report: func(context.Context, reviewstatus.Event) (reviewstatus.Result, error) {
				// The invocation ends while the retry waits.
				time.AfterFunc(10*time.Millisecond, cancel)
				return reviewstatus.Result{}, classified
			},
			backoff: func(int) time.Duration { return time.Hour },
		}
		_, err := r.handle(cancelled, event)
		if lambdaErr := invokeError(t, err); lambdaErr.Type != "ReportFailed.timed_out" || lambdaErr.Message != "reviewer report: timed_out: GitHub reporting deadline exceeded during retry backoff" {
			t.Fatalf("err = %#v", err)
		}
		got := records(t, logs, "review_status_update_failed")
		if len(got) != 2 || got[0]["level"] != "WARN" || got[1]["level"] != "ERROR" || got[1]["reason"] != "deadline_exceeded" || got[1]["will_retry"] != false || got[1]["classification"] != "timed_out" {
			t.Fatalf("records = %v", got)
		}
	})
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

func TestReportBackoffIsLinear(t *testing.T) {
	if reportBackoff(1) != time.Second || reportBackoff(2) != 2*time.Second {
		t.Fatalf("backoff = %v, %v", reportBackoff(1), reportBackoff(2))
	}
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
			_, err := retryingReporter{report: tc.report, backoff: func(int) time.Duration { return 0 }}.handle(context.Background(), event)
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
	logUpdateFailure(context.Background(), event, reviewstatus.Result{RunID: "testrun000000001"}, 1, false, "report_failed", "not_transient", err)
	got := records(t, logs, "review_status_update_failed")
	if len(got) != 1 || got[0]["classification"] != "github" || got[0]["github_operation"] != "POST" ||
		got[0]["github_endpoint"] != "repos/acme/widget/check-runs" || got[0]["github_status"] != float64(503) ||
		got[0]["github_request_id"] != "request-123" || strings.Contains(logs.String(), "PRIVATE_GITHUB_TEXT") {
		t.Fatalf("GitHub failure record=%v", got)
	}
}

// Storage failures on attempts this invocation retries are expected (WARN);
// the final attempt's stays ERROR. Every record joins the invocation.
func TestRetriedAttemptServiceFailuresAreExpected(t *testing.T) {
	const key = "runs/testrun000000001/preparation.json"
	logs := captureLogs(t)
	stub := &objectStub{listed: []string{key}, getErr: apiError{"SlowDown", 503}}
	event := reviewstatus.Event{ExecutionARN: githubEnv["MAR_EXECUTION_PREFIX"] + "run"}
	ctx := lambdacontext.NewContext(context.Background(), &lambdacontext.LambdaContext{AwsRequestID: "report-request-2"})
	reporter := reviewstatus.Reporter{SFN: executionStub{input: reportInput(t)}, ExecutionPrefix: githubEnv["MAR_EXECUTION_PREFIX"], Bucket: testBucket, Read: statusReader(stub, testBucket)}
	r := retryingReporter{backoff: func(int) time.Duration { return 0 }, report: reporter.ReportResult}
	if _, err := r.handle(ctx, event); err == nil {
		t.Fatal("storage failure succeeded")
	}
	got := records(t, logs, "service_failure")
	if len(got) != reportAttempts {
		t.Fatalf("service_failure records = %v", got)
	}
	for i, record := range got {
		final := i == reportAttempts-1
		if want := map[bool]string{true: "ERROR", false: "WARN"}[final]; record["level"] != want || (record["expected_failure"] == true) == final {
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
// work, and does not start a retry that cannot finish before that reserve:
// the final failure is logged and returned as the typed Lambda error while
// the invocation is still alive.
func TestReporterKeepsADeadlineReserve(t *testing.T) {
	logs := captureLogs(t)
	deadline := time.Now().Add(reportReserve + time.Minute)
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	var workDeadline time.Time
	calls := 0
	r := retryingReporter{
		report: func(ctx context.Context, _ reviewstatus.Event) (reviewstatus.Result, error) {
			calls++
			workDeadline, _ = ctx.Deadline()
			return reviewstatus.Result{RunID: "testrun000000001"}, &reviewer.Error{Classification: reviewer.ArtifactTransfer, Phase: "evidence", Message: "extraction record could not be read from storage"}
		},
		// One attempt plus its backoff needs more than the minute left.
		backoff: func(int) time.Duration { return 2 * time.Minute },
	}
	_, err := r.handle(ctx, reviewstatus.Event{ExecutionARN: githubEnv["MAR_EXECUTION_PREFIX"] + "run"})
	if lambdaErr := invokeError(t, err); lambdaErr.Type != "ReportFailed.artifact_transfer_failed" || calls != 1 {
		t.Fatalf("calls=%d err=%#v", calls, lambdaErr)
	}
	if !workDeadline.Equal(deadline.Add(-reportReserve)) {
		t.Fatalf("work deadline = %v, want %v", workDeadline, deadline.Add(-reportReserve))
	}
	got := records(t, logs, "review_status_update_failed")
	if len(got) != 1 || got[0]["level"] != "ERROR" || got[0]["will_retry"] != false || got[0]["retry_skipped"] != "deadline_reserve" {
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
	if len(got) != 1 || got[0]["classification"] != "invalid_output" || got[0]["failure"] != primary || got[0]["retry_skipped"] != "not_transient" {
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

// throttledExecutions fails every DescribeExecution the way a Step Functions
// throttle does.
type throttledExecutions struct{ executionStub }

func (throttledExecutions) DescribeExecution(context.Context, *sfn.DescribeExecutionInput, ...func(*sfn.Options)) (*sfn.DescribeExecutionOutput, error) {
	return nil, &smithy.GenericAPIError{Code: "ThrottlingException", Message: "PRIVATE_SDK_TEXT"}
}

// The extraction-report state reruns ReportFailed.artifact_transfer_failed and
// ReportFailed.service and passes retries_remaining. While reruns remain, the
// final in-process attempt of such a failure is WARN, because a retry still
// follows: its service_failure, review_report_completed, and
// review_status_update_failed records. The last workflow attempt, a request
// without retries_remaining, and a failure class the workflow does not rerun
// stay ERROR.
func TestFinalAttemptLogsWarnWhileTheWorkflowWillRerun(t *testing.T) {
	remaining := func(n int) *int { return &n }
	arn := githubEnv["MAR_EXECUTION_PREFIX"] + "run"
	extraction := &reviewstatus.ExtractionReport{ReviewerID: "codex", Provider: "codex", ProviderAttemptID: "codexattempt0001"}
	for _, tc := range []struct {
		name      string
		remaining *int
		err       error // nil runs the real reporter against a throttled DescribeExecution
		level     string
		errorType string
	}{
		{name: "service throttle with reruns left", remaining: remaining(1), level: "WARN", errorType: "ReportFailed.service"},
		{name: "service throttle on the last workflow attempt", remaining: remaining(0), level: "ERROR", errorType: "ReportFailed.service"},
		{name: "service throttle without retries_remaining", level: "ERROR", errorType: "ReportFailed.service"},
		{name: "artifact transfer with reruns left", remaining: remaining(2), level: "WARN", errorType: "ReportFailed.artifact_transfer_failed",
			err: &reviewer.Error{Classification: reviewer.ArtifactTransfer, Phase: "evidence", Message: "extraction record could not be read from storage"}},
		{name: "deterministic failure with reruns left", remaining: remaining(2), level: "ERROR", errorType: "ReportFailed.invalid_output",
			err: &reviewer.Error{Classification: reviewer.InvalidOutput, Phase: "evidence", Message: "provider attempt could not be verified: native source is missing"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLogs(t)
			reporter := reviewstatus.Reporter{SFN: throttledExecutions{}, ExecutionPrefix: githubEnv["MAR_EXECUTION_PREFIX"], Bucket: testBucket}
			report := reporter.ReportResult
			if tc.err != nil {
				report = func(context.Context, reviewstatus.Event) (reviewstatus.Result, error) {
					return reviewstatus.Result{}, tc.err
				}
			}
			calls := 0
			r := retryingReporter{
				report: func(ctx context.Context, e reviewstatus.Event) (reviewstatus.Result, error) {
					calls++
					return report(ctx, e)
				},
				backoff: func(int) time.Duration { return 0 },
			}
			_, err := r.handle(context.Background(), reviewstatus.Event{ExecutionARN: arn, Extraction: extraction, RetriesRemaining: tc.remaining})
			if lambdaErr := invokeError(t, err); lambdaErr.Type != tc.errorType {
				t.Fatalf("error type = %q, want %q", lambdaErr.Type, tc.errorType)
			}
			got := records(t, logs, "review_status_update_failed")
			if len(got) != calls || calls == 0 {
				t.Fatalf("calls=%d records=%v", calls, got)
			}
			final := got[len(got)-1]
			if final["level"] != tc.level || final["will_retry"] != false || final["workflow_will_retry"] != (tc.level == "WARN") {
				t.Fatalf("final record = %v", final)
			}
			if want, ok := final["retries_remaining"]; (tc.remaining != nil) != ok || ok && want != float64(*tc.remaining) {
				t.Fatalf("retries_remaining = %v in %v", want, final)
			}
			if tc.err != nil {
				return
			}
			// The real reporter's records of the final attempt follow the
			// same rule; earlier attempts are retried in process and are WARN.
			failures := records(t, logs, "service_failure")
			completed := records(t, logs, "review_report_completed")
			if len(failures) != reportAttempts || len(completed) != reportAttempts {
				t.Fatalf("service failures=%v completions=%v", failures, completed)
			}
			for i := range reportAttempts {
				want := "WARN"
				if i == reportAttempts-1 {
					want = tc.level
				}
				if failures[i]["level"] != want || completed[i]["level"] != want || failures[i]["execution_arn"] != arn {
					t.Fatalf("attempt %d: service_failure=%v review_report_completed=%v, want %s", i+1, failures[i], completed[i], want)
				}
			}
			if strings.Contains(logs.String(), "PRIVATE_SDK_TEXT") {
				t.Fatalf("SDK text leaked: %s", logs)
			}
		})
	}
}
