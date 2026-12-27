package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/credential"
	"github.com/conn-castle/multi-agent-reviewer/internal/ecscompletion"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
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
			lines := logctxtest.Lines(t, stderr.Bytes())
			logctxtest.RequireCommon(t, lines, stage)
			start := findRecord(t, lines, "work_phase")
			failure := findRecord(t, lines, "stage_failure")
			if start["operation"] != "task_start" || start["run_id"] != "abcdefghijklmnop" ||
				failure["message"] == "" || failure["run_id"] != "abcdefghijklmnop" || failure["level"] != "ERROR" {
				t.Fatalf("startup and failure evidence: %v", lines)
			}
			for _, line := range lines {
				switch line["msg"] {
				case "heartbeat":
					if (stage != "review" && stage != "extract" && stage != "normalize") || line["level"] != "INFO" {
						t.Fatalf("unexpected default heartbeat: %v", line)
					}
				case "stage_timing", "task_resource_usage", "task_resource_usage_unavailable":
					t.Fatalf("removed default log: %v", line)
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
						t.Errorf("unexpected task identity field %s in %v", key, line)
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
				"fixture_debug": "DEBUG", "heartbeat": "DEBUG",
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
	if record["level"] != "ERROR" || record["stage"] != nil || record["detail"] == "" || record["detail"] == "an unexpected error occurred; check the MAR logs for details" {
		t.Fatalf("record=%v", record)
	}
	t.Setenv("MAR_CLOUD_REQUEST", `{"run_id":"abcdefghijklmnop"}`)
	if code := runCloudStage([]string{"auth"}, &taskIdentity{read: telemetry.TaskARN}); code != 1 {
		t.Fatalf("invalid auth request exit=%d", code)
	}
	logs.Reset()
	if code := runCloudStage([]string{"unknown-stage"}, &taskIdentity{read: telemetry.TaskARN}); code != 2 {
		t.Fatalf("unknown command exit=%d", code)
	}
	if record := findRecord(t, jsonRecords(t, logs.Bytes()), "stage_command_invalid"); record["reason"] != "unknown_command" {
		t.Fatalf("record=%v", record)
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

func TestExpiredOriginalExecutionCLIHasNoStageEffects(t *testing.T) {
	bin := buildReviewer(t)
	for _, stage := range []string{"prepare", "review", "extract", "normalize", "finalize"} {
		cmd := exec.Command(bin, "cloud-stage", stage)
		// Even a fresh/extended caller field cannot replace the host-only bound.
		cmd.Env = append(os.Environ(), `MAR_CLOUD_REQUEST={"execution_deadline":"2099-01-01T00:00:00Z"}`, "MAR_EXECUTION_DEADLINE="+time.Now().Add(-time.Minute).Format(time.RFC3339Nano), "MAR_ECS_COMPLETION_DEADLINE="+time.Now().Add(-time.Minute).Format(time.RFC3339Nano), "MAR_ECS_COMPLETION_TOKEN=PRIVATE_SYNTHETIC_TOKEN", "MAR_ECS_COMPLETION_BROKER=broker", "AWS_EC2_METADATA_DISABLED=true", "ECS_CONTAINER_METADATA_URI_V4=", "MAR_LOG_LEVEL=INFO")
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if err := cmd.Run(); err == nil {
			t.Fatalf("%s expired execution succeeded", stage)
		}
		var out cloudstage.Outcome
		if err := json.Unmarshal(stdout.Bytes(), &out); err != nil || out.Classification != "timed_out" || out.Phase != "execution_deadline" || out.Status != stage+"_failed" {
			t.Fatalf("%s outcome=%s error=%v", stage, stdout.Bytes(), err)
		}
		// No stage decoder, store initialization, native launch,
		// token mint, database, or publication path ran; only boundary diagnostics.
		for _, line := range bytes.Split(bytes.TrimSpace(stderr.Bytes()), []byte("\n")) {
			var record map[string]any
			if json.Unmarshal(line, &record) != nil {
				t.Fatalf("%s invalid log: %s", stage, line)
			}
			if record["msg"] == "work_phase" || (stage == "review" || stage == "extract" || stage == "normalize") && record["msg"] == "heartbeat" {
				continue
			}
			if record["msg"] != "stage_failure" || record["phase"] != "execution_deadline" {
				t.Fatalf("%s unexpected effect/log: %s", stage, line)
			}
		}
	}
}

func TestInvalidOriginalExecutionCLIHasNoStageEffects(t *testing.T) {
	bin := buildReviewer(t)
	for _, stage := range []string{"prepare", "review", "extract", "normalize", "finalize"} {
		for _, value := range []string{
			time.Now().Add(time.Hour + 10*time.Second).Format(time.RFC3339Nano),
			"3000-01-01T00:00:00Z",
			"invalid",
		} {
			cmd := exec.Command(bin, "cloud-stage", stage)
			cmd.Env = append(os.Environ(), `MAR_CLOUD_REQUEST={"execution_deadline":"2099-01-01T00:00:00Z"}`,
				"MAR_EXECUTION_DEADLINE="+value, "AWS_EC2_METADATA_DISABLED=true", "ECS_CONTAINER_METADATA_URI_V4=", "MAR_LOG_LEVEL=INFO")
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
				if json.Unmarshal(line, &record) != nil {
					t.Fatalf("%s invalid log: %s", stage, line)
				}
				if record["msg"] == "work_phase" || (stage == "review" || stage == "extract" || stage == "normalize") && record["msg"] == "heartbeat" {
					continue
				}
				if record["msg"] != "stage_failure" || record["phase"] != "execution_deadline" {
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
