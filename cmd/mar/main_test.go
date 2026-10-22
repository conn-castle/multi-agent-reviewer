package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/deployment"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubonboarding"
	"github.com/conn-castle/multi-agent-reviewer/internal/hosted"
	"github.com/conn-castle/multi-agent-reviewer/internal/install"
	"github.com/conn-castle/multi-agent-reviewer/internal/management"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// captureLogs installs the production logger into a buffer.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(newLogger(&logs))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &logs
}

func logRecords(t *testing.T, logs *bytes.Buffer, msg string) []map[string]any {
	t.Helper()
	var records []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		if line == "" {
			continue
		}
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("non-JSON log line %q", line)
		}
		if record["msg"] == msg {
			records = append(records, record)
		}
	}
	return records
}

func TestHelpVersionAndInputValidation(t *testing.T) {
	for _, args := range [][]string{{}, {"help"}, {"version"}, {"install", "--help"}} {
		var out bytes.Buffer
		if err := run(context.Background(), args, strings.NewReader(""), &out); err != nil || out.Len() == 0 {
			t.Fatalf("%v: %v %q", args, err, out.String())
		}
	}
	for _, args := range [][]string{{"destroy"}, {"install"}, {"verify"}, {"github"}, {"install", "--account", "123456789012", "--region", "us-east-1", "extra"}, {"install", "--token", "secret"}, {"install", "--account", "123456789012", "--region", "us-east-1", "--github-organization", "org"}, {"install", "--account", "123456789012", "--region", "us-east-1", "--github-personal", "user", "--github-organization", "org", "--github-admin", "user"}, {"install", "--account", "123456789012", "--region", "us-east-1", "--github-admin", "user"}} {
		logs := captureLogs(t)
		err := run(context.Background(), args, strings.NewReader(""), &bytes.Buffer{})
		if err == nil {
			t.Fatalf("accepted invalid args %v", args)
		}
		records := logRecords(t, logs, "mar_command_failed")
		if len(records) != 1 || records[0]["level"] != "WARN" || records[0]["reason"] != "invalid_arguments" || records[0]["message"] != err.Error() {
			t.Fatalf("%v: invalid-argument record %v", args, records)
		}
		if strings.Contains(logs.String(), "secret") {
			t.Fatalf("%v: logged an argument value", args)
		}
	}
}

