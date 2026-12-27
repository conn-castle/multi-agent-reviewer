package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget/logbudgettest"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
	"github.com/conn-castle/multi-agent-reviewer/internal/stageprogress"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

type heartbeatLines chan []byte

func (w heartbeatLines) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte(`"msg":"heartbeat"`)) {
		w <- bytes.Clone(p)
	}
	return len(p), nil
}

func awaitHeartbeatTest[T any](t *testing.T, from <-chan T) T {
	t.Helper()
	select {
	case value := <-from:
		return value
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for stage or heartbeat")
		var zero T
		return zero
	}
}

func heartbeatStage(t *testing.T, stage string, run func(context.Context, []byte, cloudstage.Host) (cloudstage.Outcome, error), capture ...io.Writer) (chan time.Time, <-chan []byte, <-chan struct{}) {
	t.Helper()
	t.Setenv("MAR_CLOUD_REQUEST", `{"run_id":"abcdefghijklmnop","unknown":"PRIVATE_REQUEST_BODY"}`)
	t.Setenv("MAR_LIFECYCLE_TABLE", "")
	t.Setenv("ECS_CONTAINER_METADATA_URI_V4", "")
	t.Setenv("MAR_EXECUTION_DEADLINE", time.Now().Add(time.Minute).Format(time.RFC3339Nano))
	t.Setenv("MAR_ECS_COMPLETION_TOKEN", "")
	oldRun, oldTicker, oldLogger := cloudStages[stage], newHeartbeatTicker, slog.Default()
	lines, ticks, stopped := make(heartbeatLines, 10), make(chan time.Time, 10), make(chan struct{})
	cloudStages[stage] = run
	newHeartbeatTicker = func() (<-chan time.Time, func()) { return ticks, func() { close(stopped) } }
	var writer io.Writer = lines
	if len(capture) > 0 {
		writer = io.MultiWriter(capture[0], lines)
	}
	t.Setenv("MAR_LOG_LEVEL", "DEBUG")
	logctx.Start(writer, stage)
	t.Cleanup(func() {
		cloudStages[stage], newHeartbeatTicker = oldRun, oldTicker
		slog.SetDefault(oldLogger)
	})
	return ticks, lines, stopped
}

func heartbeatRecord(t *testing.T, raw []byte, component string, sequence int, part string) map[string]any {
	t.Helper()
	lines := logctxtest.Lines(t, raw)
	logctxtest.RequireCommon(t, lines, component)
	r := lines[0]
	level := "DEBUG"
	if component == "review" || component == "extract" || component == "normalize" {
		level = "INFO"
	}
	if len(lines) != 1 || r["msg"] != "heartbeat" || r["level"] != level || r["sequence"] != float64(sequence) || r["run_id"] != "abcdefghijklmnop" {
		t.Fatalf("heartbeat %d = %s", sequence, raw)
	}
	got, present := r["part"]
	if part == "" && present || part != "" && got != part {
		t.Fatalf("part = %v, want %q: %s", got, part, raw)
	}
	return r
}

