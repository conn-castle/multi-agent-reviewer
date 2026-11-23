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
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	sfntypes "github.com/aws/aws-sdk-go-v2/service/sfn/types"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/credential"
	"github.com/conn-castle/multi-agent-reviewer/internal/demo"
	"github.com/conn-castle/multi-agent-reviewer/internal/ecscompletion"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/hosted"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewpr"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

// buildReviewer compiles the production binary for executable-boundary tests.
func buildReviewer(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "reviewer")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, out)
	}
	return bin
}

// jsonRecords parses every stderr line and fails on any non-JSON line.
func jsonRecords(t *testing.T, stderr []byte) []map[string]any {
	t.Helper()
	var records []map[string]any
	for _, line := range bytes.Split(bytes.TrimSpace(stderr), []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var record map[string]any
		if err := json.Unmarshal(line, &record); err != nil {
			t.Fatalf("stderr line is not a JSON record: %q", line)
		}
		records = append(records, record)
	}
	return records
}

func findRecord(t *testing.T, records []map[string]any, msg string) map[string]any {
	t.Helper()
	for _, record := range records {
		if record["msg"] == msg {
			return record
		}
	}
	t.Fatalf("no %s record in %v", msg, records)
	return nil
}

// captureLogs installs the production JSON handler into a buffer.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(logctx.New(&buf, "reviewer"))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &buf
}

func TestCloudStageExecutableSeparatesJSONLogsAndOutcome(t *testing.T) {
	bin := buildReviewer(t)
	for _, stage := range []string{"review", "extract"} {
		t.Run(stage, func(t *testing.T) {
			cmd := exec.Command(bin, "cloud-stage", stage)
			cmd.Env = append(os.Environ(), "MAR_LOG_LEVEL=INFO", `MAR_CLOUD_REQUEST={"run_id":"abcdefghijklmnop"}`,
				"MAR_LIFECYCLE_TABLE=", "MAR_ECS_COMPLETION_TOKEN=", "MAR_ECS_COMPLETION_BROKER=", "ECS_CONTAINER_METADATA_URI_V4=",
				"MAR_EXECUTION_DEADLINE="+time.Now().Add(time.Minute).Format(time.RFC3339Nano))
			if stage == "extract" {
				cmd.Env = append(cmd.Env, "ECS_CONTAINER_METADATA_URI_V4=http://127.0.0.1/metadata")
			}
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			if err := cmd.Run(); cmd.ProcessState.ExitCode() != 1 {
				t.Fatalf("invalid request exit = %v", err)
			}
			var outcome map[string]any
			if json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &outcome) != nil || outcome["status"] != stage+"_failed" || outcome["stage"] != stage {
				t.Fatalf("outcome stdout polluted: %s", stdout.String())
			}
			warn := exec.Command(bin, "cloud-stage", stage)
			warn.Env = append(append([]string(nil), cmd.Env...), "MAR_LOG_LEVEL=WARN")
			var warnLogs bytes.Buffer
			warn.Stderr = &warnLogs
			warnOutcome, warnErr := warn.Output()
			if warnErr == nil || !bytes.Equal(warnOutcome, stdout.Bytes()) {
				t.Fatalf("WARN changed the stage protocol: output=%q err=%v", warnOutcome, warnErr)
			}
			for _, record := range logctxtest.Lines(t, warnLogs.Bytes()) {
				if record["level"] == "INFO" || record["msg"] == "work_phase" {
					t.Fatalf("INFO reached the WARN stream: %v", record)
				}
			}
			found := false
			for _, line := range bytes.Split(stderr.Bytes(), []byte("\n")) {
				var record struct {
					Message string `json:"msg"`
					Event   struct {
						RunID   string `json:"run_id"`
						Stage   string `json:"stage"`
						Name    string `json:"name"`
						Outcome string `json:"outcome"`
					} `json:"event"`
				}
				if json.Unmarshal(line, &record) == nil && record.Message == "stage_timing" && record.Event.Name == "decode_request" && record.Event.Outcome == "failed" {
					if record.Event.RunID != "abcdefghijklmnop" || record.Event.Stage != stage {
						t.Fatal("lost log correlation")
					}
					found = true
				}
			}
			if !found {
				t.Fatalf("production stderr lacks structured timing: %s", stderr.String())
			}
			lines := logctxtest.Lines(t, stderr.Bytes())
			logctxtest.RequireCommon(t, lines, stage)
			heartbeat := findRecord(t, lines, "heartbeat")
			if heartbeat["level"] != "INFO" || heartbeat["sequence"] != float64(1) || heartbeat["run_id"] != "abcdefghijklmnop" {
				t.Fatalf("startup heartbeat: %v", heartbeat)
			}
			for _, field := range []string{"part", "memory_bytes", "cpu_percent", "agent_output_bytes"} {
				if _, ok := heartbeat[field]; ok {
					t.Errorf("startup heartbeat has %s: %v", field, heartbeat)
				}
			}
			warnings := 0
			for _, line := range lines {
				if _, ok := line["task_arn"]; ok {
					t.Fatalf("unknown task ARN was written: %v", line)
				}
				if line["msg"] == "task_identity_unavailable" && line["level"] == "WARN" {
					warnings++
				}
				for _, key := range []string{"stage", "attempt_id", "request_id"} {
					if _, present := line[key]; present {
						t.Errorf("legacy field %s in %v", key, line)
					}
				}
			}
			if stage == "extract" && warnings != 1 || stage == "review" && warnings != 0 {
				t.Fatalf("unexpected identity warnings: %v", lines)
			}
		})
	}
}

func TestStageLogLevelKeepsOutcomeStdout(t *testing.T) {
	const child = "MAR_TEST_STAGE_LOG_LEVEL"
	if os.Getenv(child) == "1" {
		// Exercise the production startup and stage dispatcher with a stage
		// that emits at DEBUG. The stock stages emit no DEBUG records.
		cloudStages["fixture"] = func(ctx context.Context, _ []byte, _ cloudstage.Host) (cloudstage.Outcome, error) {
			slog.DebugContext(ctx, "fixture_debug")
			slog.ErrorContext(ctx, "fixture_error")
			return cloudstage.Outcome{Stage: "fixture", Status: "recorded"}, nil
		}
		os.Args = []string{os.Args[0], "cloud-stage", "fixture"}
		main()
		return
	}
	deadline := time.Now().Add(time.Minute).Format(time.RFC3339Nano)
	for _, tc := range []struct {
		name   string
		levels []string
		logged string // the rejected value as the startup error reports it
	}{
		{"unset", []string{"INFO", "WARN", "ERROR"}, ""},
		{"DEBUG", []string{"DEBUG", "INFO", "WARN", "ERROR"}, ""},
		{"INFO", []string{"INFO", "WARN", "ERROR"}, ""},
		{"WARN", []string{"WARN", "ERROR"}, ""},
		{"ERROR", []string{"ERROR"}, ""},
		{"TRACE", nil, "TRACE"},
		{"", nil, ""},
		{"AKIA" + strings.Repeat("A", 16), nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestStageLogLevelKeepsOutcomeStdout$")
			cmd.Env = slices.DeleteFunc(os.Environ(), func(entry string) bool {
				return strings.HasPrefix(entry, "MAR_LOG_LEVEL=")
			})
			cmd.Env = append(cmd.Env, child+"=1", `MAR_CLOUD_REQUEST={"run_id":"abcdefghijklmnop"}`,
				"MAR_LIFECYCLE_TABLE=", ecscompletion.TokenEnv+"=", "ECS_CONTAINER_METADATA_URI_V4=:invalid",
				"MAR_EXECUTION_DEADLINE="+deadline)
			if tc.name != "unset" {
				cmd.Env = append(cmd.Env, "MAR_LOG_LEVEL="+tc.name)
			}
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			err := cmd.Run()
			records := jsonRecords(t, stderr.Bytes())
			if tc.levels == nil {
				if cmd.ProcessState.ExitCode() != 2 || stdout.Len() != 0 || len(records) != 1 ||
					records[0]["level"] != "ERROR" || records[0]["msg"] != "log_level_invalid" ||
					records[0]["mar_log_level"] != tc.logged || records[0]["allowed"] != "DEBUG INFO WARN ERROR" ||
					tc.name != tc.logged && tc.name != "" && strings.Contains(stderr.String(), tc.name) {
					t.Fatalf("startup did not refuse invalid level: %v, stdout=%q stderr=%q", err, &stdout, &stderr)
				}
				return
			}
			if err != nil || stdout.String() != "{\"stage\":\"fixture\",\"status\":\"recorded\"}\n" {
				t.Fatalf("stage protocol changed: %v, stdout=%q stderr=%q", err, &stdout, &stderr)
			}
			expected := map[string]string{
				"fixture_debug": "DEBUG", "heartbeat": "INFO",
				"task_identity_unavailable": "WARN", "fixture_error": "ERROR",
			}
			for _, record := range records {
				level, msg := record["level"].(string), record["msg"].(string)
				if !slices.Contains(tc.levels, level) {
					t.Errorf("below-threshold record: %v", record)
				}
				if expected[msg] == level {
					delete(expected, msg)
				}
			}
			for msg, level := range expected {
				if slices.Contains(tc.levels, level) {
					t.Errorf("missing %s record: %s", level, msg)
				}
			}
		})
	}
}

