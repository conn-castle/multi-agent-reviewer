package containerrun

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// fakeDocker installs a docker stub first on PATH. Each branch is the shell
// body run for that docker subcommand; other subcommands exit 0.
func fakeDocker(t *testing.T, branches map[string]string) {
	t.Helper()
	var script strings.Builder
	script.WriteString("#!/bin/sh\ncmd=\"$1\"\nshift\ncase \"$cmd\" in\n")
	for name, body := range branches {
		script.WriteString("  " + name + ")\n" + body + "\n    ;;\n")
	}
	script.WriteString("  *)\n    exit 0\n    ;;\nesac\n")
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script.String()), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// captureLogs installs the production JSON handler into a buffer.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	previous := slog.Default()
	t.Setenv("MAR_LOG_LEVEL", "DEBUG")
	logctx.Start(&buf, "containerrun")
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &buf
}

func logRecord(t *testing.T, buf *bytes.Buffer, msg string) map[string]any {
	t.Helper()
	for _, line := range bytes.Split(buf.Bytes(), []byte("\n")) {
		var record map[string]any
		if json.Unmarshal(line, &record) == nil && record["msg"] == msg {
			return record
		}
	}
	t.Fatalf("no %s record in %s", msg, buf.String())
	return nil
}

// absentAfterRemoval makes the cleanup confirmation succeed.
const absentAfterRemoval = `    for arg in "$@"; do
      if [ "$arg" = "-f" ]; then exit 1; fi
    done
    echo "Error: No such container: $1" >&2
    exit 1`

func codexJob(t *testing.T) Job {
	t.Helper()
	root := t.TempDir()
	auth := filepath.Join(root, ".mar-auth", "codex")
	if err := os.MkdirAll(auth, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(auth, "auth.json"), []byte(`{"auth_mode":"test"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(root, "providers", reviewer.Codex, "output")
	if err := os.MkdirAll(output, 0o755); err != nil {
		t.Fatal(err)
	}
	return Job{Provider: reviewer.Codex, Name: "mar-pr-test-codex", Auth: auth, OutputDir: output}
}

func TestRunClassifiesDockerWaitFailureAsLaunchFailure(t *testing.T) {
	for name, tc := range map[string]struct {
		wait    string
		message string
		reason  string
	}{
		"wait cli exits nonzero": {wait: "    echo 'daemon text' >&2\n    exit 1", message: "docker wait failed (docker exit 1)", reason: "docker_wait_failed"},
		"wait output not a code": {wait: "    echo 'unexpected daemon text'\n    exit 0", message: "docker wait returned no exit code", reason: "no_exit_code"},
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureLogs(t)
			fakeDocker(t, map[string]string{"wait": tc.wait, "inspect": absentAfterRemoval})
			_, err := Run(context.Background(), codexJob(t))
			var classified *reviewer.Error
			if !errors.As(err, &classified) || classified.Classification != reviewer.LaunchFailed || classified.Phase != "docker-wait" || classified.Message != tc.message {
				t.Fatalf("err=%#v", err)
			}
			if strings.Contains(err.Error(), "daemon text") || strings.Contains(logs.String(), "daemon text") {
				t.Fatalf("docker text leaked: %v", err)
			}
			if record := logRecord(t, logs, "container_wait_failed"); record["level"] != "ERROR" || record["reason"] != tc.reason || record["provider"] != reviewer.Codex {
				t.Fatalf("record=%v", record)
			}
		})
	}
}

func TestRunLaunchFailureNamesDockerReason(t *testing.T) {
	for reason, stderr := range map[string]string{
		"image_missing":      "Unable to find image 'multi-agent-reviewer-codex:pr1' locally",
		"daemon_unreachable": "Cannot connect to the Docker daemon at unix:///var/run/docker.sock.",
		"name_conflict":      `Conflict. The container name "/mar-pr-test-codex" is already in use`,
		"docker_run_failed":  "some other private daemon text",
	} {
		t.Run(reason, func(t *testing.T) {
			logs := captureLogs(t)
			fakeDocker(t, map[string]string{
				"run":     "    echo \"" + strings.ReplaceAll(stderr, `"`, `\"`) + "\" >&2\n    exit 125",
				"inspect": absentAfterRemoval,
			})
			_, err := Run(context.Background(), codexJob(t))
			var classified *reviewer.Error
			if !errors.As(err, &classified) || classified.Classification != reviewer.LaunchFailed || classified.Phase != "docker-run" {
				t.Fatalf("err=%#v", err)
			}
			if want := "provider container could not start (" + reason + ", docker exit 125)"; classified.Message != want {
				t.Fatalf("message=%q want %q", classified.Message, want)
			}
			if strings.Contains(err.Error(), "private daemon text") {
				t.Fatal("docker output leaked into the error")
			}
			record := logRecord(t, logs, "container_launch_failed")
			if record["level"] != "ERROR" || record["reason"] != reason || record["docker_exit"] != float64(125) || record["provider"] != reviewer.Codex || record["container"] != "mar-pr-test-codex" {
				t.Fatalf("record=%v", record)
			}
		})
	}
}

