package findings

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/agentoutput"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget/logbudgettest"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/stageprogress"
)

func TestDispatchProjectPreservesExpiredContext(t *testing.T) {
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	err := prepareAgentDispatchProject(ctx, reviewer.ProcessSpec{Dir: t.TempDir()}, reviewer.Codex)
	if !errors.Is(err, context.DeadlineExceeded) || reviewer.Classify(err) != reviewer.TimedOut {
		t.Fatalf("workspace deadline was masked as launch failure: %v", err)
	}
}

func TestDispatchMalformedLaunchRecoversNewInvocation(t *testing.T) {
	for _, failedCommand := range []string{"start", "continue"} {
		t.Run(failedCommand, func(t *testing.T) {
			r := &correctingRunner{t: t, respond: func(attempt int, spec reviewer.ProcessSpec, handle string) (string, string) {
				if attempt == 1 && failedCommand == "continue" {
					return invalidSelection, handle
				}
				return submitConsolidationFixture(t, spec, validSelection), handle
			}}
			cfg, req := correctionFixture(t, nil)
			var recovered string
			cfg.Runner = agentRunnerFunc(func(ctx context.Context, spec reviewer.ProcessSpec) (reviewer.ProcessResult, error) {
				result, err := r.Run(ctx, spec)
				if spec.Args[1] == failedCommand {
					result.Stdout = []byte("truncated response")
				}
				if spec.Args[1] == "inspect" {
					recovered = spec.Args[2]
				}
				return result, err
			})
			if err := NewDispatch(cfg).Run(context.Background(), req); err == nil {
				t.Fatal("malformed launch accepted")
			}
			turns := readTurns(t, req.OutputPath)
			last := turns[len(turns)-1]
			if recovered == "" || last.InvocationID != recovered {
				t.Fatalf("new invocation not recovered: %+v %s", turns, recovered)
			}
			if len(turns) == 2 && turns[0].InvocationID == last.InvocationID {
				t.Fatal("previous invocation reused")
			}
		})
	}
}

// Agent Layer owns the continuation. MAR must continue the handle start
// returned and accept a correction only when Agent Layer's own record shows it
// resumed the preceding invocation in the same vendor session.
func TestDispatchContinuationMustResumeRecordedSession(t *testing.T) {
	for _, tc := range []struct {
		name    string
		attempt int
		change  func(map[string]any)
	}{
		{"start not fresh", 1, func(r map[string]any) { r["mode"] = "resume" }},
		{"other handle", 2, func(r map[string]any) { r["name"] = "other-conversation" }},
		{"fresh restart", 2, func(r map[string]any) { r["mode"] = "fresh"; delete(r, "previous_run_id") }},
		{"skipped invocation", 2, func(r map[string]any) { r["previous_run_id"] = "11111111-1111-4111-8111-999999999999" }},
		{"other vendor session", 2, func(r map[string]any) { r["provider_session_id"] = "vendor-session-other" }},
		{"missing vendor session", 2, func(r map[string]any) { delete(r, "provider_session_id") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &correctingRunner{t: t, respond: func(attempt int, spec reviewer.ProcessSpec, handle string) (string, string) {
				if attempt == 1 {
					return invalidSelection, handle
				}
				return submitConsolidationFixture(t, spec, validSelection), handle
			}, record: func(attempt int, record map[string]any) {
				if attempt == tc.attempt {
					tc.change(record)
				}
			}}
			cfg, req := correctionFixture(t, r)
			err := NewDispatch(cfg).Run(context.Background(), req)
			if reviewer.Classify(err) != reviewer.InvalidOutput || !strings.Contains(err.Error(), "Agent Layer") {
				t.Fatalf("session mismatch accepted or misclassified: %v", err)
			}
			if _, statErr := os.Stat(req.OutputPath); !os.IsNotExist(statErr) {
				t.Fatal("unverified session published output")
			}
			if turns := readTurns(t, req.OutputPath); len(turns) != tc.attempt || turns[tc.attempt-1].Classification != string(reviewer.InvalidOutput) {
				t.Fatalf("mismatch was sent to the model for correction: %+v", turns)
			}
		})
	}
	t.Run("matching record", func(t *testing.T) {
		r := &correctingRunner{t: t, respond: func(attempt int, spec reviewer.ProcessSpec, handle string) (string, string) {
			if attempt == 1 {
				return invalidSelection, handle
			}
			return submitConsolidationFixture(t, spec, validSelection), handle
		}}
		cfg, req := correctionFixture(t, r)
		if err := NewDispatch(cfg).Run(context.Background(), req); err != nil {
			t.Fatal(err)
		}
		var specs []reviewer.ProcessSpec
		for _, s := range r.calls {
			specs = s
		}
		turns := readTurns(t, req.OutputPath)
		handle := turns[0].SessionID
		if len(specs) != 2 || specs[1].Args[1] != "continue" || specs[1].Args[2] != handle || handle == turns[0].InvocationID || handle == turns[0].ProviderSessionID {
			t.Fatalf("continuation did not use the Agent Layer handle: %v %+v", specs[1].Args, turns)
		}
		if turns[1].SessionID != handle || turns[1].ProviderSessionID != turns[0].ProviderSessionID || turns[0].ProviderSessionID != "vendor-session-for-"+handle {
			t.Fatalf("turn identities not retained: %+v", turns)
		}
	})
}

func TestDispatchTransportFailureDoesNotAskModelToCorrect(t *testing.T) {
	for _, failure := range []string{"missing", "path"} {
		t.Run(failure, func(t *testing.T) {
			r := &correctingRunner{t: t, respond: func(_ int, spec reviewer.ProcessSpec, handle string) (string, string) {
				return submitConsolidationFixture(t, spec, validSelection), handle
			}}
			cfg, req := correctionFixture(t, nil)
			cfg.Runner = agentRunnerFunc(func(ctx context.Context, spec reviewer.ProcessSpec) (reviewer.ProcessResult, error) {
				if spec.Args[1] == "continue" {
					t.Fatal("infrastructure error sent to model")
				}
				result, err := r.Run(ctx, spec)
				if spec.Args[1] == "wait" {
					var observation dispatchObservation
					_ = json.Unmarshal(result.Stdout, &observation)
					if failure == "missing" {
						_ = os.Remove(observation.ResultPath)
					} else {
						observation.ResultPath += "-wrong"
					}
					result.Stdout, _ = json.Marshal(observation)
				}
				return result, err
			})
			if err := NewDispatch(cfg).Run(context.Background(), req); reviewer.Classify(err) != reviewer.NativeFailed {
				t.Fatalf("wrong classification: %v", err)
			}
		})
	}
}