func TestStageCompletionFailureKeepsOutcomeAndDiagnosis(t *testing.T) {
	const child = "MAR_TEST_STAGE_COMPLETION_FAILURE"
	if os.Getenv(child) == "1" {
		cloudStages["fixture"] = func(context.Context, []byte, cloudstage.Host) (cloudstage.Outcome, error) {
			return cloudstage.Outcome{Stage: "fixture", Status: "recorded"}, nil
		}
		os.Args = []string{os.Args[0], "cloud-stage", "fixture"}
		main()
		return
	}
	if runtime.GOOS != "linux" || os.Geteuid() != 0 {
		t.Skip("completion entry requires an isolated Linux root process")
	}
	if _, err := os.Stat("/opt/mar/native-container"); !errors.Is(err, os.ErrNotExist) {
		t.Skip("this fixture requires a container without the production termination marker")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestStageCompletionFailureKeepsOutcomeAndDiagnosis$")
	deadline := time.Now().Add(time.Minute).Format(time.RFC3339Nano)
	cmd.Env = append(os.Environ(), child+"=1", `MAR_CLOUD_REQUEST={"run_id":"abcdefghijklmnop"}`, "MAR_LIFECYCLE_TABLE=",
		"ECS_CONTAINER_METADATA_URI_V4=", "MAR_EXECUTION_DEADLINE="+deadline, ecscompletion.DeadlineEnv+"="+deadline,
		ecscompletion.TokenEnv+"=PRIVATE_COMPLETION_CAPABILITY", ecscompletion.BrokerEnv+"=fixture-broker")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); ctx.Err() != nil || err == nil {
		t.Fatalf("completion proof did not fail: %v %s", err, &stderr)
	}
	var outcome cloudstage.Outcome
	if err := json.Unmarshal(stdout.Bytes(), &outcome); err != nil || outcome.Status != "recorded" {
		t.Fatalf("completion failure changed stage outcome: %v %s", err, &stdout)
	}
	record := findRecord(t, logctxtest.Lines(t, stderr.Bytes()), "stage_completion_failed")
	if record["level"] != "ERROR" || record["reason"] != "trusted_completion_unavailable" ||
		record["detail"] != "native termination proof failed before ECS completion" || record["error_types"] == nil ||
		record["failure"] != nil || strings.Contains(stderr.String(), "PRIVATE_COMPLETION_CAPABILITY") {
		t.Fatalf("stage failure lost its diagnosis: %v", record)
	}
}

func TestReviewPRExecutableReportsPreflightFailureAsJSON(t *testing.T) {
	bin := buildReviewer(t)
	for name, tc := range map[string]struct {
		args   []string
		detail string
		reason string
	}{
		// No gh on PATH: the GitHub preflight fails before any AWS or Docker work.
		"missing gh": {detail: "gh is not installed", reason: "github_auth_unavailable"},
		// The operator's selection is not repeated, but the failure stays specific.
		"invalid provider selection": {args: []string{"--providers", "codex,not-a-provider"}, detail: "provider selection names an unknown provider; use codex, claude, antigravity, grok, muse", reason: "options_invalid"},
	} {
		t.Run(name, func(t *testing.T) {
			cmd := exec.Command(bin, append([]string{"review-pr", "--repo", "acme/widget", "--pr", "1", "--bucket", "mar-dev-bucket"}, tc.args...)...)
			cmd.Dir = t.TempDir()
			cmd.Env = []string{"PATH=" + t.TempDir(), "HOME=" + t.TempDir()}
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			if err := cmd.Run(); err == nil {
				t.Fatal("review-pr succeeded")
			}
			record := findRecord(t, jsonRecords(t, stderr.Bytes()), "review_pr_failed")
			if record["level"] != "ERROR" || record["detail"] != tc.detail || record["reason"] != tc.reason {
				t.Fatalf("record=%v", record)
			}
			if stdout.Len() != 0 {
				t.Fatalf("preflight failure wrote stdout: %s", stdout.String())
			}
		})
	}
}

// A run that reached completion already logged its failure once in
// review_pr_completed; only a run that ended early gets review_pr_failed.
func TestReviewPRLogsOneFailureRecordPerRun(t *testing.T) {
	cause := failure.New("finalization failed")
	logs := captureLogs(t)
	if code := reviewPRExit(reviewpr.Result{RunID: "abcdefghijklmnop", Failed: true, Completed: true}, cause); code != 1 {
		t.Fatalf("exit=%d", code)
	}
	if logs.Len() != 0 {
		t.Fatalf("completed failure logged again: %s", logs.String())
	}
	if code := reviewPRExit(reviewpr.Result{RunID: "abcdefghijklmnop", Failed: true, Reason: "upload_failed"}, cause); code != 1 {
		t.Fatalf("exit=%d", code)
	}
	records := jsonRecords(t, logs.Bytes())
	if len(records) != 1 || records[0]["msg"] != "review_pr_failed" || records[0]["level"] != "ERROR" || records[0]["run_id"] != "abcdefghijklmnop" ||
		records[0]["reason"] != "upload_failed" || records[0]["detail"] != "finalization failed" {
		t.Fatalf("records=%v", records)
	}
}

// A completed demo already logged its failure in demo_native_completed; only a
// run that ended early gets demo_native_failed, with its run ID.
func TestDemoLogsOneFailureRecordPerRun(t *testing.T) {
	cause := failure.New("cancellation proof failed")
	logs := captureLogs(t)
	if code := demoExit(demo.Result{RunID: "20260923T000000Z-abcd", Failed: true, Completed: true}, cause); code != 1 || logs.Len() != 0 {
		t.Fatalf("exit=%d logs=%s", code, logs.String())
	}
	if code := demoExit(demo.Result{RunID: "20260923T000000Z-abcd", RunDir: "/tmp/run", Reason: "image_build_failed"}, cause); code != 1 {
		t.Fatalf("exit=%d", code)
	}
	records := jsonRecords(t, logs.Bytes())
	if len(records) != 1 || records[0]["msg"] != "demo_native_failed" || records[0]["run_id"] != "20260923T000000Z-abcd" ||
		records[0]["reason"] != "image_build_failed" || records[0]["detail"] != "cancellation proof failed" {
		t.Fatalf("records=%v", records)
	}
}

func TestDemoNativeReportsInvalidSelectionAsJSON(t *testing.T) {
	logs := captureLogs(t)
	if code := runDemo([]string{"--short-timeout-provider", "not-a-provider", "--timeout", "1s"}); code != 1 {
		t.Fatalf("exit=%d", code)
	}
	record := findRecord(t, jsonRecords(t, logs.Bytes()), "demo_native_failed")
	if record["level"] != "ERROR" || record["reason"] != "options_invalid" || record["detail"] != "short-timeout provider is not a known provider (codex, claude, antigravity, grok, muse)" {
		t.Fatalf("record=%v", record)
	}
}