func TestFailureRecordCarriesReasonAndCorrelation(t *testing.T) {
	logs := captureLogs(t)
	stackErr := &install.Error{Reason: "change_set_failed", Message: "update plan failed and was cleared for retry; no update executed (CloudFormation reason printed above)", StackID: "arn:aws:cloudformation:us-east-1:123456789012:stack/MultiAgentReviewer/1", ChangeSet: "mar-abc"}
	logFailure(context.Background(), &invocation{command: "install", account: "123456789012", region: "us-east-1", releaseID: "release"}, stackErr)
	onboardingErr := &githubonboarding.Error{Reason: "github_rejected", Message: "GitHub verification rejected (HTTP 403, read_app, request C0DE:1)", Operation: "read_app", HTTPStatus: 403, GitHubRequestID: "C0DE:1"}
	logFailure(context.Background(), &invocation{command: "github connect"}, onboardingErr)
	awsErr := artifacts.ServiceFailure(context.Background(), "CloudFormation", "DescribeStacks", "MarAssets", &smithy.GenericAPIError{Code: "AccessDenied", Message: "raw service text"})
	logFailure(context.Background(), &invocation{command: "install"}, &install.Error{Reason: "stack_inspect_failed", Message: "inspect stack MarAssets (AccessDenied)", Cause: awsErr})
	lookupErr := &management.GitHubError{Upstream: true, Reason: "github_unavailable", Status: 502, RequestID: "F00D:9", Message: "GitHub is unavailable; retry shortly"}
	logFailure(context.Background(), &invocation{command: "github connect"}, &githubonboarding.Error{Reason: "admin_invalid", Message: "validate initial GitHub administrator: " + lookupErr.Message, Cause: lookupErr})
	registryErr := &install.Error{Reason: "image_copy_failed", Message: "trusted: copy image to ECR: registry HTTP 403; check package access and credentials", ImageTarget: "trusted", Registry: "destination", RegistryOperation: "copy_image", HTTPStatus: 403}
	logFailure(context.Background(), &invocation{command: "install"}, registryErr)
	logFailure(context.Background(), &invocation{command: "github connect"}, &githubonboarding.Error{Reason: "app_settings_mismatch", Message: "stored GitHub App credentials do not match this onboarding request", StateDigest: "0123456789ab"})
	records := logRecords(t, logs, "mar_command_failed")
	if len(records) != 6 {
		t.Fatalf("records: %v", records)
	}
	stack, github, service, lookup, registry, attempt := records[0], records[1], records[2], records[3], records[4], records[5]
	if registry["image_target"] != "trusted" || registry["registry"] != "destination" || registry["registry_operation"] != "copy_image" || registry["http_status"] != float64(403) {
		t.Fatalf("registry record: %v", registry)
	}
	if attempt["reason"] != "app_settings_mismatch" || attempt["state_digest"] != "0123456789ab" {
		t.Fatalf("onboarding attempt record: %v", attempt)
	}
	if stack["level"] != "ERROR" || stack["command"] != "install" || stack["reason"] != "change_set_failed" || stack["message"] != stackErr.Message || stack["account"] != "123456789012" || stack["region"] != "us-east-1" || stack["release_id"] != "release" || stack["stack_id"] != stackErr.StackID || stack["change_set"] != "mar-abc" {
		t.Fatalf("install record: %v", stack)
	}
	if github["reason"] != "github_rejected" || github["github_operation"] != "read_app" || github["http_status"] != float64(403) || github["github_request_id"] != "C0DE:1" {
		t.Fatalf("GitHub record: %v", github)
	}
	if service["error_code"] != "AccessDenied" || service["aws_operation"] != "DescribeStacks" || strings.Contains(logs.String(), "raw service text") {
		t.Fatalf("AWS record: %v", service)
	}
	if lookup["reason"] != "admin_invalid" || lookup["cause_reason"] != "github_unavailable" || lookup["http_status"] != float64(502) || lookup["github_request_id"] != "F00D:9" {
		t.Fatalf("GitHub lookup record: %v", lookup)
	}
}

// fixtureSFN starts one execution and reports it terminal with the given
// status, error name and Cause.
type fixtureSFN struct {
	status       types.ExecutionStatus
	error, cause string
}

func (f *fixtureSFN) ListExecutions(context.Context, *sfn.ListExecutionsInput, ...func(*sfn.Options)) (*sfn.ListExecutionsOutput, error) {
	return &sfn.ListExecutionsOutput{}, nil
}

func (f *fixtureSFN) StartExecution(_ context.Context, in *sfn.StartExecutionInput, _ ...func(*sfn.Options)) (*sfn.StartExecutionOutput, error) {
	return &sfn.StartExecutionOutput{ExecutionArn: aws.String("arn:aws:states:us-east-1:123456789012:execution:Fixture:" + aws.ToString(in.Name))}, nil
}

func (f *fixtureSFN) DescribeExecution(context.Context, *sfn.DescribeExecutionInput, ...func(*sfn.Options)) (*sfn.DescribeExecutionOutput, error) {
	return &sfn.DescribeExecutionOutput{Status: f.status, Error: aws.String(f.error), Cause: aws.String(f.cause)}, nil
}

// fixtureStore holds the objects a fixture execution committed; absent keys
// return an authoritative S3 not-found.
type fixtureStore struct{ objects map[string][]byte }

func (s *fixtureStore) HeadBucket(context.Context, string) error { return nil }
func (s *fixtureStore) PutImmutable(_ context.Context, _, key string, body io.Reader, _ int64, _, _ string) error {
	raw, err := io.ReadAll(body)
	s.objects[key] = raw
	return err
}
func (s *fixtureStore) GetVerified(context.Context, string, string, io.Writer, int64, string) error {
	return errors.New("not used")
}
func (s *fixtureStore) GetExact(_ context.Context, _, key string, dest io.Writer, _ int64) (int64, string, error) {
	raw, ok := s.objects[key]
	if !ok {
		return 0, "", &smithy.GenericAPIError{Code: "NoSuchKey", Message: "missing"}
	}
	_, _ = dest.Write(raw)
	size, sum := artifacts.HashBytes(raw)
	return size, sum, nil
}

