package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sfntypes "github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/aws/smithy-go"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/hosted"
	"github.com/conn-castle/multi-agent-reviewer/internal/postgres"
	"github.com/conn-castle/multi-agent-reviewer/internal/publish"
)

// runBinary runs the built reviewer with env and returns stdout, the parsed
// stderr records (every stderr line must be JSON) and the exit code.
func runBinary(t *testing.T, bin string, env []string, args ...string) (string, []map[string]any, int) {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Dir = t.TempDir()
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	code := 0
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		code = exitErr.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return stdout.String(), jsonRecords(t, stderr.Bytes()), code
}

// An unusable AWS profile fails hosted-fixture and hosted-start before any AWS
// call with one structured record, and the SDK text (which names the profile
// and the config files) never reaches stderr.
func TestHostedCommandsReportUnusableAWSConfigurationAsJSON(t *testing.T) {
	bin := buildReviewer(t)
	const profile = "mar-private-missing-profile"
	env := []string{"PATH=" + t.TempDir(), "HOME=" + t.TempDir(), "AWS_PROFILE=" + profile,
		"AWS_CONFIG_FILE=" + filepath.Join(t.TempDir(), "config"), "AWS_SHARED_CREDENTIALS_FILE=" + filepath.Join(t.TempDir(), "credentials")}
	for _, args := range [][]string{{"hosted-fixture"}, {"hosted-start", "--repo", "acme/widget", "--pr", "1"}} {
		t.Run(args[0], func(t *testing.T) {
			stdout, records, code := runBinary(t, bin, env, args...)
			if code != 1 || stdout != "" {
				t.Fatalf("exit=%d stdout=%q", code, stdout)
			}
			record := findRecord(t, records, "hosted_command_failed")
			if len(records) != 1 || record["level"] != "ERROR" || record["command"] != args[0] || record["reason"] != "aws_config_unavailable" ||
				record["detail"] != "AWS configuration could not be loaded; check AWS_PROFILE and the shared AWS config and credentials files" {
				t.Fatalf("records=%v", records)
			}
			if strings.Contains(record["detail"].(string)+record["msg"].(string), profile) {
				t.Fatalf("SDK text leaked: %v", record)
			}
			for _, r := range records {
				for _, value := range r {
					if s, ok := value.(string); ok && strings.Contains(s, profile) {
						t.Fatalf("profile name leaked: %v", r)
					}
				}
			}
		})
	}
}

// Command-line and in-container failures are single JSON records, never plain
// stderr text next to the records.
func TestReviewerExecutableReportsCommandErrorsAsJSON(t *testing.T) {
	bin := buildReviewer(t)
	env := []string{"PATH=" + t.TempDir(), "HOME=" + t.TempDir()}
	for name, tc := range map[string]struct {
		args   []string
		code   int
		msg    string
		reason string
	}{
		"missing command":   {code: 2, msg: "command_invalid", reason: "missing_command"},
		"unknown command":   {args: []string{"private-command-text"}, code: 2, msg: "command_invalid", reason: "unknown_command"},
		"unknown flag":      {args: []string{"hosted-fixture", "--private-flag-text"}, code: 2, msg: "command_invalid", reason: "flag_parse_failed"},
		"missing input":     {args: []string{"finalize"}, code: 2, msg: "command_invalid", reason: "missing_required_flag"},
		"review invalid":    {args: []string{"review", "--provider", "not-a-provider"}, code: 1, msg: "review_failed"},
		"normalize invalid": {args: []string{"normalize", "--operation", "private-operation-text"}, code: 1, msg: "normalize_failed"},
	} {
		t.Run(name, func(t *testing.T) {
			stdout, records, code := runBinary(t, bin, env, tc.args...)
			if code != tc.code || stdout != "" {
				t.Fatalf("exit=%d stdout=%q", code, stdout)
			}
			if len(records) != 1 {
				t.Fatalf("records=%v", records)
			}
			record := findRecord(t, records, tc.msg)
			if record["level"] != "ERROR" || record["detail"] == "" || (tc.reason != "" && record["reason"] != tc.reason) {
				t.Fatalf("record=%v", record)
			}
			for _, r := range records {
				for _, value := range r {
					if s, ok := value.(string); ok && strings.Contains(s, "private-") {
						t.Fatalf("operator text was echoed: %v", r)
					}
				}
			}
		})
	}
	// Help is not a failure: it prints to stdout and exits 0.
	stdout, records, code := runBinary(t, bin, env, "help")
	if code != 0 || !strings.Contains(stdout, "reviewer hosted-fixture") || len(records) != 0 {
		t.Fatalf("help exit=%d stdout=%q records=%v", code, stdout, records)
	}
}

// deniedRead is an S3 AccessDenied response with a request ID and SDK text.
type deniedRead struct{}

func (deniedRead) Error() string                 { return "private SDK text" }
func (deniedRead) ErrorCode() string             { return "AccessDenied" }
func (deniedRead) ErrorMessage() string          { return "private SDK text" }
func (deniedRead) ErrorFault() smithy.ErrorFault { return smithy.FaultClient }
func (deniedRead) ServiceRequestID() string      { return "REQUEST0123456789" }
func (deniedRead) HTTPStatusCode() int           { return 403 }