func TestClaudeSetupTokenReadsSubmittedLineWithoutEOF(t *testing.T) {
	r, w := io.Pipe()
	defer r.Close()
	defer w.Close()
	go func() { _, _ = w.Write([]byte("synthetic-token\n")) }()
	done := make(chan error, 1)
	go func() {
		token, err := readClaudeSetupToken(r)
		if err == nil && token != "synthetic-token" {
			err = errors.New("wrong token")
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("submitted line required EOF")
	}
}

func TestClaudeSetupTokenRejectsEmptyAndOversizedInput(t *testing.T) {
	for _, input := range []string{"", "\n", strings.Repeat("x", 4097) + "\n"} {
		if _, err := readClaudeSetupToken(strings.NewReader(input)); err == nil {
			t.Fatal("invalid token input accepted")
		}
	}
}

func TestParseDemoOptionsDistinguishesUnsetAndEmptyProviders(t *testing.T) {
	unset, err := parseDemoOptions(nil)
	if err != nil {
		t.Fatal(err)
	}
	if unset.Providers != nil {
		t.Fatalf("unset providers=%v", unset.Providers)
	}

	empty, err := parseDemoOptions([]string{"--providers", ""})
	if err != nil {
		t.Fatal(err)
	}
	if len(empty.Providers) != 1 || empty.Providers[0] != "" {
		t.Fatalf("explicit empty providers=%v", empty.Providers)
	}
}

func TestDemoNativeReportsInvalidFlagsAsCommandInvalid(t *testing.T) {
	for name, tc := range map[string]struct {
		args           []string
		reason, detail string
	}{
		"conflicting modes": {args: []string{"--providers", "", "--short-timeout-provider", "grok", "--timeout", "8s"},
			reason: "invalid_flags", detail: "--providers cannot be combined with --short-timeout-provider"},
		"timeout without provider": {args: []string{"--timeout", "8s"}, reason: "invalid_flags", detail: "--timeout requires --short-timeout-provider"},
		"provider without timeout": {args: []string{"--short-timeout-provider", "grok"}, reason: "missing_required_flag", detail: "--short-timeout-provider requires --timeout"},
		"unparseable duration":     {args: []string{"--timeout", "private-operator-text"}, reason: "flag_parse_failed", detail: "the flags could not be parsed; run 'reviewer demo-native -h' for the accepted flags"},
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureLogs(t)
			if code := runDemo(tc.args); code != 2 {
				t.Fatalf("exit=%d", code)
			}
			record := findRecord(t, jsonRecords(t, logs.Bytes()), "command_invalid")
			if record["level"] != "ERROR" || record["command"] != "demo-native" || record["reason"] != tc.reason || record["detail"] != tc.detail {
				t.Fatalf("record=%v", record)
			}
			if strings.Contains(logs.String(), "private-operator-text") {
				t.Fatal("operator flag text was echoed")
			}
		})
	}
}

func TestReviewPRReportsFlagErrorsAsCommandInvalid(t *testing.T) {
	for name, tc := range map[string]struct {
		args           []string
		reason, detail string
	}{
		"unknown flag":   {args: []string{"--private-unknown-flag"}, reason: "flag_parse_failed", detail: "the flags could not be parsed; run 'reviewer review-pr -h' for the accepted flags"},
		"missing bucket": {args: []string{"--repo", "acme/widget", "--pr", "1"}, reason: "missing_required_flag", detail: "--bucket is required"},
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureLogs(t)
			if code := runReviewPR(tc.args); code != 2 {
				t.Fatalf("exit=%d", code)
			}
			records := jsonRecords(t, logs.Bytes())
			record := findRecord(t, records, "command_invalid")
			if len(records) != 1 || record["level"] != "ERROR" || record["command"] != "review-pr" || record["reason"] != tc.reason || record["detail"] != tc.detail {
				t.Fatalf("records=%v", records)
			}
			if strings.Contains(logs.String(), "private-unknown-flag") {
				t.Fatal("operator flag text was echoed")
			}
		})
	}
}

func TestParseReviewPROptionsRequiresRepoPRBucket(t *testing.T) {
	if _, err := parseReviewPROptions(nil); err == nil {
		t.Fatal("missing flags were accepted")
	}
	if _, err := parseReviewPROptions([]string{"--repo", "acme/widget", "--pr", "1"}); err == nil {
		t.Fatal("missing bucket was accepted")
	}
	got, err := parseReviewPROptions([]string{"--repo", "acme/widget", "--pr", "12", "--bucket", "mar-dev", "--providers", "codex,grok"})
	if err != nil {
		t.Fatal(err)
	}
	if got.Repository != "acme/widget" || got.PullNumber != 12 || got.Bucket != "mar-dev" {
		t.Fatalf("%+v", got)
	}
	if strings.Join(got.Providers, ",") != "codex,grok" {
		t.Fatalf("providers=%v", got.Providers)
	}
}

func TestParseFinalizeRequiresInput(t *testing.T) {
	logs := captureLogs(t)
	if code := runFinalize(nil); code != 2 {
		t.Fatalf("missing input exit=%d", code)
	}
	record := findRecord(t, jsonRecords(t, logs.Bytes()), "command_invalid")
	if record["level"] != "ERROR" || record["command"] != "finalize" || record["reason"] != "missing_required_flag" || record["detail"] != "--input is required" {
		t.Fatalf("record=%v", record)
	}
}

func TestFinalizeNamesWhyTheRequestCannotBeRead(t *testing.T) {
	dir := t.TempDir()
	unreadable := filepath.Join(dir, "finalize.json")
	if err := os.WriteFile(unreadable, []byte("{}"), 0o000); err != nil {
		t.Fatal(err)
	}
	cases := map[string]struct{ path, reason, detail string }{
		"missing": {filepath.Join(dir, "missing.json"), "request_not_found", "finalization request not found"},
	}
	if os.Geteuid() != 0 {
		cases["unreadable"] = struct{ path, reason, detail string }{unreadable, "request_permission_denied", "finalization request not readable"}
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			logs := captureLogs(t)
			if code := runFinalize([]string{"--input", tc.path}); code != 1 {
				t.Fatalf("exit=%d", code)
			}
			record := findRecord(t, jsonRecords(t, logs.Bytes()), "finalize_failed")
			if record["level"] != "ERROR" || record["reason"] != tc.reason || record["detail"] != tc.detail {
				t.Fatalf("record=%v", record)
			}
		})
	}
}

func TestRunCloudStageRequiresCommandAndRequest(t *testing.T) {
	logs := captureLogs(t)
	if code := runCloudStage(nil, &taskIdentity{read: telemetry.TaskARN}); code != 2 {
		t.Fatalf("missing command exit=%d", code)
	}
	if record := findRecord(t, jsonRecords(t, logs.Bytes()), "stage_command_invalid"); record["level"] != "ERROR" || record["reason"] != "missing_command" {
		t.Fatalf("record=%v", record)
	}
	logs.Reset()
	t.Setenv("MAR_CLOUD_REQUEST", "")
	if code := runCloudStage([]string{"prepare"}, &taskIdentity{read: telemetry.TaskARN}); code != 2 {
		t.Fatalf("missing request exit=%d", code)
	}
	record := findRecord(t, jsonRecords(t, logs.Bytes()), "stage_request_invalid")
	if record["level"] != "ERROR" || record["stage"] != nil || record["detail"] == "" || record["detail"] == "execution failed; inspect correlated stage diagnostics" {
		t.Fatalf("record=%v", record)
	}
	t.Setenv("MAR_CLOUD_REQUEST", `{"run_id":"abcdefghijklmnop"}`)
	if code := runCloudStage([]string{"auth"}, &taskIdentity{read: telemetry.TaskARN}); code != 1 {
		t.Fatalf("invalid auth request exit=%d", code)
	}
	if code := runCloudStage([]string{"fixture-prepare"}, &taskIdentity{read: telemetry.TaskARN}); code != 1 {
		t.Fatalf("invalid fixture request exit=%d", code)
	}
	logs.Reset()
	if code := runCloudStage([]string{"unknown-stage"}, &taskIdentity{read: telemetry.TaskARN}); code != 2 {
		t.Fatalf("unknown command exit=%d", code)
	}
	if record := findRecord(t, jsonRecords(t, logs.Bytes()), "stage_command_invalid"); record["reason"] != "unknown_command" {
		t.Fatalf("record=%v", record)
	}
}

func TestGitHubRepositoryIDUsesCanonicalIdentity(t *testing.T) {
	id, err := githubRepositoryID(context.Background(), "acme", "widget", func(_ context.Context, path string) (int, []byte, error) {
		if path != "repos/acme/widget" {
			t.Fatalf("path=%s", path)
		}
		return 200, []byte(`{"id":42,"full_name":"Acme/Widget"}`), nil
	})
	if err != nil || id != 42 {
		t.Fatalf("id=%d err=%v", id, err)
	}
	if _, err := githubRepositoryID(context.Background(), "acme", "widget", func(context.Context, string) (int, []byte, error) {
		return 404, nil, errors.New("missing")
	}); err == nil || !strings.Contains(err.Error(), "not accessible") {
		t.Fatalf("missing repo: %v", err)
	}
}