func TestDispatchCaptureIsIncompleteWithoutStopProof(t *testing.T) {
	r := &correctingRunner{t: t, respond: func(_ int, _ reviewer.ProcessSpec, handle string) (string, string) {
		return "partial provider output", handle
	}}
	cfg, req := correctionFixture(t, agentRunnerFunc(func(ctx context.Context, spec reviewer.ProcessSpec) (reviewer.ProcessResult, error) {
		switch spec.Args[1] {
		case "wait", "inspect", "cancel":
			return reviewer.ProcessResult{}, errors.New("dispatch stop proof unavailable")
		default:
			result, err := r.Run(ctx, spec)
			if err != nil {
				return result, err
			}
			var observation dispatchObservation
			if err := json.Unmarshal(result.Stdout, &observation); err != nil {
				t.Fatal(err)
			}
			observation.State, observation.Stopped = "running", false
			result.Stdout, _ = json.Marshal(observation)
			return result, nil
		}
	}))
	step := &reviewer.StepCapture{Identity: agentoutput.Invocation{Local: "localcapture0001"}, Path: "consolidate/abcdefghijklmnop/result.json.gz"}
	ref := &reviewer.EvidenceReference{}
	cfg.Evidence = &reviewer.EvidenceConfig{Directory: t.TempDir(), Provider: req.Agent, Model: req.Model, Reasoning: req.Reasoning,
		Operation: string(req.Operation), Sealed: &reviewer.SealedCaptureConfig{Step: step, Call: 1}, Result: ref}
	runErr := NewDispatch(cfg).Run(t.Context(), req)
	capture := step.Finish(runErr)
	if runErr == nil || capture == nil || capture.Validate() != nil || capture.Metadata.Complete || ref.Complete || ref.Gap == "" {
		t.Fatalf("capture should record the missing stop proof: ref=%+v, run error=%v", ref, runErr)
	}
	part, _, err := agentoutput.DecodeSealedPart(capture.FinalPart)
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range part.Records {
		if record.Stream == "dispatch-result.md" && bytes.Contains(record.Data, []byte("partial provider output")) {
			return
		}
	}
	t.Fatal("available output was lost when stop proof failed")
}

func TestDispatchCaptureIsIncompleteWhenLaunchCannotBeRecovered(t *testing.T) {
	cfg, req := correctionFixture(t, agentRunnerFunc(func(_ context.Context, spec reviewer.ProcessSpec) (reviewer.ProcessResult, error) {
		if spec.Args[1] == "start" {
			return reviewer.ProcessResult{}, errors.New("dispatch start response lost")
		}
		t.Fatalf("unexpected dispatch command: %v", spec.Args)
		return reviewer.ProcessResult{}, nil
	}))
	step := &reviewer.StepCapture{Identity: agentoutput.Invocation{Local: "localcapture0001"}, Path: "consolidate/abcdefghijklmnop/result.json.gz"}
	ref := &reviewer.EvidenceReference{}
	cfg.Evidence = &reviewer.EvidenceConfig{Directory: t.TempDir(), Provider: req.Agent, Model: req.Model, Reasoning: req.Reasoning,
		Operation: string(req.Operation), Sealed: &reviewer.SealedCaptureConfig{Step: step, Call: 1}, Result: ref}
	runErr := NewDispatch(cfg).Run(t.Context(), req)
	capture := step.Finish(runErr)
	const gap = "Agent Layer launch could not be identified and termination was unconfirmed"
	if runErr == nil || ref.Complete || ref.Gap != gap || capture == nil || capture.Metadata.Complete || capture.Metadata.Gap != gap {
		t.Fatalf("unrecovered launch did not record its evidence gap: ref=%+v, run error=%v", ref, runErr)
	}
}

func TestDispatchRecoveryInspectionFailureStillCancelsExactWorker(t *testing.T) {
	r := &correctingRunner{t: t, respond: func(_ int, spec reviewer.ProcessSpec, handle string) (string, string) {
		return submitConsolidationFixture(t, spec, validSelection), handle
	}}
	cfg, req := correctionFixture(t, nil)
	var launched, cancelled string
	cfg.Runner = agentRunnerFunc(func(ctx context.Context, spec reviewer.ProcessSpec) (reviewer.ProcessResult, error) {
		if spec.Args[1] == "inspect" {
			return reviewer.ProcessResult{ExitCode: 70}, errors.New("inspection unavailable")
		}
		result, err := r.Run(ctx, spec)
		if spec.Args[1] == "start" {
			var observation dispatchObservation
			_ = json.Unmarshal(result.Stdout, &observation)
			launched = observation.Invocation
			result.Stdout = []byte("truncated response")
		}
		if spec.Args[1] == "cancel" {
			cancelled = spec.Args[2]
		}
		return result, err
	})
	if err := NewDispatch(cfg).Run(context.Background(), req); err == nil {
		t.Fatal("launch failure accepted")
	}
	if launched == "" || cancelled != launched {
		t.Fatalf("worker not cancelled: launched=%s cancelled=%s", launched, cancelled)
	}
	turns := readTurns(t, req.OutputPath)
	if len(turns) != 1 || turns[0].InvocationID != launched || turns[0].SessionID == "" {
		t.Fatal("invocation evidence lost")
	}
}

func TestDispatchCompletedWaitPreservesStopProofWhenCallerCancels(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(logctx.New(&logs, "normalize"))
	defer slog.SetDefault(old)
	ctx, cancel := context.WithCancel(context.Background())
	ctx = logctx.WithStopCause(ctx, "task_canceled", context.Canceled)
	defer cancel()
	r := &correctingRunner{t: t, respond: func(_ int, spec reviewer.ProcessSpec, handle string) (string, string) {
		return submitConsolidationFixture(t, spec, validSelection), handle
	}}
	cfg, req := correctionFixture(t, nil)
	cfg.Runner = agentRunnerFunc(func(ctx context.Context, spec reviewer.ProcessSpec) (reviewer.ProcessResult, error) {
		if spec.Args[1] == "inspect" || spec.Args[1] == "cancel" {
			t.Fatalf("confirmed worker was queried/cancelled again: %v", spec.Args)
		}
		result, err := r.Run(ctx, spec)
		if spec.Args[1] == "start" {
			var observation dispatchObservation
			_ = json.Unmarshal(result.Stdout, &observation)
			observation.Stopped = false
			result.Stdout, _ = json.Marshal(observation)
		}
		if spec.Args[1] == "wait" {
			cancel()
			return result, context.Canceled
		}
		return result, err
	})
	if err := NewDispatch(cfg).Run(ctx, req); reviewer.Classify(err) != reviewer.Cancelled {
		t.Fatalf("deadline policy changed: %v", err)
	}
	if _, err := os.Stat(req.OutputPath); !os.IsNotExist(err) {
		t.Fatal("published after caller cancellation")
	}
	if strings.Contains(logs.String(), `"msg":"stop_requested"`) {
		t.Fatalf("confirmed worker produced a stop line: %s", logs.String())
	}
	turns := readTurns(t, req.OutputPath)
	for dir := range r.calls {
		body, err := os.ReadFile(filepath.Join(dir, ".agent-layer/state/runs", turns[0].InvocationID, "result.md"))
		if err != nil || string(body) != validSelection {
			t.Fatal("completed answer evidence lost")
		}
	}
}

func TestDispatchCloseWaitsForCompletedWorkerDrain(t *testing.T) {
	id := "11111111-1111-4111-8111-111111111111"
	waited := false
	runner := agentRunnerFunc(func(_ context.Context, spec reviewer.ProcessSpec) (reviewer.ProcessResult, error) {
		if spec.Args[1] == "cancel" {
			return reviewer.ProcessResult{ExitCode: 70}, errors.New("already completed")
		}
		if spec.Args[1] == "wait" {
			waited = true
		}
		body, _ := json.Marshal(dispatchObservation{Handle: "test-handle", Invocation: id, State: "completed", Stopped: waited})
		return reviewer.ProcessResult{Stdout: body}, nil
	})
	sequence := (reviewer.Config{Runner: runner}).NewProcessSequence(context.Background())
	d := dispatchConversation{spec: reviewer.ProcessSpec{Dir: t.TempDir()}, sequence: sequence, handle: "test-handle", invocation: id}
	if err := d.close(context.Background()); err != nil || !waited || !d.stopped {
		t.Fatalf("drain not confirmed: %v", err)
	}
	if err := sequence.Finish(nil); err != nil {
		t.Fatal(err)
	}
}