func TestCloudStageHeartbeatTracksLiveReviewAndStops(t *testing.T) {
	ready, advance, result := make(chan struct{}, 3), make(chan struct{}), make(chan int, 1)
	defer close(advance)
	arnPrefix := "arn:aws:ecs:us-east-1:123456789012:task/"
	taskARN := arnPrefix + strings.Repeat("a", 128-len(arnPrefix)-33) + "/" + strings.Repeat("b", 32)
	ticks, lines, stopped := heartbeatStage(t, "review", func(ctx context.Context, _ []byte, _ cloudstage.Host) (cloudstage.Outcome, error) {
		ctx = telemetry.Local(ctx, "review", "abcdefghijklmnop")
		finish := telemetry.StartStage(ctx, "native_review")
		for i := range 2 {
			native, err := (reviewer.NativeRunner{}).Run(ctx, reviewer.ProcessSpec{
				Path: "/bin/sh", Args: []string{"-c", "printf 12345; printf 678 >&2"}, Limit: 4,
			})
			if reviewer.Classify(err) != reviewer.InvalidOutput || native.ExitCode != 0 || string(native.Stdout) != "1234" || string(native.Stderr) != "678" {
				t.Errorf("native delivery changed: %+v %v", native, err)
			}
			child := telemetry.Start(ctx, "child_timing")
			if i == 0 {
				// Supply the largest integer widths and a rounded fractional
				// CPU sample through the same live record as actual output.
				cpu := 100.1
				stageprogress.From(ctx).Resources.Store(&stageprogress.ResourceSample{Accepted: time.Now(), MemoryBytes: ^uint64(0), CPUPercent: &cpu})
			}
			ready <- struct{}{}
			<-advance
			child(nil)
		}
		finish(nil)
		ready <- struct{}{}
		<-advance
		return cloudstage.Outcome{Status: cloudstage.StatusRecorded}, nil
	})
	dir := t.TempDir()
	out, err := os.Create(filepath.Join(dir, "out.json"))
	if err != nil {
		t.Fatal(err)
	}
	oldStdout := os.Stdout
	os.Stdout = out
	defer func() { os.Stdout = oldStdout; out.Close() }()
	go func() {
		result <- runCloudStage([]string{"review"}, &taskIdentity{read: func(context.Context) (string, error) { return taskARN, nil }})
	}()
	r := heartbeatRecord(t, awaitHeartbeatTest(t, lines), "review", 1, "")
	if r["task_arn"] != taskARN || r["agent_output_bytes"] != float64(0) || r["phase"] != "task_start" || r["elapsed_ms"] == nil || r["memory_bytes"] != nil || r["cpu_percent"] != nil {
		t.Fatalf("startup observations: %v", r)
	}
	var longest []byte
	for i := range 3 {
		awaitHeartbeatTest(t, ready)
		ticks <- time.Now()
		part := "native_review"
		if i == 2 {
			part = ""
		}
		raw := awaitHeartbeatTest(t, lines)
		r = heartbeatRecord(t, raw, "review", i+2, part)
		if len(raw) > len(longest) {
			longest = raw
		}

		if r["task_arn"] != taskARN || r["agent_output_bytes"] != float64(min(i+1, 2)*8) || r["memory_bytes"] != float64(^uint64(0)) || r["cpu_percent"] != 100.1 ||
			bytes.Contains(raw, []byte("PRIVATE_REQUEST_BODY")) {
			t.Fatalf("live observations: %v", r)
		}
		advance <- struct{}{}
	}
	if code := awaitHeartbeatTest(t, result); code != 0 {
		t.Fatalf("stage exit = %d", code)
	}
	outcome, err := os.ReadFile(out.Name())
	if err != nil || !bytes.Equal(outcome, cloudstage.EncodeOutcome(cloudstage.Outcome{Status: cloudstage.StatusRecorded})) {
		t.Fatalf("stage outcome = %q, %v", outcome, err)
	}
	awaitHeartbeatTest(t, stopped)
	ticks <- time.Now()
	select {
	case raw := <-lines:
		t.Fatalf("heartbeat after return: %s", raw)
	case <-time.After(25 * time.Millisecond):
	}
}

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