func TestHostedAuthProviderUsesCanonicalID(t *testing.T) {
	got, err := hostedAuthProvider(" " + reviewer.Claude + " ")
	if err != nil || got != reviewer.Claude {
		t.Fatalf("got=%q err=%v", got, err)
	}
	if _, err := hostedAuthProvider(""); err == nil {
		t.Fatal("empty provider was accepted")
	}
	if _, err := hostedAuthProvider("not-a-provider"); err == nil {
		t.Fatal("unknown provider was accepted")
	}
}

func TestWriteStatusKeepsSafeNativeProcessMetadata(t *testing.T) {
	path := filepath.Join(t.TempDir(), "status.json")
	exitCode := 2
	writeStatus(path, "review", &reviewer.Error{
		Provider:       reviewer.Codex,
		Classification: reviewer.NativeFailed,
		Phase:          "exec-review",
		Message:        "native process exited nonzero",
		ExitCode:       &exitCode,
		Signal:         "killed",
	})
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var status reviewStatus
	if err := json.Unmarshal(raw, &status); err != nil {
		t.Fatal(err)
	}
	if status.ExitCode == nil || *status.ExitCode != 2 || status.Signal != "killed" {
		t.Fatalf("status metadata=%+v", status)
	}
}

func TestWriteStatusUsesSuppliedPhaseForUnclassifiedErrors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "status.json")
	writeStatus(path, "normalize", errors.New("unclassified failure"))
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var status reviewStatus
	if err := json.Unmarshal(raw, &status); err != nil {
		t.Fatal(err)
	}
	if status.Phase != "normalize" || status.Message != "normalize failed" {
		t.Fatalf("unexpected status=%+v", status)
	}
}

func TestStatusWriteFailureIsVisibleWithoutLeakingPrimaryError(t *testing.T) {
	logs := captureLogs(t)
	writeStatus(filepath.Join(t.TempDir(), "missing", "status.json"), "review", errors.New("private raw payload"))
	record := findRecord(t, jsonRecords(t, logs.Bytes()), "reviewer_status_unwritten")
	if record["level"] != "ERROR" || record["reason"] != "write_failed" || record["phase"] != "review" || record["classification"] != "native_failed" ||
		!strings.Contains(record["detail"].(string), "status could not be written") {
		t.Fatalf("record=%v", record)
	}
	if strings.Contains(logs.String(), "private raw payload") {
		t.Fatalf("primary error leaked: %s", logs.String())
	}
}

func TestHostedAuthRejectsMalformedClaudeTokenBeforeAWS(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	previous := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = previous; r.Close() })
	if _, err := w.WriteString("not-a-token\n"); err != nil {
		t.Fatal(err)
	}
	w.Close()
	// An unusable AWS configuration proves the rejection precedes AWS calls:
	// reaching LoadClients would log a different reason.
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(t.TempDir(), "missing"))
	logs := captureLogs(t)
	if code := runHostedAuth([]string{"--provider", reviewer.Claude}); code != 1 {
		t.Fatalf("exit=%d", code)
	}
	records := jsonRecords(t, logctxtest.Without(t, logs.Bytes(), "work_phase"))
	record := findRecord(t, records, "hosted_command_failed")
	if len(records) != 1 || record["level"] != "ERROR" || record["command"] != "hosted-auth" || record["reason"] != "setup_token_invalid" || record["provider"] != reviewer.Claude ||
		!strings.HasPrefix(record["detail"].(string), "the Claude setup token is invalid") {
		t.Fatalf("records=%v", records)
	}
	if strings.Contains(logs.String(), "not-a-token") {
		t.Fatalf("token was logged: %s", logs.String())
	}
}

// A missing required hosted flag is a usage error named before any AWS or
// GitHub call; reaching LoadClients would log hosted_command_failed instead.
func TestHostedCommandsReportMissingRequiredFlagsAsCommandInvalid(t *testing.T) {
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(t.TempDir(), "missing"))
	for _, tc := range []struct {
		name   string
		run    func([]string) int
		args   []string
		detail string
	}{
		{"hosted-start without repo", runHostedStart, []string{"--pr", "1"}, "--repo is required"},
		{"hosted-start without pr", runHostedStart, []string{"--repo", "acme/widget"}, "--pr is required"},
		{"hosted-auth without provider", runHostedAuth, nil, "--provider is required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLogs(t)
			if code := tc.run(tc.args); code != 2 {
				t.Fatalf("exit=%d", code)
			}
			records := jsonRecords(t, logs.Bytes())
			record := findRecord(t, records, "command_invalid")
			if len(records) != 1 || record["level"] != "ERROR" || record["reason"] != "missing_required_flag" || record["detail"] != tc.detail {
				t.Fatalf("records=%v", records)
			}
		})
	}
}

// Stored settings that enable more reviewers than the limit fail hosted-start
// with its own reason and the MAR-authored limit message, before any AWS call:
// the empty Clients would panic on first use.
func TestHostedStartRefusesTooManyReviewersWithTheLimitMessage(t *testing.T) {
	d := reviewsettings.Empty()
	d.Defaults.Instances = []reviewsettings.Instance{}
	for i := 0; i <= reviewsettings.MaxEnabledReviewers; i++ {
		d.Defaults.Instances = append(d.Defaults.Instances, reviewsettings.Instance{ID: fmt.Sprintf("codex-%d", i), Label: "Codex", Provider: reviewer.Codex, Reviewer: reviewsettings.Reviewer{Enabled: true, Selection: reviewsettings.Selection{Model: "gpt-5.5", Reasoning: "high"}}})
	}
	snapshot, err := d.Resolve(42)
	if err != nil {
		t.Fatal(err)
	}
	logs := captureLogs(t)
	var stdout bytes.Buffer
	code := startHostedReview(context.Background(), hosted.Clients{}, hosted.Outputs{StateMachineArn: "arn:live", Bucket: "mar-dev-bucket"},
		hosted.StartOptions{Settings: &snapshot, Repository: "acme/widget", PullNumber: 7, Bucket: "mar-dev-bucket", Stdout: &stdout})
	if code != 1 || stdout.Len() != 0 {
		t.Fatalf("exit=%d stdout=%q", code, stdout.String())
	}
	records := jsonRecords(t, logs.Bytes())
	record := findRecord(t, records, "hosted_command_failed")
	if len(records) != 1 || record["level"] != "ERROR" || record["command"] != "hosted-start" || record["reason"] != "too_many_reviewers" ||
		record["max_enabled_reviewers"] != float64(reviewsettings.MaxEnabledReviewers) ||
		record["detail"] != "11 reviewers are enabled, but at most 10 reviewers can be enabled per repository; disable or remove reviewers in review settings" {
		t.Fatalf("records=%v", records)
	}
}

// A start failure after the run ID is minted is logged with that run ID, so
// the operator can join it with the run's service failure records.
func TestHostedStartFailureCarriesTheMintedRunID(t *testing.T) {
	logs := captureLogs(t)
	var stdout bytes.Buffer
	// No deployment snapshot parameter: Start fails after minting the run ID
	// and before any AWS call.
	code := startHostedReview(context.Background(), hosted.Clients{}, hosted.Outputs{StateMachineArn: "arn:live", Bucket: "mar-dev-bucket"},
		hosted.StartOptions{Repository: "acme/widget", PullNumber: 7, Bucket: "mar-dev-bucket", Stdout: &stdout})
	if code != 1 {
		t.Fatalf("exit=%d", code)
	}
	records := jsonRecords(t, logs.Bytes())
	record := findRecord(t, records, "hosted_command_failed")
	runID, _ := record["run_id"].(string)
	if len(records) != 1 || record["reason"] != "start_failed" || !artifacts.ValidID(runID) ||
		record["detail"] != "hosted deployment snapshot parameter is missing" {
		t.Fatalf("records=%v", records)
	}
}