const fixtureBucket = "mar-fixture-bucket"

var fixtureOutputs = hosted.Outputs{FixtureStateMachineArn: "arn:aws:states:us-east-1:123456789012:stateMachine:Fixture", Bucket: fixtureBucket}

// commitFixture stores the manifests a correct fixture execution commits: each
// provider's injected outcome and a successful normalization.
func commitFixture(t *testing.T, store *fixtureStore, input hosted.ExecutionInput) {
	t.Helper()
	digest := strings.Repeat("a", 64)
	put := func(key string, value any, decode func([]byte) error) {
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if err = decode(raw); err != nil {
			t.Fatalf("test manifest is invalid: %v", err)
		}
		store.objects[key] = raw
	}
	normalization := &manifests.NormalizationInput{RunManifest: manifests.LinkedObject{Path: "run-manifest.json", SizeBytes: 10, SHA256: digest}, Diff: manifests.LinkedObject{Path: "diff.patch", SizeBytes: 10, SHA256: digest}}
	for _, work := range input.Providers {
		m := manifests.ProviderAttempt{
			SchemaVersion: manifests.ProviderAttemptSchema, RunID: input.RunID, ProviderAttemptID: work.ProviderAttemptID, Provider: work.Provider,
			Input: manifests.InputIdentity{RunManifestPath: "run-manifest.json", RunManifestSHA256: digest, RunManifestSizeBytes: 10},
			Model: "fixture-model", Reasoning: "fixture-reasoning", Outcome: "success", Classification: string(reviewer.Success),
			StartedAt: "2026-09-22T00:00:00Z", CompletedAt: "2026-09-22T00:00:01Z", ElapsedMS: 1000,
		}
		entry := manifests.NormalizationProviderInput{ReviewerID: work.ReviewerID, Provider: work.Provider, ProviderAttemptID: work.ProviderAttemptID, AttemptManifest: manifests.LinkedObject{Path: manifests.ProviderAttemptPath(work.Provider, work.ProviderAttemptID), SizeBytes: 10, SHA256: digest}}
		if work.ProductOutcome == "success" {
			m.NativeOutput = &manifests.RetainedObject{Path: "native-output", SizeBytes: 10, SHA256: digest}
			entry.NativeOutput = &manifests.LinkedObject{Path: manifests.ProviderOutputPath(work.Provider, work.ProviderAttemptID), SizeBytes: 10, SHA256: digest}
			entry.Extraction = &manifests.LinkedObject{Path: manifests.ExtractionAttemptPath(work.ReviewerKey(), input.NormalizationAttemptID), SizeBytes: 10, SHA256: digest}
		} else {
			m.Outcome, m.Classification = "failed", string(reviewer.NativeFailed)
		}
		normalization.Providers = append(normalization.Providers, entry)
		key, err := artifacts.RunKey(input.RunID, manifests.ProviderAttemptPath(work.Provider, work.ProviderAttemptID))
		if err != nil {
			t.Fatal(err)
		}
		put(key, m, func(raw []byte) error { _, err := manifests.DecodeProviderAttempt(raw); return err })
	}
	_, instructionVersion, _ := normalize.InstructionFor(normalize.OpGroup)
	n := manifests.NormalizationAttempt{Agent: "codex",
		SchemaVersion: manifests.NormalizationAttemptSchema, RunID: input.RunID, NormalizationAttemptID: input.NormalizationAttemptID,
		Model: "fixture-model", Reasoning: "fixture-reasoning", Outcome: "success", Classification: string(reviewer.Success),
		StartedAt: "2026-09-22T00:00:00Z", CompletedAt: "2026-09-22T00:00:01Z", ElapsedMS: 1000, Input: normalization,
		Instruction:      &manifests.VersionedObject{Path: "instruction", SizeBytes: 10, SHA256: digest, Version: instructionVersion},
		OutputSchema:     &manifests.VersionedObject{Path: normalize.SchemaObjectName, SizeBytes: 10, SHA256: digest, Version: normalize.SchemaVersion},
		NormalizedOutput: &manifests.RetainedObject{Path: normalize.OutputFileName, SizeBytes: 10, SHA256: digest},
		CallLog:          &manifests.RetainedObject{Path: normalize.CallLogFileName, SizeBytes: 10, SHA256: digest},
		Warnings:         &manifests.RetainedObject{Path: manifests.NormalizationWarningsName, SizeBytes: 10, SHA256: digest},
	}
	key, err := artifacts.NormalizationKey(input.RunID, input.NormalizationAttemptID, "manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	put(key, n, func(raw []byte) error { _, err := manifests.DecodeNormalizationAttempt(raw); return err })
}

// storedInput reads back the execution input Start stored for this run.
func storedInput(t *testing.T, store *fixtureStore) hosted.ExecutionInput {
	t.Helper()
	for key, raw := range store.objects {
		if strings.HasSuffix(key, "/execution-input.json") {
			var input hosted.ExecutionInput
			if err := json.Unmarshal(raw, &input); err != nil {
				t.Fatal(err)
			}
			return input
		}
	}
	t.Fatal("fixture input was not stored")
	return hosted.ExecutionInput{}
}

// committingSFN commits the correct fixture artifacts when the execution
// starts, as the fixture workflow would.
type committingSFN struct {
	fixtureSFN
	t     *testing.T
	store *fixtureStore
}

func (c *committingSFN) StartExecution(ctx context.Context, in *sfn.StartExecutionInput, opts ...func(*sfn.Options)) (*sfn.StartExecutionOutput, error) {
	commitFixture(c.t, c.store, storedInput(c.t, c.store))
	return c.fixtureSFN.StartExecution(ctx, in, opts...)
}

// runningSFN observes the execution still RUNNING; cancel, when set,
// interrupts the local wait as the operator's Ctrl-C would.
type runningSFN struct {
	fixtureSFN
	cancel context.CancelFunc
}

func (r *runningSFN) DescribeExecution(context.Context, *sfn.DescribeExecutionInput, ...func(*sfn.Options)) (*sfn.DescribeExecutionOutput, error) {
	if r.cancel != nil {
		r.cancel()
	}
	return &sfn.DescribeExecutionOutput{Status: types.ExecutionStatusRunning}, nil
}

// undescribableSFN starts the execution but cannot describe it.
type undescribableSFN struct{ fixtureSFN }

func (u *undescribableSFN) DescribeExecution(context.Context, *sfn.DescribeExecutionInput, ...func(*sfn.Options)) (*sfn.DescribeExecutionOutput, error) {
	return nil, &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "raw service text"}
}