func TestRunLaunchFailureWithoutDockerCLI(t *testing.T) {
	logs := captureLogs(t)
	job := codexJob(t)
	t.Setenv("PATH", t.TempDir())
	_, err := Run(context.Background(), job)
	var classified *reviewer.Error
	if !errors.As(err, &classified) || classified.Phase != "docker-run" || classified.Message != "provider container could not start (docker_unavailable, docker could not run)" {
		t.Fatalf("err=%#v", err)
	}
	if record := logRecord(t, logs, "container_launch_failed"); record["reason"] != "docker_unavailable" || record["docker_exit"] != float64(-1) {
		t.Fatalf("record=%v", record)
	}
}

func TestRunRetainsContainerLogAndOOMStateOnNonzeroExit(t *testing.T) {
	logs := captureLogs(t)
	fakeDocker(t, map[string]string{
		"wait": "    echo 137",
		"inspect": `    for arg in "$@"; do
      if [ "$arg" = "{{.State.OOMKilled}}|{{.State.ExitCode}}" ]; then echo "true|137"; exit 0; fi
    done
` + absentAfterRemoval,
		"logs": "    echo 'reviewer: panic: runtime error'\n    echo 'fatal error: out of memory' >&2",
	})
	job := codexJob(t)
	_, err := Run(context.Background(), job)
	var exit *ExitError
	if !errors.As(err, &exit) || exit.Code != 137 || !exit.OOMKilled {
		t.Fatalf("err=%#v", err)
	}
	if !strings.Contains(err.Error(), "out of memory") {
		t.Fatalf("error does not name the OOM kill: %v", err)
	}
	logPath := filepath.Join(filepath.Dir(job.OutputDir), "container.log")
	body, readErr := os.ReadFile(logPath)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if !strings.Contains(string(body), "panic: runtime error") || !strings.Contains(string(body), "fatal error: out of memory") {
		t.Fatalf("container log=%q", body)
	}
	if info, _ := os.Stat(logPath); info.Mode().Perm() != 0o600 {
		t.Fatalf("container log mode=%o", info.Mode().Perm())
	}
	record := logRecord(t, logs, "container_exited_without_status")
	if record["level"] != "ERROR" || record["exit_code"] != float64(137) || record["oom_killed"] != true || record["log_path"] != logPath || record["provider"] != reviewer.Codex {
		t.Fatalf("record=%v", record)
	}
}

func TestRunWithholdsCredentialBearingContainerLog(t *testing.T) {
	logs := captureLogs(t)
	fakeDocker(t, map[string]string{
		"wait":    "    echo 1",
		"inspect": absentAfterRemoval,
		"logs":    "    echo 'leaked AKIAABCDEFGHIJKLMNOP'",
	})
	job := codexJob(t)
	if _, err := Run(context.Background(), job); err == nil {
		t.Fatal("nonzero exit succeeded")
	}
	body, err := os.ReadFile(filepath.Join(filepath.Dir(job.OutputDir), "container.log"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), "AKIA") {
		t.Fatal("credential-bearing container log was retained")
	}
	if record := logRecord(t, logs, "container_exited_without_status"); record["log_withheld"] != true {
		t.Fatalf("record=%v", record)
	}
}