func TestHostedAuthRejectsUnknownProviderAsStructuredRecord(t *testing.T) {
	logs := captureLogs(t)
	if code := runHostedAuth([]string{"--provider", "private-provider-text"}); code != 2 {
		t.Fatalf("exit=%d", code)
	}
	// An invalid --provider value is a command-line error, reported like any
	// other invalid flag.
	records := jsonRecords(t, logs.Bytes())
	record := findRecord(t, records, "command_invalid")
	if len(records) != 1 || record["level"] != "ERROR" || record["command"] != "hosted-auth" || record["reason"] != "invalid_flags" ||
		record["detail"] != "provider selection names an unknown provider; use codex, claude, antigravity, grok, muse" {
		t.Fatalf("records=%v", records)
	}
	if strings.Contains(logs.String(), "private-provider-text") {
		t.Fatal("operator text was logged")
	}
}

func TestAuthStartedIsOneStructuredRecord(t *testing.T) {
	logs := captureLogs(t)
	authStarted(context.Background(), reviewer.Codex, "0123456789abcdef", "arn:aws:ecs:us-east-1:123456789012:task/mar/abc")
	records := jsonRecords(t, logs.Bytes())
	if len(records) != 1 {
		t.Fatalf("records=%v", records)
	}
	record := records[0]
	if record["level"] != "INFO" || record["msg"] != "hosted_auth_started" || record["provider"] != reviewer.Codex || record["attempt_id"] != "0123456789abcdef" || record["task_arn"] != "arn:aws:ecs:us-east-1:123456789012:task/mar/abc" {
		t.Fatalf("record=%v", record)
	}
}

type fixtureSFN struct {
	hosted.SFNAPI
	out *sfn.DescribeExecutionOutput
	err error
}

func (f fixtureSFN) DescribeExecution(context.Context, *sfn.DescribeExecutionInput, ...func(*sfn.Options)) (*sfn.DescribeExecutionOutput, error) {
	return f.out, f.err
}

func execution(status sfntypes.ExecutionStatus, errorName string) fixtureSFN {
	return fixtureSFN{out: &sfn.DescribeExecutionOutput{Status: status, Error: aws.String(errorName), Cause: aws.String(`{"raw":"private task cause"}`)}}
}

func TestFixtureVerdictRequiresVerifiedArtifacts(t *testing.T) {
	started := hosted.Started{ARN: "arn:aws:states:us-east-1:123456789012:execution:fixture:abcdefghijklmnop", RunID: "abcdefghijklmnop", Fixture: true}
	cases := []struct {
		name       string
		api        fixtureSFN
		expect     bool
		verifyErr  error
		wantCode   int
		wantVerify bool
		wantLines  []string
		wantReason string
	}{
		{name: "succeeded and verified", api: execution(sfntypes.ExecutionStatusSucceeded, ""), wantCode: 0, wantVerify: true,
			wantLines: []string{"fixture status: SUCCEEDED error: none execution: " + started.ARN, "fixture verified"}},
		{name: "succeeded but artifacts disagree", api: execution(sfntypes.ExecutionStatusSucceeded, ""), verifyErr: failure.New("fixture normalization failed"), wantCode: 1, wantVerify: true,
			wantLines: []string{"fixture status: SUCCEEDED", "fixture verification failed: fixture normalization failed"}, wantReason: "verification_failed"},
		{name: "failed shows the terminal error", api: execution(sfntypes.ExecutionStatusFailed, "finalizer_failed"), wantCode: 1,
			wantLines: []string{"fixture status: FAILED error: finalizer_failed execution: " + started.ARN}, wantReason: "execution_failed"},
		{name: "unreconciled failure proved", api: execution(sfntypes.ExecutionStatusFailed, "provider_reconciliation_failed"), expect: true, wantCode: 0, wantVerify: true,
			wantLines: []string{"fixture status: FAILED error: provider_reconciliation_failed", "proved unreconciled-failure aggregation"}},
		{name: "unreconciled failure proved but a sibling is missing", api: execution(sfntypes.ExecutionStatusFailed, "provider_reconciliation_failed"), expect: true, verifyErr: failure.New("fixture provider manifest is missing: codex"), wantCode: 1, wantVerify: true,
			wantLines: []string{"fixture verification failed: fixture provider manifest is missing: codex"}, wantReason: "verification_failed"},
		{name: "a different failure does not prove unreconciled aggregation", api: execution(sfntypes.ExecutionStatusFailed, "finalizer_failed"), expect: true, wantCode: 1,
			wantLines: []string{"fixture status: FAILED error: finalizer_failed", "unreconciled-failure aggregation was not proved"}, wantReason: "unreconciled_failure_not_proved"},
		{name: "unobserved execution", api: fixtureSFN{err: errors.New("describe failed")}, wantCode: 1,
			wantLines: []string{"fixture execution could not be observed to completion"}, wantReason: "execution_unobserved"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLogs(t)
			verified := false
			verify := func(context.Context, hosted.WaitResult) error {
				verified = true
				return tc.verifyErr
			}
			var out bytes.Buffer
			code := fixtureVerdict(context.Background(), tc.api, verify, started, tc.expect, &out)
			if code != tc.wantCode || verified != tc.wantVerify {
				t.Fatalf("code=%d verified=%t out=%s", code, verified, out.String())
			}
			for _, want := range tc.wantLines {
				if !strings.Contains(out.String(), want) {
					t.Fatalf("missing %q in %s", want, out.String())
				}
			}
			if strings.Contains(out.String()+logs.String(), "private task cause") {
				t.Fatal("Step Functions cause was printed")
			}
			if tc.wantReason != "" {
				record := findRecord(t, jsonRecords(t, logs.Bytes()), "hosted_fixture_failed")
				if record["level"] != "ERROR" || record["reason"] != tc.wantReason || record["execution_arn"] != started.ARN || record["run_id"] != started.RunID {
					t.Fatalf("record=%v", record)
				}
			}
		})
	}
}

func TestFixtureVerdictUsesCommittedArtifactVerification(t *testing.T) {
	// The production verifier refuses a proved unreconciled failure whose
	// sibling manifests cannot be read.
	started := hosted.Started{ARN: "arn:aws:states:us-east-1:123456789012:execution:fixture:abcdefghijklmnop", RunID: "abcdefghijklmnop", Bucket: "mar-dev-bucket", NormalizationAttemptID: "normattempt00001", Fixture: true,
		Providers: []cloudstage.ProviderWork{{Provider: reviewer.Codex, ReviewerID: reviewer.Codex, ProviderAttemptID: "codexattempt0001", ProductOutcome: "success"}, {Provider: reviewer.Grok, ReviewerID: reviewer.Grok, ProviderAttemptID: "grokattempt00001", ProductOutcome: "uncommitted"}}}
	opts := hosted.StartOptions{Fixture: true, ExpectUnreconciledFailure: true}
	verify := func(ctx context.Context, result hosted.WaitResult) error {
		return hosted.VerifyFixture(ctx, emptyStore{}, started, result, opts)
	}
	var out bytes.Buffer
	captureLogs(t)
	if code := fixtureVerdict(context.Background(), execution(sfntypes.ExecutionStatusFailed, "provider_reconciliation_failed"), verify, started, true, &out); code != 1 {
		t.Fatalf("missing sibling manifest passed: %s", out.String())
	}
	if !strings.Contains(out.String(), "fixture verification failed: fixture provider manifest") || !strings.Contains(out.String(), reviewer.Codex) {
		t.Fatalf("out=%s", out.String())
	}
}

// emptyStore holds no objects; every read fails.
type emptyStore struct{}

func (emptyStore) HeadBucket(context.Context, string) error { return nil }
func (emptyStore) PutImmutable(context.Context, string, string, io.Reader, int64, string, string) error {
	return errors.New("read-only store")
}
func (emptyStore) GetVerified(context.Context, string, string, io.Writer, int64, string) error {
	return errors.New("object not found")
}
func (emptyStore) GetExact(context.Context, string, string, io.Writer, int64) (int64, string, error) {
	return 0, "", errors.New("object not found")
}

// manifestStore serves committed manifests by exact key.
type manifestStore struct {
	emptyStore
	objects map[string][]byte
}

// absentObject is an authoritative S3 miss. A plain "object not found" is not:
// artifacts.IsNotFound accepts only NoSuchKey/NotFound or HTTP 404.
type absentObject struct{}

func (absentObject) Error() string       { return "NoSuchKey" }
func (absentObject) HTTPStatusCode() int { return 404 }