func TestVerifyFixtureVerdict(t *testing.T) {
	const secretCause = "task output with secret-token"
	for _, test := range []struct {
		name, reason, message string
		status, errorName     string
		// waitEnd is why the local wait ended before a terminal status;
		// timeout, when set, is the local wait's deadline.
		waitEnd, errorCode string
		timeout            time.Duration
		sfn                func(*fixtureStore, context.CancelFunc) hosted.SFNAPI
	}{
		{name: "verified success", sfn: func(store *fixtureStore, _ context.CancelFunc) hosted.SFNAPI {
			return &committingSFN{fixtureSFN: fixtureSFN{status: types.ExecutionStatusSucceeded}, t: t, store: store}
		}},
		{name: "succeeded without committed artifacts", reason: "fixture_verification_failed", message: "fixture provider manifest is missing", sfn: func(*fixtureStore, context.CancelFunc) hosted.SFNAPI {
			return &fixtureSFN{status: types.ExecutionStatusSucceeded}
		}},
		{name: "unreconciled failure", reason: "fixture_execution_failed", message: "ended FAILED (error provider_reconciliation_failed)", status: "FAILED", errorName: "provider_reconciliation_failed", sfn: func(*fixtureStore, context.CancelFunc) hosted.SFNAPI {
			return &fixtureSFN{status: types.ExecutionStatusFailed, error: "provider_reconciliation_failed", cause: secretCause}
		}},
		{name: "finalizer failure", reason: "fixture_execution_failed", message: "ended FAILED (error finalizer_failed)", status: "FAILED", errorName: "finalizer_failed", sfn: func(*fixtureStore, context.CancelFunc) hosted.SFNAPI {
			return &fixtureSFN{status: types.ExecutionStatusFailed, error: "finalizer_failed", cause: secretCause}
		}},
		{name: "deadline passed while running", reason: "fixture_unobserved", message: "was still running when the local wait ended at the deployed workflow deadline plus 10 minutes", status: "RUNNING", errorName: "none", waitEnd: "deadline", timeout: 300 * time.Millisecond, sfn: func(*fixtureStore, context.CancelFunc) hosted.SFNAPI {
			return &runningSFN{}
		}},
		{name: "wait interrupted while running", reason: "fixture_unobserved", message: "was interrupted before the execution finished", status: "RUNNING", errorName: "none", waitEnd: "interrupted", sfn: func(_ *fixtureStore, cancel context.CancelFunc) hosted.SFNAPI {
			return &runningSFN{cancel: cancel}
		}},
		{name: "execution cannot be described", reason: "fixture_unobserved", message: "is unknown: hosted execution could not be described", waitEnd: "describe_failed", errorCode: "AccessDeniedException", sfn: func(*fixtureStore, context.CancelFunc) hosted.SFNAPI {
			return &undescribableSFN{}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			logs := captureLogs(t)
			store := &fixtureStore{objects: map[string][]byte{}}
			var out bytes.Buffer
			inv := &invocation{command: "verify"}
			ctx, cancel := context.WithCancel(context.Background())
			if test.timeout > 0 {
				ctx, cancel = context.WithTimeout(context.Background(), test.timeout)
			}
			defer cancel()
			err := verifyFixture(ctx, inv, hosted.Clients{Store: store, SFN: test.sfn(store, cancel)}, fixtureOutputs, &out)
			succeeded := strings.Contains(out.String(), "Hosted fixture succeeded")
			started := logRecords(t, logs, "fixture_started")
			if len(started) != 1 || started[0]["level"] != "INFO" || started[0]["execution_arn"] != inv.executionARN || started[0]["run_id"] != inv.runID || inv.executionARN == "" {
				t.Fatalf("fixture start record: %v", started)
			}
			if test.reason == "" {
				if err != nil || !succeeded {
					t.Fatalf("verified fixture rejected: %v", err)
				}
				return
			}
			if err == nil || succeeded || !strings.Contains(err.Error(), test.message) {
				t.Fatalf("verdict: err=%v success=%v", err, succeeded)
			}
			logFailure(context.Background(), inv, err)
			if strings.Contains(err.Error(), "secret-token") || strings.Contains(out.String(), "secret-token") || strings.Contains(logs.String(), "secret-token") {
				t.Fatal("Step Functions Cause was reported")
			}
			records := logRecords(t, logs, "mar_command_failed")
			if len(records) != 1 || records[0]["level"] != "ERROR" || records[0]["reason"] != test.reason || records[0]["execution_arn"] != inv.executionARN || records[0]["run_id"] != inv.runID || inv.runID == "" {
				t.Fatalf("failure record: %v", records)
			}
			if test.reason == "fixture_verification_failed" && records[0]["phase"] != "verify_provider" {
				t.Fatalf("verification failure phase missing: %v", records[0])
			}
			// The observed Step Functions status and error name are fields,
			// never the Cause.
			if test.status != "" && (records[0]["execution_status"] != test.status || records[0]["execution_error"] != test.errorName) {
				t.Fatalf("execution fields: %v", records[0])
			}
			if wantEnd, _ := records[0]["wait_end"].(string); wantEnd != test.waitEnd {
				t.Fatalf("wait_end %q, want %q: %v", wantEnd, test.waitEnd, records[0])
			}
			if test.errorCode != "" && records[0]["error_code"] != test.errorCode {
				t.Fatalf("describe failure lacks its AWS error code: %v", records[0])
			}
			if strings.Contains(logs.String(), "raw service text") || strings.Contains(err.Error(), "raw service text") {
				t.Fatal("raw service text surfaced")
			}
		})
	}
}