func TestReviewStartupHeartbeatCarriesReviewerIdentity(t *testing.T) {
	const request = `{"run_id":"abcdefghijklmnop","bucket":"mar-dev-bucket","provider":"codex","provider_attempt_id":"codexattempt0001","fixture":true`
	for _, tc := range []struct {
		name, raw, reviewerID string
	}{
		{"explicit reviewer", request + `,"reviewer_id":"backend"}`, "backend"},
		{"provider fallback", request + "}", "codex"},
		{"malformed", request + `,"reviewer_id":"PRIVATE_INVALID_REVIEWER"`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			heartbeatStage(t, "review", func(ctx context.Context, raw []byte, host cloudstage.Host) (cloudstage.Outcome, error) {
				host.Store = emptyStore{}
				return cloudstage.Review(ctx, raw, host)
			})
			t.Setenv("MAR_CLOUD_REQUEST", tc.raw)
			// Force a local failure after a valid request reaches the review
			// stage without contacting metadata or opening an AWS store.
			t.Setenv("ECS_CONTAINER_METADATA_URI_V4", "invalid")
			var logs bytes.Buffer
			t.Setenv("MAR_LOG_LEVEL", "DEBUG")
			logctx.Start(&logs, "review")
			stdout, err := os.CreateTemp(t.TempDir(), "outcome")
			if err != nil {
				t.Fatal(err)
			}
			oldStdout := os.Stdout
			os.Stdout = stdout
			defer func() { os.Stdout = oldStdout; stdout.Close() }()
			if code := runCloudStage([]string{"review"}, &taskIdentity{read: func(context.Context) (string, error) { return "", nil }}); code != 1 {
				t.Fatalf("exit=%d", code)
			}
			lines := logctxtest.Lines(t, logs.Bytes())
			heartbeat := findRecord(t, lines, "heartbeat")
			if heartbeat["sequence"] != float64(1) || heartbeat["level"] != "INFO" {
				t.Fatalf("startup heartbeat=%v", heartbeat)
			}
			for _, line := range lines {
				if line["msg"] == "review_started" {
					t.Fatalf("duplicate reviewer start: %v", line)
				}
			}
			if tc.reviewerID == "" {
				for _, field := range []string{"run_id", "provider", "reviewer_id", "provider_attempt_id"} {
					if _, present := heartbeat[field]; present {
						t.Fatalf("malformed request supplied %s: %v", field, heartbeat)
					}
				}
			} else {
				for key, want := range map[string]string{"run_id": "abcdefghijklmnop", "provider": "codex", "reviewer_id": tc.reviewerID, "provider_attempt_id": "codexattempt0001"} {
					if heartbeat[key] != want {
						t.Fatalf("%s=%v want %s: %v", key, heartbeat[key], want, heartbeat)
					}
				}
			}
		})
	}
}