func (s manifestStore) GetExact(_ context.Context, _ string, key string, dest io.Writer, _ int64) (int64, string, error) {
	raw, ok := s.objects[key]
	if !ok {
		return 0, "", absentObject{}
	}
	_, _ = dest.Write(raw)
	size, sum := artifacts.HashBytes(raw)
	return size, sum, nil
}

// PR 31 runs SUCCEEDED, but the Codex review and every extraction hit the
// Codex usage limit and no review was published. As a readiness canary,
// hosted-start must fail and name the committed failures.
func TestReviewVerdictRequiresCommittedReviewSuccess(t *testing.T) {
	started := hosted.Started{ARN: "arn:aws:states:us-east-1:123456789012:execution:live:abcdefghijklmnop", RunID: "abcdefghijklmnop", Bucket: "mar-dev-bucket", NormalizationAttemptID: "normattempt00001",
		Providers: []cloudstage.ProviderWork{{Provider: reviewer.Codex, ReviewerID: reviewer.Codex, ProviderAttemptID: "codexattempt0001"}, {Provider: reviewer.Claude, ReviewerID: "claude-low", ProviderAttemptID: "claudeattempt001"}}}
	digest := strings.Repeat("a", 64)
	commit := func(objects map[string][]byte, path string, value any) {
		raw, _ := json.Marshal(value)
		key, err := artifacts.RunKey(started.RunID, path)
		if err != nil {
			t.Fatal(err)
		}
		objects[key] = raw
	}
	attempt := func(work cloudstage.ProviderWork, class reviewer.Classification, detail string) manifests.ProviderAttempt {
		m := manifests.ProviderAttempt{SchemaVersion: manifests.ProviderAttemptSchema, RunID: started.RunID, ReviewerID: work.ReviewerID, ProviderAttemptID: work.ProviderAttemptID, Provider: work.Provider,
			Input: manifests.InputIdentity{RunManifestPath: "run-manifest.json", RunManifestSHA256: digest, RunManifestSizeBytes: 10},
			Model: "m", Reasoning: "r", Outcome: "failed", Classification: string(class), Failure: detail, StartedAt: "2026-09-26T12:38:12Z", CompletedAt: "2026-09-26T12:38:17Z", ElapsedMS: 4529}
		if class == reviewer.Success {
			m.Outcome = "success"
			m.NativeOutput = &manifests.RetainedObject{Path: "native-output", SizeBytes: 10, SHA256: digest}
		}
		return m
	}
	for _, tc := range []struct {
		name       string
		codex      reviewer.Classification
		norm       bool
		wantCode   int
		wantLines  []string
		wantReason string
	}{
		{name: "pr31 usage limit", codex: reviewer.UsageLimit, norm: true, wantCode: 1, wantReason: "review_incomplete", wantLines: []string{
			"review status: SUCCEEDED",
			"codex: usage_limit — codex exec-review: usage_limit: subscription usage limit was reached (exit code 1)",
			"claude-low: success",
			"normalization: usage_limit",
			"hosted review incomplete: codex usage_limit, normalization usage_limit",
		}},
		{name: "missing normalization record", codex: reviewer.Success, wantCode: 1, wantReason: "verification_failed", wantLines: []string{"review verification failed: normalization manifest is missing"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			objects := map[string][]byte{}
			detail := ""
			if tc.codex != reviewer.Success {
				detail = "codex exec-review: usage_limit: subscription usage limit was reached (exit code 1)"
			}
			commit(objects, manifests.ProviderAttemptPath(reviewer.Codex, "codexattempt0001"), attempt(started.Providers[0], tc.codex, detail))
			commit(objects, manifests.ProviderAttemptPath(reviewer.Claude, "claudeattempt001"), attempt(started.Providers[1], reviewer.Success, ""))
			if tc.norm {
				commit(objects, manifests.NormalizationAttemptPath(started.NormalizationAttemptID), manifests.NormalizationAttempt{Agent: "codex", SchemaVersion: manifests.NormalizationAttemptSchema, RunID: started.RunID, NormalizationAttemptID: started.NormalizationAttemptID,
					Model: "m", Reasoning: "r", Outcome: "failed", Classification: string(reviewer.UsageLimit), StartedAt: "2026-09-26T12:56:24Z", CompletedAt: "2026-09-26T12:56:25Z", ElapsedMS: 688})
			}
			logs := captureLogs(t)
			var out bytes.Buffer
			code := reviewVerdict(context.Background(), execution(sfntypes.ExecutionStatusSucceeded, ""), manifestStore{objects: objects}, started, &out)
			if code != tc.wantCode {
				t.Fatalf("exit=%d out=%s", code, out.String())
			}
			for _, want := range tc.wantLines {
				if !strings.Contains(out.String(), want) {
					t.Fatalf("missing %q in %s", want, out.String())
				}
			}
			record := findRecord(t, jsonRecords(t, logs.Bytes()), "hosted_command_failed")
			if record["reason"] != tc.wantReason || record["command"] != "hosted-start" {
				t.Fatalf("record=%v", record)
			}
		})
	}
}

// Committed canary artifacts are not a Check or a Resume action: the verdict
// says what was verified and sends the operator to confirm the action on
// GitHub, never claiming it is ready.
func TestResumeCanaryVerdictDoesNotClaimTheResumeAction(t *testing.T) {
	started := hosted.Started{ARN: "arn:aws:states:us-east-1:123456789012:execution:canary:abcdefghijklmnop", RunID: "abcdefghijklmnop", Fixture: true}
	for _, tc := range []struct {
		name      string
		verifyErr error
		wantCode  int
	}{{"verified", nil, 0}, {"not verified", failure.New("fixture provider outcome mismatch: codex"), 1}} {
		t.Run(tc.name, func(t *testing.T) {
			captureLogs(t)
			var out bytes.Buffer
			code := resumeCanaryVerdict(context.Background(), execution(sfntypes.ExecutionStatusSucceeded, ""), func(context.Context, hosted.WaitResult) error { return tc.verifyErr }, started, "acme/canary", 5, &out)
			text := out.String()
			if code != tc.wantCode || strings.Contains(strings.ToLower(text), "ready:") || strings.Contains(text, "can choose Resume") {
				t.Fatalf("code=%d out=%s", code, text)
			}
			if confirm := strings.Contains(text, "confirm on GitHub that acme/canary#5 has a Multi-Agent Review Check"); confirm != (tc.wantCode == 0) {
				t.Fatalf("next step shown=%t out=%s", confirm, text)
			}
		})
	}
}

func TestExpiredOriginalExecutionCLIHasNoStageEffects(t *testing.T) {
	bin := buildReviewer(t)
	for _, stage := range []string{"prepare", "review", "extract", "normalize", "finalize", "fixture-prepare"} {
		cmd := exec.Command(bin, "cloud-stage", stage)
		// Even a fresh/extended caller field cannot replace the host-only bound.
		cmd.Env = append(os.Environ(), `MAR_CLOUD_REQUEST={"execution_deadline":"2099-01-01T00:00:00Z"}`, "MAR_EXECUTION_DEADLINE="+time.Now().Add(-time.Minute).Format(time.RFC3339Nano), "MAR_ECS_COMPLETION_DEADLINE="+time.Now().Add(-time.Minute).Format(time.RFC3339Nano), "MAR_ECS_COMPLETION_TOKEN=PRIVATE_SYNTHETIC_TOKEN", "MAR_ECS_COMPLETION_BROKER=broker", "AWS_EC2_METADATA_DISABLED=true", "ECS_CONTAINER_METADATA_URI_V4=")
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if err := cmd.Run(); err == nil {
			t.Fatalf("%s expired execution succeeded", stage)
		}
		var out cloudstage.Outcome
		if err := json.Unmarshal(stdout.Bytes(), &out); err != nil || out.Classification != "timed_out" || out.Phase != "execution_deadline" || out.Status != stage+"_failed" {
			t.Fatalf("%s outcome=%s error=%v", stage, stdout.Bytes(), err)
		}
		// No stage decoder, store initialization, timing write, native launch,
		// token mint, database, or publication path ran; only boundary diagnostics.
		for _, line := range bytes.Split(bytes.TrimSpace(stderr.Bytes()), []byte("\n")) {
			var record map[string]any
			if json.Unmarshal(line, &record) == nil && (record["msg"] == "work_phase" || record["msg"] == "task_resource_usage_unavailable" && record["reason"] == "metadata_endpoint_unavailable" && record["level"] == "INFO" ||
				record["msg"] == "heartbeat" && record["sequence"] == float64(1) && record["level"] == "INFO") {
				continue
			}
			if json.Unmarshal(line, &record) != nil || record["msg"] != "stage_failure" || record["phase"] != "execution_deadline" {
				t.Fatalf("%s unexpected effect/log: %s", stage, line)
			}
		}
	}
}