// configSSM is an in-memory Parameter Store for management configuration;
// failPut makes PutParameter fail with an AWS error whose text must never
// surface.
type configSSM struct {
	values  map[string]string
	failPut string
}

func (s *configSSM) GetParameter(_ context.Context, in *ssm.GetParameterInput, _ ...func(*ssm.Options)) (*ssm.GetParameterOutput, error) {
	value, ok := s.values[aws.ToString(in.Name)]
	if !ok {
		return nil, &ssmtypes.ParameterNotFound{}
	}
	return &ssm.GetParameterOutput{Parameter: &ssmtypes.Parameter{Name: in.Name, Value: aws.String(value)}}, nil
}
func (s *configSSM) GetParameters(_ context.Context, in *ssm.GetParametersInput, _ ...func(*ssm.Options)) (*ssm.GetParametersOutput, error) {
	out := &ssm.GetParametersOutput{}
	for _, name := range in.Names {
		if value, ok := s.values[name]; ok {
			out.Parameters = append(out.Parameters, ssmtypes.Parameter{Name: aws.String(name), Value: aws.String(value)})
		}
	}
	return out, nil
}
func (s *configSSM) PutParameter(_ context.Context, in *ssm.PutParameterInput, _ ...func(*ssm.Options)) (*ssm.PutParameterOutput, error) {
	if s.failPut != "" {
		return nil, &smithy.GenericAPIError{Code: s.failPut, Message: "raw service text"}
	}
	name := aws.ToString(in.Name)
	if _, ok := s.values[name]; ok && !aws.ToBool(in.Overwrite) {
		return nil, &ssmtypes.ParameterAlreadyExists{}
	}
	s.values[name] = aws.ToString(in.Value)
	return &ssm.PutParameterOutput{}, nil
}