func TestRunRetainsNoDockerTextWhenContainerLogIsUnavailable(t *testing.T) {
	logs := captureLogs(t)
	fakeDocker(t, map[string]string{
		"wait":    "    echo 1",
		"inspect": absentAfterRemoval,
		"logs":    "    echo 'Error response from daemon: private daemon text' >&2\n    exit 1",
	})
	job := codexJob(t)
	if _, err := Run(context.Background(), job); err == nil {
		t.Fatal("nonzero exit succeeded")
	}
	if _, err := os.Lstat(filepath.Join(filepath.Dir(job.OutputDir), "container.log")); !os.IsNotExist(err) {
		t.Fatalf("docker's own error text was retained as the container log: %v", err)
	}
	if strings.Contains(logs.String(), "private daemon text") {
		t.Fatal("docker text reached the logs")
	}
	if record := logRecord(t, logs, "container_log_unavailable"); record["level"] != "WARN" || record["reason"] != "docker_logs_failed" || record["docker_exit"] != float64(1) {
		t.Fatalf("record=%v", record)
	}
	if record := logRecord(t, logs, "container_exited_without_status"); record["log_path"] != "" || record["exit_code"] != float64(1) {
		t.Fatalf("record=%v", record)
	}
}

func TestRunDoesNotReportMissingStatusWhenContainerWroteOne(t *testing.T) {
	logs := captureLogs(t)
	fakeDocker(t, map[string]string{"wait": "    echo 1", "inspect": absentAfterRemoval})
	job := codexJob(t)
	if err := os.WriteFile(filepath.Join(job.OutputDir, "status.json"), []byte(`{"classification":"native_failed"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Run(context.Background(), job); err == nil {
		t.Fatal("nonzero exit succeeded")
	}
	if strings.Contains(logs.String(), "container_exited_without_status") {
		t.Fatalf("status-bearing exit was reported as missing status: %s", logs.String())
	}
}

func TestRunReportsUnconfirmedContainerCleanup(t *testing.T) {
	logs := captureLogs(t)
	// inspect succeeds: Docker still lists the container after rm -f.
	fakeDocker(t, map[string]string{"wait": "    exit 1"})
	_, err := Run(context.Background(), codexJob(t))
	if reviewer.Classify(err) != reviewer.LaunchFailed || !strings.Contains(err.Error(), "container cleanup was not confirmed (present)") {
		t.Fatalf("err=%v", err)
	}
	var primary *reviewer.Error
	if !errors.As(err, &primary) || primary.Phase != "docker-wait" {
		t.Fatalf("cleanup replaced the primary failure: %#v", primary)
	}
	record := logRecord(t, logs, "container_cleanup_unconfirmed")
	if record["level"] != "WARN" || record["reason"] != "present" || record["provider"] != reviewer.Codex {
		t.Fatalf("record=%v", record)
	}
}

// Every container failure record carries the caller's run and attempt
// correlation, including records logged after the run context has ended.
func TestContainerFailureRecordsCarryCallerCorrelation(t *testing.T) {
	correlated := func() context.Context {
		return logctx.With(context.Background(), "run_id", "abcdefghijklmnop", "attempt_id", "codexattempt0001")
	}
	assertCorrelated := func(t *testing.T, logs *bytes.Buffer, msg string) {
		t.Helper()
		record := logRecord(t, logs, msg)
		if record["run_id"] != "abcdefghijklmnop" || record["attempt_id"] != "codexattempt0001" || record["provider"] != reviewer.Codex {
			t.Fatalf("%s record lacks correlation: %v", msg, record)
		}
	}
	t.Run("launch and cleanup", func(t *testing.T) {
		logs := captureLogs(t)
		// run fails and Docker still lists the container after rm -f.
		fakeDocker(t, map[string]string{"run": "    exit 125"})
		if _, err := Run(correlated(), codexJob(t)); err == nil {
			t.Fatal("failed launch succeeded")
		}
		assertCorrelated(t, logs, "container_launch_failed")
		assertCorrelated(t, logs, "container_cleanup_unconfirmed")
	})
	t.Run("wait", func(t *testing.T) {
		logs := captureLogs(t)
		fakeDocker(t, map[string]string{"wait": "    exit 1", "inspect": absentAfterRemoval})
		if _, err := Run(correlated(), codexJob(t)); err == nil {
			t.Fatal("failed wait succeeded")
		}
		assertCorrelated(t, logs, "container_wait_failed")
	})
	t.Run("exit without status", func(t *testing.T) {
		logs := captureLogs(t)
		fakeDocker(t, map[string]string{"wait": "    echo 2", "inspect": absentAfterRemoval, "logs": "    exit 1"})
		if _, err := Run(correlated(), codexJob(t)); err == nil {
			t.Fatal("nonzero exit succeeded")
		}
		assertCorrelated(t, logs, "container_exited_without_status")
		assertCorrelated(t, logs, "container_log_unavailable")
	})
	t.Run("image build", func(t *testing.T) {
		logs := captureLogs(t)
		fakeDocker(t, map[string]string{"build": "    exit 3"})
		if err := BuildImages(logctx.With(context.Background(), "run_id", "abcdefghijklmnop"), t.TempDir(), t.TempDir(), []string{reviewer.Grok}); err == nil {
			t.Fatal("failed build succeeded")
		}
		if record := logRecord(t, logs, "image_build_failed"); record["run_id"] != "abcdefghijklmnop" {
			t.Fatalf("record=%v", record)
		}
	})
}

func TestStopAndRemoveReportsInspectFailure(t *testing.T) {
	fakeDocker(t, map[string]string{"inspect": "    echo 'Cannot connect to the Docker daemon' >&2\n    exit 1"})
	var cleanup *CleanupError
	if err := StopAndRemove(context.Background(), "mar-pr-test-codex"); !errors.As(err, &cleanup) || cleanup.Reason != "inspect_failed" {
		t.Fatalf("err=%v", err)
	}
	fakeDocker(t, map[string]string{"inspect": absentAfterRemoval})
	if err := StopAndRemove(context.Background(), "mar-pr-test-codex"); err != nil {
		t.Fatalf("confirmed removal err=%v", err)
	}
}

func TestBuildImagesRetainsOutputOutsideTheError(t *testing.T) {
	logs := captureLogs(t)
	fakeDocker(t, map[string]string{"build": "    echo 'step 3/9: private build output'\n    exit 3"})
	logDir := t.TempDir()
	err := BuildImages(context.Background(), t.TempDir(), logDir, []string{reviewer.Grok})
	path := filepath.Join(logDir, "image-build-grok.log")
	if err == nil || err.Error() != "build grok image failed (docker exit 3); see "+path {
		t.Fatalf("err=%v", err)
	}
	if reviewer.FailureMessage(err) != err.Error() {
		t.Fatalf("build failure is not MAR-authored: %q", reviewer.FailureMessage(err))
	}
	body, readErr := os.ReadFile(path)
	if readErr != nil || !strings.Contains(string(body), "private build output") {
		t.Fatalf("build log=%q err=%v", body, readErr)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Fatalf("build log mode=%o", info.Mode().Perm())
	}
	record := logRecord(t, logs, "image_build_failed")
	if record["level"] != "ERROR" || record["provider"] != reviewer.Grok || record["docker_exit"] != float64(3) || record["log_path"] != path {
		t.Fatalf("record=%v", record)
	}
}

func TestProjectAntigravitySecretReportsWhyNothingWasProjected(t *testing.T) {
	logs := captureLogs(t)
	projection, err := ProjectAntigravitySecret(context.Background(), t.TempDir())
	if err != nil || projection.Path != "" || projection.Cleanup != nil || projection.Unavailable != "script_missing" {
		t.Fatalf("projection=%+v err=%v", projection, err)
	}
	// The reason is logged by the caller, where the run is known, so the
	// record can be tied to its run and attempt.
	if logs.Len() != 0 {
		t.Fatalf("projection logged without correlation: %s", logs.String())
	}
	projection.LogUnavailable("run_id", "abcdefghijklmnop", "attempt_id", "attempt000000001")
	record := logRecord(t, logs, "antigravity_secret_not_projected")
	if record["level"] != "WARN" || record["reason"] != "script_missing" || record["provider"] != reviewer.Antigravity ||
		record["run_id"] != "abcdefghijklmnop" || record["attempt_id"] != "attempt000000001" || record["exit_code"] != nil {
		t.Fatalf("record=%v", record)
	}
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not available")
	}
	for reason, body := range map[string]string{
		"projection_failed": "import sys\nsys.exit(4)\n",
		"empty_secret":      "import sys\nopen(sys.argv[1], 'w').close()\n",
	} {
		t.Run(reason, func(t *testing.T) {
			logs := captureLogs(t)
			root := t.TempDir()
			if err := os.MkdirAll(filepath.Join(root, "docker"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "docker", "antigravity-project-secret.py"), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
			projection, err := ProjectAntigravitySecret(context.Background(), root)
			if err != nil || projection.Path != "" || projection.Unavailable != reason {
				t.Fatalf("projection=%+v err=%v", projection, err)
			}
			projection.LogUnavailable("run_id", "abcdefghijklmnop")
			record := logRecord(t, logs, "antigravity_secret_not_projected")
			if record["reason"] != reason {
				t.Fatalf("record=%v", record)
			}
			if reason == "projection_failed" && record["exit_code"] != float64(4) {
				t.Fatalf("record=%v", record)
			}
		})
	}
}

func TestSecretProjectionExplainsOnlyAuthenticationFailures(t *testing.T) {
	missing := SecretProjection{Unavailable: "python_missing"}
	authErr := &reviewer.Error{Provider: reviewer.Antigravity, Classification: reviewer.AuthenticationRequired, Phase: "auth", Message: "subscription authentication is required"}
	explained := missing.ExplainAuthFailure(reviewer.Antigravity, authErr)
	if reviewer.Classify(explained) != reviewer.AuthenticationRequired || !strings.Contains(explained.Error(), "antigravity secret was not projected (python_missing)") {
		t.Fatalf("explained=%v", explained)
	}
	if reviewer.FailureMessage(explained) != authErr.Error() {
		t.Fatalf("primary failure replaced: %q", reviewer.FailureMessage(explained))
	}
	nativeErr := &reviewer.Error{Classification: reviewer.NativeFailed}
	if got := missing.ExplainAuthFailure(reviewer.Antigravity, nativeErr); got != error(nativeErr) {
		t.Fatalf("non-auth failure changed: %v", got)
	}
	if got := (SecretProjection{Path: "/secret"}).ExplainAuthFailure(reviewer.Antigravity, authErr); got != error(authErr) {
		t.Fatalf("projected secret changed the failure: %v", got)
	}
	logs := captureLogs(t)
	(SecretProjection{Path: "/secret"}).LogUnavailable("run_id", "abcdefghijklmnop")
	if logs.Len() != 0 {
		t.Fatalf("projected secret logged as unavailable: %s", logs.String())
	}
}

func TestCancelledReviewContainerAllowsCaptureDrain(t *testing.T) {
	job := codexJob(t)
	job.CaptureInvocation = "codexattempt0001"
	stopArgs := filepath.Join(t.TempDir(), "stop-args")
	started := filepath.Join(t.TempDir(), "waiting")
	fakeDocker(t, map[string]string{"inspect": absentAfterRemoval,
		"wait": "touch '" + started + "'\nexec sleep 30",
		"stop": "printf '%s\\n' \"$@\" > '" + stopArgs + "'",
	})
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := Run(ctx, job); done <- err }()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
waitForDocker:
	for {
		select {
		case <-ctx.Done():
			t.Fatal("docker wait did not start")
		case <-tick.C:
			if _, err := os.Stat(started); err == nil {
				break waitForDocker
			}
		}
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled Docker run returned %v", err)
	}
	body, err := os.ReadFile(stopArgs)
	if err != nil || string(body) != "-t\n100\n"+job.Name+"\n" {
		t.Fatalf("docker stop args=%q err=%v", body, err)
	}
}