func TestInvalidOriginalExecutionCLIHasNoStageEffects(t *testing.T) {
	bin := buildReviewer(t)
	for _, stage := range []string{"prepare", "review", "extract", "normalize", "finalize", "fixture-prepare"} {
		for _, value := range []string{
			time.Now().Add(time.Hour + 10*time.Second).Format(time.RFC3339Nano),
			"3000-01-01T00:00:00Z",
			"invalid",
		} {
			cmd := exec.Command(bin, "cloud-stage", stage)
			cmd.Env = append(os.Environ(), `MAR_CLOUD_REQUEST={"execution_deadline":"2099-01-01T00:00:00Z"}`,
				"MAR_EXECUTION_DEADLINE="+value, "AWS_EC2_METADATA_DISABLED=true", "ECS_CONTAINER_METADATA_URI_V4=")
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			if err := cmd.Run(); err == nil {
				t.Fatalf("%s invalid deadline %s succeeded", stage, value)
			}
			var out cloudstage.Outcome
			if err := json.Unmarshal(stdout.Bytes(), &out); err != nil || out.Classification != "invalid_request" || out.Phase != "execution_deadline" || out.Status != stage+"_failed" {
				t.Fatalf("%s deadline=%s outcome=%s error=%v", stage, value, stdout.Bytes(), err)
			}
			for _, line := range bytes.Split(bytes.TrimSpace(stderr.Bytes()), []byte("\n")) {
				var record map[string]any
				if json.Unmarshal(line, &record) == nil && (record["msg"] == "work_phase" || record["msg"] == "task_resource_usage_unavailable" && record["reason"] == "metadata_endpoint_unavailable" && record["level"] == "INFO" ||
					record["msg"] == "heartbeat" && record["sequence"] == float64(1) && record["level"] == "INFO") {
					continue
				}
				if json.Unmarshal(line, &record) != nil || record["msg"] != "stage_failure" || record["phase"] != "execution_deadline" {
					t.Fatalf("%s unexpected effect/log: %s", stage, line)
				}
			}
		}
	}
}

func TestContainerStartupReadsTaskIdentityOnce(t *testing.T) {
	const arn = "arn:aws:ecs:us-east-1:123456789012:task/cluster/task"
	if command := os.Getenv("MAR_TEST_TASK_COMMAND"); command != "" {
		os.Args = append([]string{"reviewer"}, strings.Fields(command)...)
		reads := 0
		startupFails := os.Getenv("MAR_TEST_TASK_STARTUP_FAILS") != ""
		exit := runMain(func(context.Context) (string, error) {
			reads++
			if startupFails && reads == 1 {
				return "", errors.New("metadata endpoint unavailable")
			}
			return arn, nil
		})
		// A wrong read count gets its own exit code, which no command uses.
		if want := os.Getenv("MAR_TEST_TASK_READS"); strconv.Itoa(reads) != want {
			fmt.Fprintf(os.Stderr, "task identity read %d times, want %s\n", reads, want)
			os.Exit(97)
		}
		os.Exit(exit)
	}
	// The sign-in stage logs its task identity too. Its request is valid. It
	// reuses a successful startup read; after a failed one it reads again.
	auth := `{"provider":"codex","attempt_id":"aaaaaaaaaaaaaaaa","handoff_id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","checkpoint_parameter":"/multi-agent-reviewer/auth-handoff/test/checkpoint"}`
	for _, tc := range []struct {
		name, command, component, request string
		startupFails                      bool
		exit                              int
	}{
		{"review", "cloud-stage review", "review", "", false, 2},
		{"auth", "cloud-stage auth", "auth", auth, false, 1},
		{"auth after failed startup read", "cloud-stage auth", "auth", auth, true, 1},
		{"lifecycle-sql", "lifecycle-sql", "lifecycle-sql", "", false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestContainerStartupReadsTaskIdentityOnce$")
			reads, failing := "1", ""
			if tc.startupFails {
				reads, failing = "2", "1"
			}
			cmd.Env = append(os.Environ(), "MAR_TEST_TASK_COMMAND="+tc.command, "MAR_CLOUD_REQUEST="+tc.request,
				"MAR_TEST_TASK_READS="+reads, "MAR_TEST_TASK_STARTUP_FAILS="+failing,
				"ECS_CONTAINER_METADATA_URI_V4=http://127.0.0.1/metadata", "MAR_ECS_COMPLETION_TOKEN=", "MAR_ECS_COMPLETION_BROKER=",
				"AWS_CONFIG_FILE=/dev/null", "AWS_SHARED_CREDENTIALS_FILE=/dev/null", "AWS_PROFILE=absent", "AWS_EC2_METADATA_DISABLED=true")
			stdout, err := cmd.Output()
			exit, ok := err.(*exec.ExitError)
			if !ok || exit.ExitCode() != tc.exit || len(stdout) != 0 && tc.component != "auth" {
				t.Fatalf("unexpected command result (want exit %d): %q %v %s", tc.exit, stdout, err, exitStderr(err))
			}
			lines := logctxtest.Lines(t, exit.Stderr)
			logctxtest.RequireCommon(t, lines, tc.component)
			// Every line carries the ARN once a read has found it: from startup,
			// or after a failed startup read from the sign-in read onward.
			// Before that no line carries any task_arn.
			entered, warnings := !tc.startupFails, 0
			for _, line := range lines {
				// Only the startup phase precedes the metadata read. The existing
				// sign-in task_entered stays after it and carries the task ARN.
				if line["msg"] == "work_phase" && line["operation"] == "task_start" {
					if line["task_arn"] != nil {
						t.Errorf("task ARN was logged before metadata resolved: %v", line)
					}
					continue
				}
				entered = entered || line["msg"] == "provider_auth_progress"
				got, present := line["task_arn"]
				if entered && got != arn || !entered && present {
					t.Errorf("task_arn=%v present=%v (known=%v): %v", got, present, entered, line)
				}
				if line["msg"] == "task_identity_unavailable" {
					warnings++
				}
				if line["msg"] == "auth_task_identity_unavailable" {
					t.Errorf("sign-in identity was unavailable: %v", line)
				}
			}
			if tc.component == "auth" && !slices.ContainsFunc(lines, func(line map[string]any) bool { return line["msg"] == "provider_auth_progress" }) {
				t.Fatalf("sign-in stage did not start: %v", lines)
			}
			if want := map[bool]int{false: 0, true: 1}[tc.startupFails]; warnings != want {
				t.Fatalf("task_identity_unavailable written %d times, want %d: %v", warnings, want, lines)
			}
		})
	}
}

// The container's one task identity reader keeps the first successful read:
// later callers (sign-in, completion) never repeat it, and process lines from
// then on carry the ARN if screened, even when the startup read failed.
func TestTaskIdentityKeepsFirstSuccessfulRead(t *testing.T) {
	for _, tc := range []struct {
		name, arn string
		logged    bool
	}{
		{"canonical", "arn:aws:ecs:us-east-1:123456789012:task/cluster/task", true},
		{"malformed", "arn:aws:ecs:us-east-1:123456789012:task/PRIVATE_TASK", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLogs(t)
			reads := 0
			identity := &taskIdentity{read: func(context.Context) (string, error) {
				reads++
				if reads == 1 {
					return "", errors.New("metadata endpoint unavailable")
				}
				return tc.arn, nil
			}}
			if got, err := identity.Read(context.Background()); err == nil || got != "" {
				t.Fatalf("failed read returned %q, %v", got, err)
			}
			slog.Info("before")
			for range 2 {
				if got, err := identity.Read(context.Background()); err != nil || got != tc.arn {
					t.Fatalf("read returned %q, %v", got, err)
				}
			}
			slog.Info("after")
			if reads != 2 {
				t.Fatalf("metadata read %d times, want 2", reads)
			}
			lines := logctxtest.Lines(t, logs.Bytes())
			_, before := lines[0]["task_arn"]
			got, after := lines[1]["task_arn"]
			if before || after != tc.logged || after && got != tc.arn || !tc.logged && strings.Contains(logs.String(), tc.arn) {
				t.Fatalf("unexpected task ARN in process logs: %v", lines)
			}
		})
	}
}