func ownerGitHub(t *testing.T) management.GitHub {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/users/owner-user" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(management.User{ID: 42, Login: "owner-user", Type: "User"})
	}))
	t.Cleanup(server.Close)
	return management.GitHub{HTTP: server.Client(), APIURL: server.URL, OAuthURL: server.URL}
}

func TestAccessConfigure(t *testing.T) {
	const outputs = `{"url":"https://workspace.example"}`
	for _, test := range []struct {
		name, cause, code string
		values            map[string]string
		failPut           string
		replace           bool
	}{
		{name: "configured", values: map[string]string{management.OutputsParameter: outputs}},
		{name: "replaced", values: map[string]string{management.OutputsParameter: outputs, management.ConfigParameter: "{}"}, replace: true},
		{name: "already configured", cause: "config_exists", values: map[string]string{management.OutputsParameter: outputs, management.ConfigParameter: "{}"}},
		{name: "write denied", cause: "config_write_failed", code: "AccessDeniedException", values: map[string]string{management.OutputsParameter: outputs}, failPut: "AccessDeniedException"},
	} {
		t.Run(test.name, func(t *testing.T) {
			logs := captureLogs(t)
			p := &configSSM{values: test.values, failPut: test.failPut}
			var out bytes.Buffer
			inv := &invocation{command: "access configure", account: "123456789012"}
			err := accessConfigure(context.Background(), p, ownerGitHub(t), "owner-user", "client-id", test.replace, strings.NewReader("client-secret-value\n"), &out)
			if test.cause == "" {
				if err != nil || !strings.Contains(out.String(), "@owner-user (GitHub ID 42)") || !strings.Contains(out.String(), "https://workspace.example/auth/callback") || !strings.Contains(p.values[management.ConfigParameter], `"client_id":"client-id"`) {
					t.Fatalf("configure: %v %s", err, out.String())
				}
				return
			}
			if err == nil {
				t.Fatal("failure accepted")
			}
			logFailure(context.Background(), inv, err)
			records := logRecords(t, logs, "mar_command_failed")
			if len(records) != 1 || records[0]["level"] != "ERROR" || records[0]["reason"] != "access_configure_failed" || records[0]["cause_reason"] != test.cause || records[0]["message"] != err.Error() {
				t.Fatalf("failure record: %v", records)
			}
			if test.code != "" && (records[0]["error_code"] != test.code || records[0]["aws_operation"] != "PutParameter" || records[0]["service_request_id"] == nil) {
				t.Fatalf("AWS metadata: %v", records[0])
			}
			if strings.Contains(logs.String(), "raw service text") || strings.Contains(logs.String(), "client-secret-value") || strings.Contains(err.Error(), "raw service text") {
				t.Fatalf("raw text or secret surfaced: %s", logs.String())
			}
		})
	}
}