func TestCloudStageHeartbeatTracksOnlyDetachedProviderOutput(t *testing.T) {
	for _, stage := range []string{"extract", "normalize"} {
		t.Run(stage, func(t *testing.T) {
			root, evidence := t.TempDir(), t.TempDir()
			ready, advance, result := make(chan struct{}), make(chan struct{}), make(chan int, 1)
			defer close(advance)
			var sequence *reviewer.ProcessSequence
			steps := []func(){
				// Agent Layer control output is not agent output.
				func() {},
				func() {
					for _, turn := range []string{"first", "second"} {
						sequence.FollowDispatchCaptures(root, turn)()
					}
				},
				// The follower cannot read a symlinked stdout, and evidence
				// retains nothing of an oversized stdout with no record
				// boundary. Neither adds to the count or hides it.
				func() {
					for _, turn := range []string{"unobservable", "oversized"} {
						sequence.FollowDispatchCaptures(root, turn)()
					}
				},
				func() { sequence.FollowDispatchCaptures(root, "third")() },
			}
			ticks, lines, _ := heartbeatStage(t, stage, func(ctx context.Context, _ []byte, _ cloudstage.Host) (cloudstage.Outcome, error) {
				ctx, cancel := context.WithCancel(ctx)
				defer cancel()
				sequence = (reviewer.Config{Evidence: &reviewer.EvidenceConfig{Directory: evidence, Prefix: "output"}}).NewProcessSequence(ctx)
				defer sequence.Finish(nil)
				control, err := sequence.Run(ctx, reviewer.ProcessSpec{Path: "/bin/sh", Args: []string{"-c", "printf 'control result' >&2"}, ManagedSession: true})
				defer control.Zero()
				if err != nil || control.ExitCode != 0 || string(control.Stderr) != "control result" {
					t.Errorf("control output changed: %+v, %v", control, err)
				}
				sequence.Snapshot("dispatch-result", []byte("evidence copy\n"))
				for _, step := range steps {
					step()
					ready <- struct{}{}
					<-advance
				}
				cancel()
				return cloudstage.Outcome{Status: cloudstage.StatusRecorded}, nil
			})
			t.Setenv("MAR_CLOUD_REQUEST", `{"run_id":"abcdefghijklmnop","provider":"codex","reviewer_id":"backend","provider_attempt_id":"codexattempt0001","normalization_attempt_id":"aggregatenorm000"}`)
			for _, turn := range []string{"first", "second", "third", "unobservable", "oversized"} {
				dir := filepath.Join(root, turn)
				if err := os.Mkdir(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				switch turn {
				case "unobservable":
					if err := os.Symlink(filepath.Join(root, "first", "provider.stdout"), filepath.Join(dir, "provider.stdout")); err != nil {
						t.Fatal(err)
					}
					continue
				case "oversized":
					// One byte past the follower's 32 MiB evidence limit.
					if err := os.WriteFile(filepath.Join(dir, "provider.stdout"), nil, 0o600); err != nil {
						t.Fatal(err)
					}
					if err := os.Truncate(filepath.Join(dir, "provider.stdout"), 32<<20+1); err != nil {
						t.Fatal(err)
					}
					continue
				}
				for name, body := range map[string]string{"provider.stdout": "hello\n", "provider.stderr": "warn\n", "provider.events": "PRIVATE_EVENTS\n"} {
					if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}
			go func() {
				result <- runCloudStage([]string{stage}, &taskIdentity{read: func(context.Context) (string, error) {
					return "arn:aws:ecs:us-east-1:123456789012:task/cluster/0123456789abcdef", nil
				}})
			}()
			r := heartbeatRecord(t, awaitHeartbeatTest(t, lines), stage, 1, "")
			if r["task_arn"] != "arn:aws:ecs:us-east-1:123456789012:task/cluster/0123456789abcdef" {
				t.Fatalf("heartbeat lacks the task identity: %v", r)
			}
			for key, want := range map[string]any{"provider": "codex", "reviewer_id": "backend", "provider_attempt_id": "codexattempt0001",
				"normalization_attempt_id": "aggregatenorm000", "phase": "task_start", "agent_output_bytes": float64(0)} {
				if r[key] != want {
					t.Fatalf("heartbeat %s=%v, want %v", key, r[key], want)
				}
			}
			if r["elapsed_ms"] == nil {
				t.Fatal("heartbeat missing elapsed time")
			}
			// Each readable turn adds its stdout and stderr (11 bytes), not
			// its events.
			for i, want := range []any{float64(0), float64(22), float64(22), float64(33)} {
				awaitHeartbeatTest(t, ready)
				ticks <- time.Now()
				got, ok := heartbeatRecord(t, awaitHeartbeatTest(t, lines), stage, i+2, "")["agent_output_bytes"]
				if got != want || ok != (want != nil) {
					t.Fatalf("step %d: agent_output_bytes = %v, want %v", i+1, got, want)
				}
				advance <- struct{}{}
			}
			if code := awaitHeartbeatTest(t, result); code != 0 {
				t.Fatalf("stage exit = %d", code)
			}
		})
	}
}

func TestCloudStageHeartbeatPanicAndUnknownCommand(t *testing.T) {
	ticks, lines, stopped := heartbeatStage(t, "catalog", func(context.Context, []byte, cloudstage.Host) (cloudstage.Outcome, error) {
		panic("fixture panic")
	})
	identity := &taskIdentity{read: func(context.Context) (string, error) { return "", nil }}
	if code := runCloudStage([]string{"unknown"}, identity); code != 2 || len(lines) != 0 {
		t.Fatalf("unknown command: exit=%d heartbeats=%d", code, len(lines))
	}
	if channelClosed(stopped) {
		t.Fatal("unknown command armed ticker")
	}
	func() {
		defer func() {
			if got := recover(); got != "fixture panic" {
				t.Errorf("stage panic = %v", got)
			}
		}()
		runCloudStage([]string{"catalog"}, identity)
	}()
	awaitHeartbeatTest(t, stopped)
	heartbeatRecord(t, awaitHeartbeatTest(t, lines), "catalog", 1, "")
	ticks <- time.Now()
	select {
	case raw := <-lines:
		t.Fatalf("heartbeat after panic: %s", raw)
	case <-time.After(25 * time.Millisecond):
	}
}

func channelClosed(done <-chan struct{}) bool {
	select {
	case <-done:
		return true
	default:
		return false
	}
}

func TestReviewClockLogBudget(t *testing.T) {
	for _, workload := range logbudget.Workloads(reviewsettings.Defaults().EnabledReviewers()) {
		if workload.Name != "normal" && workload.Elapsed != time.Hour {
			continue
		}
		t.Run(workload.Name, func(t *testing.T) {
			// Exercise one representative live review ticker for each distinct
			// duration in the parallel branch model. Inject ticks and
			// keep the whole command stream observable.
			for _, task := range workload.Tasks {
				stage := map[logbudget.Unit]string{
					logbudget.PrepareTask: "prepare", logbudget.Review: "review", logbudget.Normalize: "extract",
					logbudget.Consolidate: "normalize", logbudget.ConsolidateFailed: "normalize", logbudget.PublishStage: "finalize",
				}[task.Stage]
				if stage == "" {
					t.Fatalf("no command fixture for %s", task.Stage)
				}
				t.Run(stage, func(t *testing.T) {
					if task.Stage != logbudget.ConsolidateFailed {
						measureStageClock(t, stage, task.Duration, false)
						return
					}
					// os/signal starts its process-wide watcher goroutine on
					// first use. Start it here, outside the bubble, because a
					// goroutine waiting for signals inside it would never exit.
					signals := make(chan os.Signal, 1)
					signal.Notify(signals, syscall.SIGTERM)
					signal.Stop(signals)
					synctest.Test(t, func(t *testing.T) {
						measureStageClock(t, stage, task.Duration, true)
					})
				})
			}
		})
	}
}

// measureStageClock runs the stage command with injected heartbeat ticks for
// duration. It replaces the process-wide logger, stage table, ticker and
// os.Stdout, so tests that use it must not run in parallel. With deadline set,
// the original execution deadline ends the stage's work, as when consolidation
// reaches the end of the execution hour; the caller runs it in a synctest
// bubble, whose clock moves only while every goroutine in it waits, so the
// deadline passes after the stage is waiting for it however slowly the
// command starts. The completion root, whose hard exit shares that deadline
// in production, needs uid 0 and exits the process, so it is not exercised
// here.
func measureStageClock(t *testing.T, stage string, duration time.Duration, deadline bool) {
	t.Helper()
	// The part each stage's longest step marks in production heartbeats.
	part := map[string]string{"prepare": "commit_snapshot", "review": "native_review", "extract": "normalize_source", "normalize": "consolidate_findings", "finalize": "finalize"}[stage]
	var logs bytes.Buffer
	ready, finished := make(chan struct{}), make(chan struct{})
	ticks, lineWritten, _ := heartbeatStage(t, stage, func(ctx context.Context, _ []byte, _ cloudstage.Host) (cloudstage.Outcome, error) {
		defer telemetry.MarkPart(ctx, part)()
		cpu := 100.1
		stageprogress.From(ctx).Resources.Store(&stageprogress.ResourceSample{
			Accepted: time.Now(), MemoryBytes: ^uint64(0), CPUPercent: &cpu,
		})
		close(ready)
		<-finished
		if !deadline {
			return cloudstage.Outcome{RunID: "abcdefghijklmnop", Stage: stage, Status: cloudstage.StatusRecorded, Classification: "success"}, nil
		}
		<-ctx.Done()
		if !errors.Is(context.Cause(ctx), cloudstage.ErrExecutionDeadline) {
			return cloudstage.Outcome{}, context.Cause(ctx)
		}
		// The outcome consolidation commits at the execution deadline, asserted by
		// internal/cloudstage TestConsolidationDeadlineLogBudget.
		return cloudstage.Outcome{RunID: "abcdefghijklmnop", Stage: stage, Status: cloudstage.StatusRecorded, Classification: "timed_out", Message: "stage deadline exceeded"}, nil
	}, &logs)
	t.Setenv("MAR_CLOUD_REQUEST", `{"run_id":"abcdefghijklmnop","bucket":"mar-dev-bucket","provider":"antigravity","reviewer_id":"antigravity","provider_attempt_id":"providerattempt0","normalization_attempt_id":"normalattempt001"}`)
	t.Setenv("MAR_ECS_COMPLETION_BROKER", "")
	if deadline {
		// The bubble's clock stands still until the stage waits for the deadline.
		t.Setenv("MAR_EXECUTION_DEADLINE", time.Now().Add(time.Second).UTC().Format(time.RFC3339Nano))
	}
	out, err := os.CreateTemp(t.TempDir(), "outcome")
	if err != nil {
		t.Fatal(err)
	}
	oldOut := os.Stdout
	os.Stdout = out
	t.Cleanup(func() { os.Stdout = oldOut; out.Close() })
	expected := 1 + int(duration/time.Minute)
	result := make(chan int, 1)
	go func() {
		result <- runCloudStage([]string{stage}, &taskIdentity{read: func(context.Context) (string, error) { return logbudget.TaskARN, nil }})
	}()
	defer func() {
		if !channelClosed(finished) {
			close(finished)
			awaitHeartbeatTest(t, result)
		}
	}()
	awaitHeartbeatTest(t, ready)
	awaitHeartbeatTest(t, lineWritten)
	for sequence := 2; sequence <= expected; sequence++ {
		select {
		case ticks <- time.Now():
		case <-time.After(5 * time.Second):
			t.Fatalf("ticker exited before heartbeat %d", sequence)
		}
		awaitHeartbeatTest(t, lineWritten)
	}
	close(finished)
	if code := awaitHeartbeatTest(t, result); code != 0 {
		t.Fatalf("%s command exit = %d", stage, code)
	}
	raw, err := os.ReadFile(out.Name())
	var got cloudstage.Outcome
	if err != nil || json.Unmarshal(raw, &got) != nil || got.Status != cloudstage.StatusRecorded ||
		got.RunID != "abcdefghijklmnop" || got.Stage != stage || deadline != (got.Classification == "timed_out") || got.DiagnosticsIncomplete {
		t.Fatalf("command outcome=%q err=%v", raw, err)
	}
	var heartbeats [][]byte
	var other [][]byte
	for _, line := range bytes.SplitAfter(logs.Bytes(), []byte{10}) {
		if len(line) == 0 {
			continue
		}
		var rec struct {
			Level    string `json:"level"`
			Message  string `json:"msg"`
			Sequence int    `json:"sequence"`
			TaskARN  string `json:"task_arn"`
			Part     string `json:"part"`
		}
		if json.Unmarshal(line, &rec) == nil && rec.Message == "heartbeat" {
			if rec.Sequence != len(heartbeats)+1 || rec.TaskARN != logbudget.TaskARN {
				t.Fatalf("uncorrelated heartbeat or sequence gap: %s", line)
			}
			if rec.Sequence > 1 && rec.Part != part {
				t.Fatalf("heartbeat part = %q, want %q", rec.Part, part)
			}
			if rec.Level == "INFO" {
				logbudgettest.Check(t, logbudget.AgentHeartbeat, line)
			}
			heartbeats = append(heartbeats, line)
		} else if rec.Level != "DEBUG" {
			other = append(other, line)
		}
	}
	if len(heartbeats) != expected {
		t.Fatalf("production ticker wrote %d heartbeats, want %d after %s", len(heartbeats), expected, duration)
	}
	logbudgettest.Check(t, logbudget.TaskCommand, append(other, raw)...)
}