func exitStderr(err error) []byte {
	if exit, ok := err.(*exec.ExitError); ok {
		return exit.Stderr
	}
	return nil
}

func TestCloudStageStopsChildAtSignalOrOriginalDeadline(t *testing.T) {
	const helper = "MAR_TEST_CHILD_STOP_READY"
	if ready := os.Getenv(helper); ready != "" {
		cloudStages["fixture"] = func(ctx context.Context, _ []byte, _ cloudstage.Host) (cloudstage.Outcome, error) {
			result, err := (reviewer.NativeRunner{}).Run(ctx, reviewer.ProcessSpec{
				Path: "/bin/sh",
				Args: []string{"-c", `trap 'exit 42' TERM; : > "$1"; while :; do sleep 1; done`, "sh", ready},
			})
			return cloudstage.Outcome{Stage: "fixture", Status: "fixture_failed", ExitCode: &result.ExitCode}, err
		}
		os.Args = []string{os.Args[0], "cloud-stage", "fixture"}
		main()
		return
	}
	for _, reason := range []string{"task_canceled", "execution_deadline"} {
		t.Run(reason, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			ready := filepath.Join(t.TempDir(), "child.ready")
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestCloudStageStopsChildAtSignalOrOriginalDeadline$")
			deadline := time.Now().Add(time.Minute)
			if reason == "execution_deadline" {
				deadline = time.Now().Add(2 * time.Second)
			}
			cmd.Env = append(os.Environ(), helper+"="+ready, `MAR_CLOUD_REQUEST={"run_id":"abcdefghijklmnop"}`,
				"MAR_LIFECYCLE_TABLE=", "ECS_CONTAINER_METADATA_URI_V4=", "MAR_EXECUTION_DEADLINE="+deadline.Format(time.RFC3339Nano),
				ecscompletion.TokenEnv+"=", ecscompletion.BrokerEnv+"=")
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			if reason == "task_canceled" {
				ticker := time.NewTicker(5 * time.Millisecond)
				defer ticker.Stop()
				readyDeadline := time.Now().Add(4 * time.Second)
				for {
					if _, err := os.Stat(ready); err == nil {
						if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
							t.Error(err)
						}
						break
					}
					if time.Now().After(readyDeadline) {
						t.Error("native child never started")
						cancel()
						break
					}
					<-ticker.C
				}
			}
			var exit *exec.ExitError
			if err := cmd.Wait(); !errors.As(err, &exit) || exit.ExitCode() != 1 || ctx.Err() != nil {
				t.Fatalf("stage did not preserve its failure exit: %v, stderr=%s", err, &stderr)
			}
			var outcome cloudstage.Outcome
			if err := json.Unmarshal(stdout.Bytes(), &outcome); err != nil || outcome.Status != "fixture_failed" ||
				outcome.ExitCode == nil || *outcome.ExitCode != 42 {
				t.Fatalf("child did not exit from TERM or changed outcome: %v, %s", err, &stdout)
			}
			stop := findRecord(t, logctxtest.Lines(t, stderr.Bytes()), "stop_requested")
			if stop["component"] != "fixture" || stop["level"] != "WARN" || stop["reason"] != reason ||
				stop["target"] != "native_process" || stop["output_saved"] != nil || stop["target_task_arn"] != nil {
				t.Fatalf("wrong stop diagnostics: %v", stop)
			}
		})
	}
}

func TestTaskStartSurvivesSIGKILL(t *testing.T) {
	if endpoint := os.Getenv("MAR_TEST_BLOCK_TASK_METADATA"); endpoint != "" {
		os.Args = []string{"reviewer", "cloud-stage", "review"}
		os.Exit(runMain(func(ctx context.Context) (string, error) {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
			if err != nil {
				return "", err
			}
			res, err := http.DefaultClient.Do(req)
			if err == nil {
				res.Body.Close()
			}
			return "", err
		}))
	}
	reached := make(chan struct{})
	release := make(chan struct{})
	metadata := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/metadata/task" {
			t.Errorf("unexpected metadata path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		close(reached)
		<-release
	}))
	defer metadata.Close()
	defer close(release)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestTaskStartSurvivesSIGKILL$")
	const execution = "arn:aws:states:us-east-1:123456789012:execution:ReviewMachine:resume-abcdefghijklmnop-2"
	const secret = "ghp_abcdefghijklmnopqrstuvwxyz0123456789"
	const callback = "https://example.invalid/private-callback"
	const content = "sample private review prose"
	request, err := json.Marshal(map[string]string{
		"run_id": "abcdefghijklmnop", "provider": "codex", "reviewer_id": "reviewer-one",
		"provider_attempt_id": "providerattempt1", "task_token": secret, "callback": callback, "review": content,
	})
	if err != nil {
		t.Fatal(err)
	}
	cmd.Env = append(os.Environ(), "MAR_LOG_LEVEL=INFO", "MAR_TEST_BLOCK_TASK_METADATA="+metadata.URL+"/metadata/task",
		"MAR_LIFECYCLE_PARENT="+execution, "MAR_CLOUD_REQUEST="+string(request))
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-reached:
	case <-ctx.Done():
		_ = cmd.Wait()
		t.Fatalf("task did not reach metadata: %s", stderr.Bytes())
	}
	if err := cmd.Process.Kill(); err != nil {
		_ = cmd.Wait()
		t.Fatal(err)
	}
	err = cmd.Wait()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL || stdout.Len() != 0 {
		t.Fatalf("expected killed task before outcome, got %v stdout=%q", err, stdout.Bytes())
	}
	lines := logctxtest.Lines(t, stderr.Bytes())
	if len(lines) != 1 {
		t.Fatalf("expected only the entry before metadata, got %v", lines)
	}
	logctxtest.RequireCommon(t, lines, "review")
	for field, want := range map[string]any{"msg": "work_phase", "level": "INFO", "operation": "task_start",
		"run_id": "abcdefghijklmnop", "generation": float64(2),
		"provider": "codex", "reviewer_id": "reviewer-one", "provider_attempt_id": "providerattempt1"} {
		if lines[0][field] != want {
			t.Errorf("%s=%v, want %v", field, lines[0][field], want)
		}
	}
	if lines[0]["execution_arn"] != nil {
		t.Fatalf("the phase logged a redundant execution ARN: %v", lines[0])
	}
	raw := stderr.String()
	if credential.Contains(stderr.Bytes()) || strings.Contains(raw, secret) || strings.Contains(raw, callback) || strings.Contains(raw, content) {
		t.Fatalf("private data reached the task log: %s", raw)
	}
}

func TestOperatorCommandPhaseDoesNotChangeLegacyComponent(t *testing.T) {
	if mode := os.Getenv("MAR_TEST_OPERATOR_COMPONENT"); mode != "" {
		os.Args = []string{"reviewer", mode}
		if mode == "finalize" {
			os.Args = append(os.Args, "--input", "missing-review-finalize.json")
		} else {
			os.Args = append(os.Args, "--provider", "claude")
		}
		os.Exit(runMain(telemetry.TaskARN))
	}
	for _, test := range []struct{ command, diagnostic string }{
		{"finalize", "finalize_failed"}, {"hosted-auth", "hosted_command_failed"},
	} {
		t.Run(test.command, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestOperatorCommandPhaseDoesNotChangeLegacyComponent$")
			cmd.Dir = t.TempDir()
			cmd.Env = append(os.Environ(), "MAR_TEST_OPERATOR_COMPONENT="+test.command, "MAR_LOG_LEVEL=INFO")
			cmd.Stdin = strings.NewReader("synthetic-invalid-token\n")
			var logs bytes.Buffer
			cmd.Stderr = &logs
			if err := cmd.Run(); err == nil {
				t.Fatal("invalid command input unexpectedly succeeded")
			}
			lines := logctxtest.Lines(t, logs.Bytes())
			logctxtest.RequireCommon(t, lines, "reviewer")
			start := findRecord(t, lines, "work_phase")
			if start["command"] != test.command || start["operation"] != "task_start" {
				t.Fatalf("wrong operator startup phase: %v", start)
			}
			if legacy := findRecord(t, lines, test.diagnostic); legacy["level"] != "ERROR" {
				t.Fatalf("wrong existing command diagnostic: %v", legacy)
			}
		})
	}
}