// A GitHub connect that fails to store management sign-in keeps
// management's category and the AWS metadata of the failed write.
func TestConnectManagementConfigFailureRecordsItsCause(t *testing.T) {
	logs := captureLogs(t)
	p := &configSSM{values: map[string]string{management.OutputsParameter: `{"url":"https://workspace.example"}`}, failPut: "ThrottlingException"}
	_, err := management.ConfigureGenerated(context.Background(), p, ownerGitHub(t), "owner-user", "client-id", "client-secret")
	logFailure(context.Background(), &invocation{command: "github connect"}, &githubonboarding.Error{Reason: "management_config_failed", Message: "configure management sign-in: " + err.Error(), Cause: err})
	records := logRecords(t, logs, "mar_command_failed")
	if len(records) != 1 || records[0]["reason"] != "management_config_failed" || records[0]["cause_reason"] != "config_write_failed" || records[0]["error_code"] != "ThrottlingException" || strings.Contains(logs.String(), "raw service text") {
		t.Fatalf("failure record: %v", records)
	}
}

// verifySSM serves the hosted outputs and the deployment snapshot; failGet
// fails a name with an AWS error.
type verifySSM struct {
	values  map[string]string
	failGet map[string]string
}

func (s *verifySSM) GetParameter(_ context.Context, in *ssm.GetParameterInput, _ ...func(*ssm.Options)) (*ssm.GetParameterOutput, error) {
	name := aws.ToString(in.Name)
	if code := s.failGet[name]; code != "" {
		return nil, &smithy.GenericAPIError{Code: code, Message: "raw service text"}
	}
	value, ok := s.values[name]
	if !ok {
		return nil, &ssmtypes.ParameterNotFound{}
	}
	return &ssm.GetParameterOutput{Parameter: &ssmtypes.Parameter{Name: in.Name, Value: aws.String(value)}}, nil
}
func (s *verifySSM) PutParameter(context.Context, *ssm.PutParameterInput, ...func(*ssm.Options)) (*ssm.PutParameterOutput, error) {
	return nil, errors.New("not used")
}
func (s *verifySSM) DeleteParameter(context.Context, *ssm.DeleteParameterInput, ...func(*ssm.Options)) (*ssm.DeleteParameterOutput, error) {
	return nil, errors.New("not used")
}

const fixtureTimeoutSeconds = 18000

func deployedSSM(t *testing.T) *verifySSM {
	t.Helper()
	outputs, _ := json.Marshal(map[string]string{"deploymentParameter": deployment.Parameter, "stateMachineArn": "arn:aws:states:us-east-1:123456789012:stateMachine:Review", "fixtureStateMachineArn": fixtureOutputs.FixtureStateMachineArn, "bucket": fixtureBucket})
	snapshot, _ := json.Marshal(deployment.Snapshot{
		SchemaVersion: 1, ImageRepository: "images", Images: map[string]string{"trusted": "sha256:" + strings.Repeat("a", 64)},
		Tasks:     map[string]deployment.Task{"prepare": {Definition: "arn:aws:ecs:us-east-1:123456789012:task-definition/prepare:1", Image: "trusted", CPU: 1, MemoryMiB: 1, TimeoutSeconds: 1}},
		Functions: map[string]deployment.Function{"report": {MemoryMiB: 1, TimeoutSeconds: 1}},
		Workflow:  deployment.Workflow{TimeoutSeconds: fixtureTimeoutSeconds, ProviderConcurrency: 40, PlatformVersion: "LATEST"},
	})
	return &verifySSM{values: map[string]string{hosted.OutputsParameter: string(outputs), deployment.Parameter: string(snapshot)}}
}

// failingStartSFN rejects StartExecution.
type failingStartSFN struct{ fixtureSFN }

func (f *failingStartSFN) StartExecution(context.Context, *sfn.StartExecutionInput, ...func(*sfn.Options)) (*sfn.StartExecutionOutput, error) {
	return nil, &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "raw service text"}
}

// deadlineSFN reports the local wait deadline of its first DescribeExecution.
type deadlineSFN struct {
	committingSFN
	deadline time.Time
}

func (d *deadlineSFN) DescribeExecution(ctx context.Context, in *sfn.DescribeExecutionInput, opts ...func(*sfn.Options)) (*sfn.DescribeExecutionOutput, error) {
	if d.deadline.IsZero() {
		d.deadline, _ = ctx.Deadline()
	}
	return d.committingSFN.DescribeExecution(ctx, in, opts...)
}