func TestFixtureVerdictLogsAWSMetadataOfAServiceFailure(t *testing.T) {
	logs := captureLogs(t)
	started := hosted.Started{ARN: "arn:aws:states:us-east-1:123456789012:execution:fixture:abcdefghijklmnop", RunID: "abcdefghijklmnop", Fixture: true}
	verify := func(ctx context.Context, _ hosted.WaitResult) error {
		return failure.Wrap("fixture provider manifest could not be read: codex", artifacts.ServiceFailure(ctx, "S3", "GetObject", "runs/abcdefghijklmnop/review/codex/codex/codexattempt0001/result.json.gz", deniedRead{}))
	}
	var out bytes.Buffer
	if code := fixtureVerdict(context.Background(), execution(sfntypes.ExecutionStatusSucceeded, ""), verify, started, false, &out); code != 1 {
		t.Fatalf("exit=%d", code)
	}
	record := findRecord(t, jsonRecords(t, logs.Bytes()), "hosted_fixture_failed")
	for key, want := range map[string]any{
		"reason": "verification_failed", "detail": "fixture provider manifest could not be read: codex",
		"aws_service": "S3", "aws_operation": "GetObject", "error_code": "AccessDenied", "service_request_id": "REQUEST0123456789", "service_http_status": float64(403),
	} {
		if record[key] != want {
			t.Fatalf("%s=%v want %v: %v", key, record[key], want, record)
		}
	}
	if strings.Contains(logs.String(), "private SDK text") {
		t.Fatal("SDK text was logged")
	}
}

const publishRequestJSON = `{"bucket":"mar-dev-bucket","run_id":"abcdefghijklmnop",
"run_manifest":{"path":"run-manifest.json","size_bytes":10,"sha256":"0000000000000000000000000000000000000000000000000000000000000001"},
"provider_attempts":[{"provider":"codex","attempt":{"path":"review/codex/codex/codexattempt0001/result.json.gz","size_bytes":10,"sha256":"0000000000000000000000000000000000000000000000000000000000000002"}}]}`

type publishTestDB struct{ closed bool }

func (*publishTestDB) ExistingPublication(context.Context, string) (*postgres.Publication, error) {
	return nil, nil
}
func (*publishTestDB) Record(context.Context, postgres.Record, func(context.Context) error) (postgres.RecordedPublication, error) {
	return postgres.RecordedPublication{}, nil
}
func (d *publishTestDB) Close() { d.closed = true }

// blockingStore holds every read until the caller's context ends.
type blockingStore struct{ emptyStore }

func (blockingStore) GetExact(ctx context.Context, _, _ string, _ io.Writer, _ int64) (int64, string, error) {
	<-ctx.Done()
	return 0, "", ctx.Err()
}

func TestPublishCommandNamesEachFailureWithItsRun(t *testing.T) {
	dir := t.TempDir()
	valid := filepath.Join(dir, "finalize.json")
	invalid := filepath.Join(dir, "invalid.json")
	if err := os.WriteFile(valid, []byte(publishRequestJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(invalid, []byte(`{"run_id":"private request text"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	working := func() publishDeps {
		return publishDeps{
			LoadStore:    func(context.Context) (artifacts.Store, error) { return emptyStore{}, nil },
			OpenDB:       func(context.Context) (publishDB, error) { return &publishTestDB{}, nil },
			NewPublisher: func() publish.Publisher { return nil },
			Timeout:      time.Minute,
		}
	}
	for name, tc := range map[string]struct {
		input    string
		deps     func(publishDeps) publishDeps
		reason   string
		detail   string
		deadline bool
	}{
		"invalid request": {input: invalid, reason: "request_invalid"},
		"store unavailable": {input: valid, reason: "artifact_store_unavailable", detail: "AWS credentials or configuration are not available",
			deps: func(d publishDeps) publishDeps {
				d.LoadStore = func(context.Context) (artifacts.Store, error) {
					return nil, failure.New("AWS credentials or configuration are not available")
				}
				return d
			}},
		"database unavailable": {input: valid, reason: "database_unavailable", detail: "database is unavailable",
			deps: func(d publishDeps) publishDeps {
				d.OpenDB = func(context.Context) (publishDB, error) { return nil, failure.New("database is unavailable") }
				return d
			}},
		"finalization failed": {input: valid, reason: "finalization_failed"},
		// The command's own bound cuts off a hung dependency.
		"bounded by the timeout": {input: valid, reason: "finalization_failed", deadline: true,
			deps: func(d publishDeps) publishDeps {
				d.LoadStore = func(context.Context) (artifacts.Store, error) { return blockingStore{}, nil }
				d.Timeout = 50 * time.Millisecond
				return d
			}},
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureLogs(t)
			deps := working()
			if tc.deps != nil {
				deps = tc.deps(deps)
			}
			var out bytes.Buffer
			started := time.Now()
			if code := publishCommand(context.Background(), []string{"--input", tc.input}, &out, deps); code != 1 {
				t.Fatalf("exit=%d", code)
			}
			if time.Since(started) > 10*time.Second {
				t.Fatal("finalize was not bounded")
			}
			record := findRecord(t, jsonRecords(t, logs.Bytes()), "finalize_failed")
			if record["level"] != "ERROR" || record["reason"] != tc.reason || record["detail"] == "" || (tc.detail != "" && record["detail"] != tc.detail) {
				t.Fatalf("record=%v", record)
			}
			if tc.reason != "request_invalid" && record["run_id"] != "abcdefghijklmnop" {
				t.Fatalf("run_id missing: %v", record)
			}
			if tc.deadline && record["deadline_exceeded"] != true {
				t.Fatalf("deadline not recorded: %v", record)
			}
			if strings.Contains(logs.String(), "private request text") || out.Len() != 0 {
				t.Fatalf("logs=%s out=%s", logs.String(), out.String())
			}
		})
	}
}

func (*publishTestDB) LockPublication(context.Context, string) (func(), error) {
	return func() {}, nil
}