func TestNormalizationDiscardsStateWhenAnswerContainsCredentials(t *testing.T) {
	const secret = "opaque-refreshed-value"
	var state string
	cfg, req, r := startupFixture(t, reviewer.Antigravity, startupFailure{})
	r.respond = func(attempt int, spec reviewer.ProcessSpec, handle string) (string, string) {
		if attempt != 1 {
			t.Fatal("continued after a credential-bearing answer")
		}
		state = writeFile(t, spec.Dir, "findings.json", secret)
		writeFile(t, envValue(spec.ExtraEnv, "JETSKI_APP_DATA_DIR"), "antigravity-oauth-token", `{"token":"`+secret+`"}`)
		return secret, handle
	}
	req.Operation = OpNormalize
	dir := t.TempDir()
	if err := cfg.ConfigureEvidence(reviewer.EvidenceConfig{Directory: dir, Provider: req.Agent}); err != nil {
		t.Fatal(err)
	}
	if err := NewDispatch(cfg).Run(context.Background(), req); reviewer.Classify(err) != reviewer.CredentialDetected {
		t.Fatalf("unexpected result: %v", err)
	}
	if _, err := os.Lstat(state); !os.IsNotExist(err) {
		t.Fatal("unsafe Normalize state retained")
	}
	answers, _ := filepath.Glob(filepath.Join(dir, "*-dispatch-result.md"))
	if len(answers) != 1 {
		t.Fatalf("answer evidence=%v", answers)
	}
	if body, err := os.ReadFile(answers[0]); err != nil || string(body) != "[REDACTED]" {
		t.Fatalf("answer evidence=%q err=%v", body, err)
	}
}