func TestVerifyWaitsForTheDeployedWorkflowDeadline(t *testing.T) {
	store := &fixtureStore{objects: map[string][]byte{}}
	api := &deadlineSFN{committingSFN: committingSFN{fixtureSFN: fixtureSFN{status: types.ExecutionStatusSucceeded}, t: t, store: store}}
	var out bytes.Buffer
	before := time.Now()
	if err := verify(context.Background(), &invocation{command: "verify"}, hosted.Clients{Store: store, SSM: deployedSSM(t), SFN: api}, &out); err != nil {
		t.Fatalf("verify: %v", err)
	}
	want := before.Add(fixtureTimeoutSeconds*time.Second + 10*time.Minute)
	if api.deadline.Before(want) || api.deadline.After(want.Add(time.Minute)) {
		t.Fatalf("local wait deadline %v, want the workflow deadline plus 10 minutes (%v)", api.deadline, want)
	}
}

func TestVerifyFailuresBeforeTheFixtureResult(t *testing.T) {
	for _, test := range []struct {
		name, reason, code, message string
		change                      func(*verifySSM)
		sfn                         hosted.SFNAPI
	}{
		{name: "hosted outputs unreadable", reason: "hosted_outputs_unavailable", code: "AccessDeniedException", change: func(s *verifySSM) {
			s.failGet = map[string]string{hosted.OutputsParameter: "AccessDeniedException"}
		}},
		{name: "deployment snapshot unreadable", reason: "deployment_snapshot_unavailable", code: "ThrottlingException", change: func(s *verifySSM) {
			s.failGet = map[string]string{deployment.Parameter: "ThrottlingException"}
		}},
		{name: "fixture start rejected", reason: "fixture_start_failed", code: "AccessDeniedException", sfn: &failingStartSFN{}},
		{name: "release without deployment snapshot", reason: "deployment_snapshot_unavailable", message: "update it with mar install", change: func(s *verifySSM) {
			var outputs map[string]string
			_ = json.Unmarshal([]byte(s.values[hosted.OutputsParameter]), &outputs)
			delete(outputs, "deploymentParameter")
			raw, _ := json.Marshal(outputs)
			s.values[hosted.OutputsParameter] = string(raw)
		}},
		{name: "malformed deployment snapshot", reason: "deployment_snapshot_unavailable", message: "the deployed workflow deadline could not be read from the deployment snapshot: deployment snapshot JSON is invalid", change: func(s *verifySSM) {
			s.values[deployment.Parameter] = `{"schema_version":1,"workflow":`
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			logs := captureLogs(t)
			ssmAPI := deployedSSM(t)
			if test.change != nil {
				test.change(ssmAPI)
			}
			api := test.sfn
			if api == nil {
				api = &fixtureSFN{status: types.ExecutionStatusSucceeded}
			}
			inv := &invocation{command: "verify", account: "123456789012"}
			var out bytes.Buffer
			err := verify(context.Background(), inv, hosted.Clients{Store: &fixtureStore{objects: map[string][]byte{}}, SSM: ssmAPI, SFN: api}, &out)
			if err == nil || strings.Contains(out.String(), "Hosted fixture succeeded") {
				t.Fatalf("verify accepted: %v", err)
			}
			logFailure(context.Background(), inv, err)
			records := logRecords(t, logs, "mar_command_failed")
			if test.reason == "fixture_start_failed" && (inv.runID == "" || records[0]["run_id"] != inv.runID) {
				t.Fatalf("minted fixture run ID missing from failure record: inv=%+v record=%v", inv, records)
			}
			if len(records) != 1 || records[0]["level"] != "ERROR" || records[0]["reason"] != test.reason || records[0]["account"] != "123456789012" || !strings.Contains(records[0]["message"].(string), test.message) {
				t.Fatalf("failure record: %v", records)
			}
			if code, _ := records[0]["error_code"].(string); code != test.code {
				t.Fatalf("error_code %q, want %q", code, test.code)
			}
			// Nothing is started when the wait deadline cannot be read.
			if test.change != nil && inv.executionARN != "" {
				t.Fatalf("fixture started without a readable deadline: %s", inv.executionARN)
			}
			if strings.Contains(logs.String(), "raw service text") || strings.Contains(err.Error(), "raw service text") {
				t.Fatal("raw service text surfaced")
			}
		})
	}
}