func TestDispatchCloseHandlesCompletionRaces(t *testing.T) {
	for _, race := range []bool{false, true} {
		t.Run(fmt.Sprintf("race-%t", race), func(t *testing.T) {
			calls := []string{}
			id := "11111111-1111-4111-8111-111111111111"
			runner := agentRunnerFunc(func(_ context.Context, spec reviewer.ProcessSpec) (reviewer.ProcessResult, error) {
				calls = append(calls, spec.Args[1])
				if spec.Args[2] != id {
					t.Fatal("close did not use exact invocation")
				}
				if spec.Args[1] == "cancel" {
					return reviewer.ProcessResult{ExitCode: 70}, errors.New("already completed")
				}
				if spec.Args[1] != "inspect" {
					t.Fatalf("unexpected command: %v", spec.Args)
				}
				body, _ := json.Marshal(dispatchObservation{Handle: "test-native-normalize", Invocation: id, State: "completed", Stopped: !race || len(calls) > 1})
				return reviewer.ProcessResult{Stdout: body}, nil
			})
			sequence := (reviewer.Config{Runner: runner}).NewProcessSequence(context.Background())
			d := dispatchConversation{spec: reviewer.ProcessSpec{Path: "/bin/true", Dir: t.TempDir()}, sequence: sequence, handle: "test-native-normalize", invocation: id}
			if err := d.close(context.Background()); err != nil || !d.stopped {
				t.Fatalf("finished worker not recognized: %v", err)
			}
			want := 1
			if race {
				want = 3
			}
			if len(calls) != want {
				t.Fatalf("unexpected close calls: %v", calls)
			}
			if err := sequence.Finish(nil); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestDispatchMissingStreamsDependOnLaunchEvidence(t *testing.T) {
	for _, launched := range []bool{false, true} {
		t.Run(fmt.Sprintf("launched-%t", launched), func(t *testing.T) {
			dir := t.TempDir()
			ref := &reviewer.EvidenceReference{}
			sequence := (reviewer.Config{Evidence: &reviewer.EvidenceConfig{Directory: filepath.Join(dir, "evidence"), Result: ref}}).NewProcessSequence(context.Background())
			d := dispatchConversation{spec: reviewer.ProcessSpec{Dir: dir}, sequence: sequence, invocation: "11111111-1111-4111-8111-111111111111"}
			run := filepath.Join(dir, d.runRelative())
			if err := os.MkdirAll(run, 0700); err != nil {
				t.Fatal(err)
			}
			record, _ := json.Marshal(map[string]any{"id": d.invocation, "mode": "fresh", "state": "failed", "provider_launch_intent": launched})
			writeFile(t, run, "dispatch.json", string(record))
			stop := sequence.FollowDispatchCaptures(dir, d.runRelative())
			stop()
			_, _, err := d.retainArtifacts()
			finishErr := sequence.Finish(err)
			if launched {
				if err == nil || finishErr == nil || ref.Complete {
					t.Fatalf("missing post-launch streams accepted: %v %+v", err, ref)
				}
			} else if err != nil || finishErr != nil || !ref.Complete {
				t.Fatalf("pre-launch failure invented missing evidence: %v %v %+v", err, finishErr, ref)
			}
			index, _ := os.ReadFile(filepath.Join(dir, "evidence/index.json"))
			if !strings.Contains(string(index), "dispatch-dispatch.json") {
				t.Fatal("launch record not retained")
			}
		})
	}
}

// The host app-server exchanges one JSON-RPC message per line.
const codexAppServer = `#!/usr/bin/env python3
import json, os, subprocess, sys, time
if sys.argv[1:] == ["--version"]:
    print("codex-cli 0.180.0")
    sys.exit()
assert sys.argv[1] == "app-server"

def send(**msg):
    print(json.dumps(msg), flush=True)

thread = "11111111-1111-4111-8111-111111111111"
turn = {"id": "turn"}
for line in sys.stdin:
    msg = json.loads(line)
    method = msg["method"]
    if method == "initialized":
        continue
    if method == "initialize":
        result = {}
    elif method in ("thread/start", "thread/resume"):
        resume = method == "thread/resume"
        if resume:
            assert msg["params"]["threadId"] == thread
        result = {"thread": {"id": thread}}
    else:
        assert method == "turn/start" and msg["params"]["threadId"] == thread
        prompt = msg["params"]["input"][0]["text"]
        send(id=msg["id"], result={"turn": turn})
        break
    send(id=msg["id"], result=result)

def submit(tool, action, data=None, check=True):
    return subprocess.run(["reviewer", tool, action], input=json.dumps(data) if data else "",
                          text=True, stdout=sys.stderr, check=check).returncode

def finish(text):
    send(method="item/completed", params=dict(threadId=thread, turnId=turn["id"], item=dict(type="agentMessage", text=text)))
    send(method="turn/completed", params=dict(threadId=thread, turn=dict(turn, status="completed")))
`

func TestDispatchCancellationStopsDetachedProvider(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(logctx.New(&logs, "normalize"))
	defer slog.SetDefault(old)
	cfg, req := correctionFixture(t, nil)
	bin := filepath.Join(filepath.Dir(req.OutputPath), "codex")
	script := codexAppServer + `
print("provider-started", file=sys.stderr, flush=True)
time.sleep(60)
`
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Dir(bin)+string(os.PathListSeparator)+os.Getenv("PATH"))
	cfg.Binary = ""
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ctx = logctx.WithStopCause(ctx, "task_canceled", context.Canceled)
	ctx, progress := stageprogress.With(ctx, false)
	var work string
	var requests []string
	cfg.Runner = agentRunnerFunc(func(ctx context.Context, spec reviewer.ProcessSpec) (reviewer.ProcessResult, error) {
		work = spec.Dir
		if spec.Args[1] == "cancel" {
			requests = append(requests, spec.Args[2])
			var stops []map[string]any
			for _, line := range logctxtest.Lines(t, logs.Bytes()) {
				if line["msg"] == "stop_requested" {
					stops = append(stops, line)
				}
			}
			if len(stops) != 1 || stops[0]["reason"] != "task_canceled" || stops[0]["level"] != "WARN" ||
				stops[0]["target"] != "native_process" || stops[0]["output_saved"] != false || stops[0]["target_task_arn"] != nil ||
				strings.Contains(logs.String(), "provider-started") {
				t.Fatalf("invalid stop log at worker cancel: %s", logs.String())
			}
		}
		if spec.Args[1] == "wait" && ctx.Err() == nil {
			// The provider can write before MAR's file follower sees the bytes.
			// Cancel only after the observer that drives output_saved sees them.
			ticks := time.NewTicker(25 * time.Millisecond)
			defer ticks.Stop()
			run := filepath.Join(work, dispatchRunsDir, spec.Args[2])
			for {
				stderr, _ := os.ReadFile(filepath.Join(run, "provider.stderr"))
				stdout, err := os.Stat(filepath.Join(run, "provider.stdout"))
				if err == nil && bytes.Contains(stderr, []byte("provider-started")) &&
					progress.AgentOutputBytes.Load() >= uint64(stdout.Size())+uint64(len(stderr)) {
					break
				}
				select {
				case <-ctx.Done():
					t.Fatal("MAR never observed the active turn marker")
				case <-ticks.C:
				}
			}
			cancel()
		}
		return (reviewer.NativeRunner{}).Run(ctx, spec)
	})
	ref := &reviewer.EvidenceReference{}
	evidence := filepath.Join(filepath.Dir(req.OutputPath), "evidence")
	cfg.Evidence = &reviewer.EvidenceConfig{Directory: evidence, Prefix: "cancel", Result: ref}
	err := NewDispatch(cfg).Run(ctx, req)
	t.Logf("cancellation outcome: %v", err)
	if reviewer.Classify(err) != reviewer.Cancelled {
		logFixtureDispatchFailures(t, cfg.Runtime)
		t.Fatalf("cancel: %v", err)
	}
	turns := readTurns(t, req.OutputPath)
	if len(turns) != 1 || turns[0].InvocationID == "" {
		t.Fatalf("missing invocation evidence: %+v", turns)
	}
	if len(requests) != 1 || requests[0] != turns[0].InvocationID {
		t.Fatalf("wrong worker cancel request: %v, turn=%+v", requests, turns[0])
	}
	body, err := os.ReadFile(filepath.Join(work, ".agent-layer/state/runs", turns[0].InvocationID, "dispatch.json"))
	if err != nil {
		t.Fatal(err)
	}
	var record struct {
		State           string `json:"state"`
		Stopped         bool   `json:"termination_confirmed"`
		SupervisorPID   int    `json:"supervisor_pid"`
		SupervisorStart string `json:"supervisor_start_identity"`
		LauncherPID     int    `json:"launcher_pid"`
		LauncherStart   string `json:"launcher_start_identity"`
	}
	if err := json.Unmarshal(body, &record); err != nil {
		t.Fatal(err)
	}
	if record.State != "cancelled" || !record.Stopped {
		t.Fatalf("detached worker not stopped: %+v", record)
	}
	joinCtx, joinCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer joinCancel()
	if err := waitDispatchPublishers(joinCtx, record.SupervisorPID, record.SupervisorStart, record.LauncherPID, record.LauncherStart); err != nil {
		t.Fatal(err)
	}
	if !ref.Complete {
		t.Fatalf("cancellation lost evidence: %+v", ref)
	}
	if _, err := os.Stat(req.OutputPath); !os.IsNotExist(err) {
		t.Fatal("cancelled call published output")
	}
}

// Replay the PR 31 quota notice through the host app-server protocol.
func TestDispatchCodexTerminalFailures(t *testing.T) {
	fixture, err := os.ReadFile(filepath.Join("testdata", "pr31-dispatch-codex-usage-limit.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	quota := `
events = [json.loads(line) for line in ` + strconv.Quote(string(fixture)) + `.splitlines()]
error = {"message": next(event["message"] for event in events if event["type"] == "error")}
`
	const failedTurn = `
send(method="turn/completed", params=dict(threadId=thread, turn=dict(turn, status="failed", error=error)))`
	for _, tc := range []struct {
		name, failure string
		want          reviewer.Classification
	}{
		{"error event then exit", quota + `send(method="error", params=dict(threadId=thread, turnId=turn["id"], error=error, willRetry=False))
sys.exit(1)`, reviewer.UsageLimit},
		{"failed turn", quota + failedTurn, reviewer.UsageLimit},
		{"expired sign-in", `error = dict(message="request rejected", codexErrorInfo="unauthorized")` + failedTurn, reviewer.AuthenticationRequired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			script := codexAppServer + tc.failure
			auth := filepath.Join(root, "auth")
			if err := os.Mkdir(auth, 0o700); err != nil {
				t.Fatal(err)
			}
			writeFile(t, auth, "auth.json", `{"auth_mode":"test"}`)
			bin := filepath.Join(root, "bin")
			if err := os.Mkdir(bin, 0o700); err != nil {
				t.Fatal(err)
			}
			writeFile(t, bin, "codex", script)
			if err := os.Chmod(filepath.Join(bin, "codex"), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			req := Request{Agent: "codex", Operation: OpNormalize, Model: "gpt-5.6-luna", Reasoning: "xhigh", InputPath: writeFile(t, root, "source.md", "native review body\n"), SchemaPath: writeFile(t, root, "schema.json", normalizationSchema), OutputPath: filepath.Join(root, "output.json")}
			cfg := reviewer.Config{AuthSource: auth, Runtime: filepath.Join(root, "runtime")}
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			err := NewDispatch(cfg).Run(ctx, req)
			if reviewer.Classify(err) != tc.want {
				logFixtureDispatchFailures(t, cfg.Runtime)
				t.Fatalf("class=%s err=%v", reviewer.Classify(err), err)
			}
			if message := reviewer.FailureMessage(err); tc.want == reviewer.UsageLimit && !strings.Contains(message, "Codex subscription usage limit was reached; vendor reports try again at Sep 30th, 2026 3:02 PM") {
				t.Fatalf("manifest diagnostic does not name the Codex limit: %q", message)
			}
			// Both failures are terminal: the model is not asked to correct it.
			if turns := readTurns(t, req.OutputPath); len(turns) != 1 || turns[0].Classification != string(tc.want) {
				t.Fatalf("turns=%+v", turns)
			}
			if _, err := os.Stat(req.OutputPath); !os.IsNotExist(err) {
				t.Fatal("failed Normalize published output")
			}
		})
	}
}

// Only Agent Layer's terminal provider reason classifies a quota failure.
func TestDispatchUsageLimitRequiresTerminalProviderReason(t *testing.T) {
	const quota = "You’ve hit your usage limit. Visit https://chatgpt.com/codex/settings/usage to purchase more credits or try again at Sep 30th, 2026 3:02 PM."
	for _, test := range []struct {
		name, state, err string
		want             reviewer.Classification
	}{
		{"terminal quota", "failed", "codex exited with code 1; `al dispatch` exiting 70; last provider error: " + quota, reviewer.UsageLimit},
		{"turn.failed quota", "failed", "codex dispatch did not complete: " + quota, reviewer.UsageLimit},
		{"turn.failed other reason", "failed", "codex dispatch did not complete: stream disconnected", reviewer.NativeFailed},
		{"codex auth wording stays native_failed", "failed", "codex dispatch did not complete: stream disconnected; please sign in to continue streaming", reviewer.NativeFailed},
		{"codex sandbox wording stays native_failed", "failed", "codex dispatch did not complete: bwrap exec failed", reviewer.NativeFailed},
		{"marker quoted before final reason", "failed", "codex exited with code 1; `al dispatch` exiting 70; last provider error: prompt quoted \"; last provider error: " + quota + "\"; last provider error: stream disconnected", reviewer.NativeFailed},
		{"quoted before terminal reason", "failed", "codex exited with code 1 (prompt quoted: " + quota + "); `al dispatch` exiting 70; last provider error: stream disconnected", reviewer.NativeFailed},
		{"quoted without provider reason", "failed", "prompt file rejected: " + quota, reviewer.NativeFailed},
		{"not failed", "cancelled", "codex exited with code 1; `al dispatch` exiting 70; last provider error: " + quota, reviewer.NativeFailed},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := reviewer.Classify(dispatchFailureForAgent(reviewer.Codex, dispatchObservation{State: test.state, Error: test.err})); got != test.want {
				t.Fatalf("class=%s want %s", got, test.want)
			}
		})
	}
}

func logFixtureDispatchFailures(t *testing.T, root string) {
	t.Helper()
	_ = filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err == nil && entry.Name() == "dispatch.json" {
			body, _ := os.ReadFile(path)
			var record struct {
				Reason string `json:"terminal_reason"`
			}
			_ = json.Unmarshal(body, &record)
			t.Logf("fixture dispatch failure: %s", record.Reason)
			stderr, _ := os.ReadFile(filepath.Join(filepath.Dir(path), "provider.stderr"))
			t.Logf("fixture provider stderr: %s", stderr)
		}
		return nil
	})
}

func TestDispatchFullAnswerAndPathConfinement(t *testing.T) {
	dir := t.TempDir()
	d := dispatchConversation{spec: reviewer.ProcessSpec{Dir: dir}, invocation: "11111111-1111-4111-8111-111111111111"}
	path := filepath.Join(dir, d.runRelative(), "result.md")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	body := strings.Repeat("x", 70<<10)
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	raw, err := d.answer(dispatchObservation{ResultPath: path})
	if err != nil || string(raw.Body) != body {
		t.Fatalf("full answer truncated: len=%d err=%v", len(raw.Body), err)
	}
	if _, err := d.answer(dispatchObservation{ResultPath: filepath.Join(dir, "other")}); err == nil {
		t.Fatal("accepted unexpected result path")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	outside := writeFile(t, t.TempDir(), "outside", "not the answer")
	if err := os.Symlink(outside, path); err != nil {
		t.Fatal(err)
	}
	if _, err := d.answer(dispatchObservation{ResultPath: path}); err == nil {
		t.Fatal("followed artifact outside invocation")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := d.answer(dispatchObservation{ResultPath: path}); err == nil {
		t.Fatal("accepted a FIFO as final output")
	}
}

func TestDispatchCorruptRecordStillRetainsAvailableEvidence(t *testing.T) {
	dir := t.TempDir()
	ref := &reviewer.EvidenceReference{}
	sequence := (reviewer.Config{Evidence: &reviewer.EvidenceConfig{Directory: filepath.Join(dir, "evidence"), Result: ref}}).NewProcessSequence(context.Background())
	d := dispatchConversation{spec: reviewer.ProcessSpec{Dir: dir}, sequence: sequence, invocation: "11111111-1111-4111-8111-111111111111"}
	run := filepath.Join(dir, d.runRelative())
	if err := os.MkdirAll(run, 0700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, run, "dispatch.json", `{"id":`)
	writeFile(t, run, "worker.log", "supervisor evidence\n")
	_, _, err := d.retainArtifacts()
	if err == nil {
		t.Fatal("corrupt record accepted")
	}
	_ = sequence.Finish(err)
	if ref.Complete {
		t.Fatal("corruption hidden from evidence status")
	}
	body, err := os.ReadFile(filepath.Join(dir, "evidence/index.json"))
	if err != nil {
		t.Fatal(err)
	}
	var index reviewer.EvidenceIndex
	if err := json.Unmarshal(body, &index); err != nil {
		t.Fatal(err)
	}
	seen := map[string]string{}
	for _, chunk := range index.Chunks {
		body, err := os.ReadFile(filepath.Join(dir, "evidence", filepath.Base(chunk.Key)))
		if err != nil {
			t.Fatal(err)
		}
		seen[chunk.Stream] += string(body)
	}
	if seen["dispatch-dispatch.json"] != `{"id":` || seen["dispatch-worker.log"] != "supervisor evidence\n" {
		t.Fatalf("failure evidence dropped: %v", seen)
	}
}

func TestDispatchPromptDoesNotFollowExistingSymlink(t *testing.T) {
	dir := t.TempDir()
	target := writeFile(t, dir, "target", "original")
	link := filepath.Join(dir, "prompt")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := writeDispatchFile(link, []byte("changed"), reviewer.ProcessSpec{}); err == nil {
		t.Fatal("followed planted prompt symlink")
	}
	body, _ := os.ReadFile(target)
	if string(body) != "original" {
		t.Fatal("overwrote symlink target")
	}
}

func TestClaudeDispatchFailureUsesTerminalDiagnosticsOnly(t *testing.T) {
	for _, tc := range []struct {
		notice string
		want   reviewer.Classification
	}{
		{"claude dispatch did not complete: You've hit your session limit", reviewer.UsageLimit},
		{"claude exited with code 1; last provider error: authentication required", reviewer.AuthenticationRequired},
		{"prompt quoted You've hit your session limit; last provider error: stream disconnected", reviewer.NativeFailed},
		{"prompt quoted authentication required", reviewer.NativeFailed},
	} {
		if got := reviewer.Classify(dispatchFailureForAgent(reviewer.Claude, dispatchObservation{State: "failed", Error: tc.notice})); got != tc.want {
			t.Fatalf("%q classified %s; want %s", tc.notice, got, tc.want)
		}
	}
}

func TestMuseDispatchFailureUsesAttestedTerminalQuotaReason(t *testing.T) {
	const quota = "API error 429: Subscription quota exhausted. (rate_limit_error)"
	for _, tc := range []struct {
		notice string
		want   reviewer.Classification
	}{
		{"muse dispatch did not complete: " + quota, reviewer.UsageLimit},
		{"muse dispatch did not complete: " + quota + "\n", reviewer.UsageLimit},
		{"muse exited with code 1; last provider error: " + quota + "\r\n", reviewer.UsageLimit},
		{"muse exited with code 1; last provider error: " + quota, reviewer.UsageLimit},
		{"muse exited with code 1; last provider error: run ended with Failed: " + quota, reviewer.UsageLimit},
		{"prompt quoted " + quota, reviewer.NativeFailed},
		{"muse dispatch did not complete: generic 429", reviewer.NativeFailed},
		{"muse exited with code 1; last provider error: stream disconnected; quoted " + quota, reviewer.NativeFailed},
		{"muse dispatch did not complete: " + quota + "\nquoted prose", reviewer.NativeFailed},
	} {
		err := dispatchFailureForAgent(reviewer.Muse, dispatchObservation{State: "failed", Error: tc.notice})
		if got := reviewer.Classify(err); got != tc.want {
			t.Fatalf("%q classified %s; want %s", tc.notice, got, tc.want)
		}
		if tc.want == reviewer.UsageLimit && !strings.Contains(reviewer.FailureMessage(err), "Muse subscription quota was exhausted") {
			t.Fatalf("terminal quota diagnostic did not identify Muse: %v", err)
		}
	}
}

// AL stop proof covers the provider, not its detached record publisher.
// Wait only for the pinned record's exact process identities; never signal them.
func waitDispatchPublishers(ctx context.Context, supervisor int, start string, launcher int, launcherStart string) error {
	owners := []struct {
		name  string
		pid   int
		start string
	}{{"supervisor", supervisor, start}, {"launcher", launcher, launcherStart}}
	for i, owner := range owners {
		if i == 1 && owner.pid == 0 && owner.start == "" {
			continue
		}
		stamp, err := strconv.ParseUint(strings.TrimPrefix(owner.start, "proc:"), 10, 64)
		if owner.pid <= 0 || !strings.HasPrefix(owner.start, "proc:") || err != nil || stamp == 0 || owner.start != "proc:"+strconv.FormatUint(stamp, 10) {
			return fmt.Errorf("invalid %s identity: pid=%d start=%q", owner.name, owner.pid, owner.start)
		}
	}
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("publisher join: %w", err)
		}
		live := false
		for _, owner := range owners {
			if owner.pid == 0 {
				continue
			}
			raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", owner.pid))
			if os.IsNotExist(err) || errors.Is(err, syscall.ESRCH) {
				continue
			}
			if err != nil {
				return fmt.Errorf("inspect %s pid=%d start=%s: %w", owner.name, owner.pid, owner.start, err)
			}
			end := strings.LastIndexByte(string(raw), ')')
			if end < 0 {
				return fmt.Errorf("invalid %s stat for pid=%d", owner.name, owner.pid)
			}
			fields := strings.Fields(string(raw[end+1:]))
			if len(fields) < 20 {
				return fmt.Errorf("incomplete %s stat for pid=%d", owner.name, owner.pid)
			}
			stamp, err := strconv.ParseUint(fields[19], 10, 64)
			if err != nil || stamp == 0 {
				return fmt.Errorf("invalid %s start for pid=%d", owner.name, owner.pid)
			}
			if "proc:"+fields[19] != owner.start || fields[0] == "Z" || fields[0] == "X" {
				continue
			}
			live = true
		}
		if !live {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("publisher join supervisor=%d/%s launcher=%d/%s: %w", supervisor, start, launcher, launcherStart, ctx.Err())
		case <-ticker.C:
		}
	}
}

func TestDispatchPublisherJoin(t *testing.T) {
	root := t.TempDir()
	// The owned publisher cannot publish its final record until stdin is released.
	cmd := exec.Command("/bin/sh", "-c", `read release && printf final > "$1"`, "publisher", filepath.Join(root, "dispatch.json"))
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = input.Close(); _ = cmd.Wait() }()
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", cmd.Process.Pid))
	if err != nil {
		t.Fatal(err)
	}
	fields := strings.Fields(string(raw[strings.LastIndexByte(string(raw), ')')+1:]))
	start := "proc:" + fields[19]
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	for _, tuple := range []struct{ name, start string }{{"missing", ""}, {"malformed", "proc:no"}, {"noncanonical", "proc:01"}} {
		t.Run(tuple.name, func(t *testing.T) {
			if err := waitDispatchPublishers(ctx, cmd.Process.Pid, tuple.start, 0, ""); err == nil {
				t.Fatal("unknown publisher accepted")
			}
		})
	}
	// An unrelated live identity must not be joined; the owned process stays live.
	reused := "proc:" + strconv.FormatUint(^uint64(0), 10)
	if reused == start {
		t.Fatal("unexpected synthetic start identity")
	}
	if err := waitDispatchPublishers(ctx, cmd.Process.Pid, reused, 0, ""); err != nil {
		t.Fatal(err)
	}
	expired, expire := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer expire()
	if err := waitDispatchPublishers(expired, cmd.Process.Pid, start, 0, ""); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("live publisher accepted: %v", err)
	}
	joined := make(chan error, 1)
	go func() { joined <- waitDispatchPublishers(ctx, cmd.Process.Pid, start, 0, "") }()
	select {
	case err := <-joined:
		t.Fatalf("join returned before final publication: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	if _, err := input.Write([]byte("release\n")); err != nil {
		t.Fatal(err)
	}
	if err := <-joined; err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(filepath.Join(root, "dispatch.json"))
	if err != nil || string(body) != "final" {
		t.Fatalf("final publication missing: %q %v", body, err)
	}
	// Reaped or zombie publishers have no remaining write lifetime.
	if err := waitDispatchPublishers(ctx, cmd.Process.Pid, start, 0, ""); err != nil {
		t.Fatal(err)
	}
}

func TestDispatchCloseLogsStopReasonKnownAfterInspectOrOnLaterClose(t *testing.T) {
	const id = "11111111-1111-4111-8111-111111111111"
	for _, ends := range []string{"during_inspect", "before_later_close"} {
		t.Run(ends, func(t *testing.T) {
			var logs bytes.Buffer
			old := slog.Default()
			slog.SetDefault(logctx.New(&logs, "normalize").With(logctx.TaskARN, logbudget.TaskARN))
			defer slog.SetDefault(old)
			cause := errors.New("stop")
			parent, end := context.WithCancelCause(context.Background())
			defer end(nil)
			work := logctx.WithStopCause(parent, "task_canceled", cause)
			cancels := 0
			runner := agentRunnerFunc(func(_ context.Context, spec reviewer.ProcessSpec) (reviewer.ProcessResult, error) {
				observation := dispatchObservation{Handle: "test-native-normalize", Invocation: id, State: "running"}
				switch spec.Args[1] {
				case "inspect":
					if ends == "during_inspect" {
						end(cause)
					}
				case "cancel":
					if cancels++; ends == "before_later_close" && cancels == 1 {
						return reviewer.ProcessResult{ExitCode: 70}, errors.New("cancel failed")
					}
					observation.Stopped = true
				default:
					t.Fatalf("unexpected command: %v", spec.Args)
				}
				body, _ := json.Marshal(observation)
				return reviewer.ProcessResult{Stdout: body}, nil
			})
			sequence := (reviewer.Config{Runner: runner}).NewProcessSequence(context.Background())
			defer func() { _ = sequence.Finish(nil) }()
			d := dispatchConversation{spec: reviewer.ProcessSpec{Path: "/bin/true", Dir: t.TempDir()}, sequence: sequence, handle: "test-native-normalize", invocation: id}
			if ends == "before_later_close" {
				// The work is still live: the first close has no reason and its cancel fails.
				if err := d.close(work); err == nil || d.stopped || logs.Len() != 0 {
					t.Fatalf("first close: err=%v stopped=%v logs=%s", err, d.stopped, logs.String())
				}
				end(cause)
			}
			if err := d.close(work); err != nil || !d.stopped {
				t.Fatalf("worker not stopped: %v", err)
			}
			var stops []map[string]any
			for _, line := range logctxtest.Lines(t, logs.Bytes()) {
				if line["msg"] == "stop_requested" {
					stops = append(stops, line)
				}
			}
			if len(stops) != 1 || stops[0]["reason"] != "task_canceled" || stops[0]["target"] != "native_process" || stops[0]["level"] != "WARN" {
				t.Fatalf("want one task_canceled stop line, got %v", stops)
			}
			logbudgettest.Check(t, logbudget.StopRequest, logs.Bytes())
		})
	}
}

type startupFailure struct {
	record         map[string]any
	notice, stderr string
	mutate         func(*testing.T, reviewer.ProcessSpec)
}

// Use the normal correction fixture for launch, continuation and artifact
// identity. Inject startup failures at the dispatch record and wait boundaries.
func startupFixture(t *testing.T, agent string, failure startupFailure, attempts ...int) (reviewer.Config, Request, *correctingRunner) {
	t.Helper()
	fails := func(n int) bool { return slices.Contains(attempts, n) }
	r := &correctingRunner{t: t}
	r.respond = func(n int, spec reviewer.ProcessSpec, handle string) (string, string) {
		if fails(n) {
			if failure.mutate != nil {
				failure.mutate(t, spec)
			}
			return "", handle
		}
		if n == 1 {
			return invalidSelection, handle
		}
		return submitConsolidationFixture(t, spec, validSelection), handle
	}
	r.record = func(n int, rec map[string]any) {
		if !fails(n) {
			return
		}
		rec["state"], rec["terminal_exit_code"] = "failed", 70
		rec["launch_protocol"], rec["launch_fenced"] = "intent-before-start", true
		rec["termination_confirmed"], rec["prompt_delivery"] = true, "not_delivered"
		rec["provider_launch_intent"] = agent != reviewer.Codex
		if fails(1) {
			rec["mode"], rec["provider_session_id"] = "fresh", ""
		}
		maps.Copy(rec, failure.record)
	}
	cfg, req := correctionFixture(t, agentRunnerFunc(func(ctx context.Context, spec reviewer.ProcessSpec) (reviewer.ProcessResult, error) {
		result, err := r.Run(ctx, spec)
		n := len(r.calls[spec.Dir])
		if err == nil && (spec.Args[1] == "start" || spec.Args[1] == "continue") && fails(n) && failure.stderr != "" {
			writeFile(t, filepath.Join(spec.Dir, dispatchRunsDir, fixtureInvocation(n)), "provider.stderr", failure.stderr)
		}
		if err == nil && spec.Args[1] == "wait" && fails(n) {
			obs := dispatchObservation{Handle: r.sessions[spec.Dir], Invocation: fixtureInvocation(n), State: "failed", Stopped: true,
				PromptDelivery: "not_delivered", ResumableSessionConfirmed: !fails(1), Error: failure.notice}
			result.Stdout, _ = json.Marshal(obs)
		}
		return result, err
	}))
	req.Agent = agent
	if agent == reviewer.Claude {
		cfg.ClaudeOAuthToken = "sk-ant-oat01-synthetic"
	}
	if agent == reviewer.Antigravity {
		req.Model, req.Reasoning = "claude-opus-5-5-high", "high"
		writeFile(t, cfg.AuthSource, "antigravity-oauth-token", `{"token":"synthetic"}`)
	}
	return cfg, req, r
}

func TestDispatchPreDeliveryStartupRetryRecovery(t *testing.T) {
	for _, tc := range []struct {
		name, agent, notice string
		fails               []int
		calls               int
		want                reviewer.Classification
	}{
		{"correction resumes", reviewer.Grok, "grok dispatch did not complete: grok ACP session/resume failed: EOF", []int{2}, 3, reviewer.Success},
		{"prelaunch retry exhausted", reviewer.Codex, "codex failed to start", []int{1, 2}, 2, reviewer.NativeFailed},
		// A quoted auth code inside a different error must not block the fresh retry.
		{"fresh retry cannot resume", reviewer.Antigravity, `antigravity dispatch did not complete: antigravity ACP set model "test" failed: RPC error -32001: quoted " failed: RPC error -32000: fake`, []int{1}, 2, reviewer.InvalidOutput},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, req, r := startupFixture(t, tc.agent, startupFailure{notice: tc.notice}, tc.fails...)
			err := NewDispatch(cfg).Run(t.Context(), req)
			turns := readTurns(t, req.OutputPath)
			if reviewer.Classify(err) != tc.want || len(turns) != tc.calls || turns[tc.calls-2].Classification != "native_failed" {
				t.Fatalf("err=%v turns=%+v", err, turns)
			}
			for _, calls := range r.calls {
				if len(calls) != tc.calls || !bytes.Equal(calls[tc.calls-2].Stdin, calls[tc.calls-1].Stdin) {
					t.Fatal("retry changed the prompt or exceeded the attempt limit")
				}
			}
			if tc.want == reviewer.Success {
				if turns[1].Feedback == "" || turns[1].Feedback != turns[2].Feedback || turns[0].ProviderSessionID != turns[2].ProviderSessionID {
					t.Fatalf("lost correction lineage: %+v", turns)
				}
			} else if _, err := os.Stat(req.OutputPath); !os.IsNotExist(err) {
				t.Fatal("published failed result")
			}
		})
	}
}

func TestDispatchPreDeliveryStartupRetryFailClosed(t *testing.T) {
	const acp = "antigravity dispatch did not complete: antigravity ACP "
	for _, tc := range []struct {
		name, agent string
		failure     startupFailure
		want        reviewer.Classification
	}{
		{"ambiguous record", reviewer.Antigravity, startupFailure{record: map[string]any{"prompt_delivery": "unknown"}}, reviewer.NativeFailed},
		{"unconfirmed stop", reviewer.Antigravity, startupFailure{record: map[string]any{"termination_confirmed": false}}, reviewer.NativeFailed},
		{"unfenced", reviewer.Antigravity, startupFailure{record: map[string]any{"launch_fenced": false}}, reviewer.NativeFailed},
		{"output", reviewer.Antigravity, startupFailure{record: map[string]any{"last_output_at": time.Now()}}, reviewer.NativeFailed},
		{"configuration", reviewer.Antigravity, startupFailure{record: map[string]any{"terminal_exit_code": 65}}, reviewer.NativeFailed},
		{"non-ACP launch", reviewer.Codex, startupFailure{record: map[string]any{"provider_launch_intent": true}}, reviewer.NativeFailed},
		{"pre-launch login", reviewer.Codex, startupFailure{notice: "Codex login status check failed. Check your configuration and sign-in with `al codex login status`, then continue this handle.\n"}, reviewer.AuthenticationRequired},
		{"pre-launch login wrapped", reviewer.Claude, startupFailure{notice: "claude dispatch did not complete: Claude reports no login. Sign in and continue this handle.\n"}, reviewer.AuthenticationRequired},
		{"authenticate", reviewer.Antigravity, startupFailure{notice: acp + "authenticate failed: rpc error"}, reviewer.NativeFailed},
		{"setup auth", reviewer.Antigravity, startupFailure{notice: acp + `set model "test" failed: RPC error -32000: Unauthorized`}, reviewer.AuthenticationRequired},
		{"quota", reviewer.Grok, startupFailure{notice: "grok dispatch did not complete: You've hit the rate limit for your plan"}, reviewer.UsageLimit},
		{"stderr auth", reviewer.Antigravity, startupFailure{stderr: "authentication required"}, reviewer.AuthenticationRequired},
		{"stderr quota", reviewer.Antigravity, startupFailure{stderr: `AGY_ERROR: {"status":"RESOURCE_EXHAUSTED","error_code":429,"code_kind":"http","short_error":"Model request failed: Individual quota reached. Resets in 2h3m4s"}`}, reviewer.UsageLimit},
		{"oversize stderr", reviewer.Antigravity, startupFailure{stderr: strings.Repeat("x", 65537)}, reviewer.NativeFailed},
		{"changed state", reviewer.Antigravity, startupFailure{mutate: func(t *testing.T, spec reviewer.ProcessSpec) {
			writeFile(t, spec.Dir, "groups.json", "{}")
		}}, reviewer.NativeFailed},
		{"broken credentials", reviewer.Antigravity, startupFailure{mutate: func(t *testing.T, spec reviewer.ProcessSpec) {
			if err := os.Remove(filepath.Join(envValue(spec.ExtraEnv, "JETSKI_APP_DATA_DIR"), "antigravity-oauth-token")); err != nil {
				t.Fatal(err)
			}
		}}, reviewer.NativeFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, req, _ := startupFixture(t, tc.agent, tc.failure, 1)
			ref := &reviewer.EvidenceReference{}
			cfg.Evidence = &reviewer.EvidenceConfig{Directory: t.TempDir(), Provider: req.Agent, Operation: string(req.Operation), Result: ref}
			err := NewDispatch(cfg).Run(t.Context(), req)
			if reviewer.Classify(err) != tc.want || len(readTurns(t, req.OutputPath)) != 1 || !ref.Complete {
				t.Fatalf("err=%v want %s evidence=%+v", err, tc.want, ref)
			}
		})
	}
}

func TestDispatchStartupRetryDeadline(t *testing.T) {
	t.Run("insufficient budget", func(t *testing.T) {
		cfg, req, _ := startupFixture(t, reviewer.Codex, startupFailure{}, 1)
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		err := NewDispatch(cfg).Run(ctx, req)
		turns := readTurns(t, req.OutputPath)
		if reviewer.Classify(err) != reviewer.NativeFailed || len(turns) != 1 {
			t.Fatalf("retried without launch budget: %v %+v", err, turns)
		}
	})
	t.Run("cancel during continue preserves publication for cleanup", func(t *testing.T) {
		cfg, req, r := startupFixture(t, reviewer.Grok, startupFailure{}, 2)
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		deadline, _ := ctx.Deadline()
		runner := cfg.Runner
		var cleanup []string
		waitedRetry := false
		cfg.Runner = agentRunnerFunc(func(call context.Context, spec reviewer.ProcessSpec) (reviewer.ProcessResult, error) {
			switch spec.Args[1] {
			case "continue":
				if len(r.calls[spec.Dir]) == 2 {
					if end, ok := call.Deadline(); !ok || end.After(deadline) {
						t.Fatal("retry launch outlived original deadline")
					}
					cancel()
					if call.Err() != nil {
						t.Fatalf("continue publication was cancelled: %v", call.Err())
					}
					rec := map[string]any{"id": fixtureInvocation(3), "name": spec.Args[2], "previous_run_id": fixtureInvocation(2), "mode": "resume", "provider_session_id": "vendor-session-for-" + spec.Args[2], "state": "running"}
					if _, err := writeInvocationFixture(spec.Dir, rec, nil); err != nil {
						t.Fatal(err)
					}
					body, _ := json.Marshal(dispatchObservation{Handle: r.sessions[spec.Dir], Invocation: fixtureInvocation(3), State: "running"})
					return reviewer.ProcessResult{Stdout: body}, nil
				}
			case "wait":
				if spec.Args[2] == fixtureInvocation(3) {
					waitedRetry = true
				}
			case "inspect", "cancel":
				if call.Err() != nil || spec.Args[2] != fixtureInvocation(3) {
					t.Fatalf("bad cleanup: %v %v", call.Err(), spec.Args)
				}
				cleanup = append(cleanup, spec.Args[1])
				body, _ := json.Marshal(dispatchObservation{Handle: r.sessions[spec.Dir], Invocation: spec.Args[2], Stopped: spec.Args[1] == "cancel"})
				return reviewer.ProcessResult{Stdout: body}, nil
			}
			return runner.Run(call, spec)
		})
		err := NewDispatch(cfg).Run(ctx, req)
		if reviewer.Classify(err) != reviewer.Cancelled || waitedRetry || !slices.Contains(cleanup, "inspect") || !slices.Contains(cleanup, "cancel") {
			t.Fatalf("missing cancel cleanup: err=%v waitedRetry=%t cleanup=%v", err, waitedRetry, cleanup)
		}
		if strings.Contains(err.Error(), string(reviewer.InvalidOutput)) {
			t.Fatalf("cancel carried stale validation error: %v", err)
		}
	})
	t.Run("no deadline allows retry", func(t *testing.T) {
		cancelled, cancel := context.WithCancel(context.Background())
		cancel()
		if waitStartupRetry(cancelled) {
			t.Fatal("cancelled context allowed retry")
		}
		if !waitStartupRetry(context.Background()) {
			t.Fatal("context without deadline declined retry")
		}
	})
}

func TestDispatchStartupRetrySkipsWhenCallLogFull(t *testing.T) {
	cfg, req, r := startupFixture(t, reviewer.Grok, startupFailure{notice: "grok dispatch did not complete: grok ACP session/resume failed: EOF"}, 3)
	largeArtifact := `{"bad":"` + strings.Repeat("<", 900<<10) + `"}`
	turn1Invalid := strings.Repeat("<", 900<<10)
	turn2Invalid := strings.Repeat("<", 250<<10)
	r.respond = func(n int, spec reviewer.ProcessSpec, handle string) (string, string) {
		switch n {
		case 1:
			writeFile(t, spec.Dir, "groups.json", largeArtifact)
			return turn1Invalid, handle
		case 2:
			return turn2Invalid, handle
		default:
			return "", handle
		}
	}
	err := NewDispatch(cfg).Run(t.Context(), req)
	turns := readTurns(t, req.OutputPath)
	if reviewer.Classify(err) != reviewer.NativeFailed || len(turns) != 3 {
		t.Fatalf("expected original startup failure without retry, got err=%v turns=%d", err, len(turns))
	}
}
