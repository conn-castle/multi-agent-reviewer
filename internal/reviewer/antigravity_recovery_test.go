package reviewer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const recoveryConversation = "7c0b7af6-9405-47a0-a42c-7042fb5b78ee"

func TestAntigravityMalformedTerminalHasSpecificReason(t *testing.T) {
	for _, test := range []struct {
		name, stream, reason string
	}{
		{"empty", "", "stream_empty"},
		{"missing result", `{"event":"init"}`, "result_missing"},
		{"invalid result", `{"event":"result","result":null}`, "result_event_invalid"},
		{"invalid status", `{"event":"result","result":{"status":"OTHER"}}`, "result_status_invalid"},
		{"empty response", `{"event":"result","result":{"status":"SUCCESS","response":""}}`, "result_response_empty"},
		{"duplicate", `{"event":"result","result":{"status":"SUCCESS","response":"a"}}` + "\n" + `{"event":"result","result":{"status":"SUCCESS","response":"b"}}`, "result_duplicate"},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := extractAntigravityResult([]byte(test.stream))
			var classified *Error
			if !errors.As(err, &classified) || classified.Classification != InvalidOutput || classified.Reason != test.reason {
				t.Fatalf("failure=%v, want reason=%s", err, test.reason)
			}
		})
	}
}

func TestAntigravityServiceErrorIsNativeFailureNotMalformedOutput(t *testing.T) {
	// Observed 1.2.7 result: valid envelope, exit zero, answer-shaped prose,
	// but a terminal 503. Preserve the failure and do not publish or retry it.
	process := successfulRecoveryProcess()
	process.initial = recoveryStream(recoveryConversation, "ERROR", "Incomplete review text.", "API error (attempt 1): UNAVAILABLE (code 503): The service is currently unavailable.")
	adapter, req, _, _ := recoveryAdapter(t, process)
	err := adapter.Review(context.Background(), req)
	if Classify(err) != NativeFailed || len(process.specs) != 1 {
		t.Fatalf("service error misclassified or retried: %v, invocations=%d", err, len(process.specs))
	}
	if _, err := os.Stat(req.OutputPath); !os.IsNotExist(err) {
		t.Fatal("failed native result published answer-shaped prose")
	}
}

func TestAntigravityStructuredIndividualQuotaIsTerminalUsageLimit(t *testing.T) {
	// Observed native protocol: ERROR result, exit 3, and a structured stderr
	// diagnostic with HTTP 429 and retryable=true. Only the individual quota
	// notice establishes subscription exhaustion; retryable is not a request
	// to repeat already-started model work. Account details remain evidence only.
	const notice = "Model request failed: Individual quota reached. Resets in 75h0m2s; private@example.test"
	process := successfulRecoveryProcess()
	process.initial = recoveryStream(recoveryConversation, "ERROR", "Private incomplete review.", notice)
	process.stderr = antigravityQuotaDiagnostic("RESOURCE_EXHAUSTED", 429, "http", notice)
	process.exitCode = "3"
	adapter, req, dir, _ := recoveryAdapter(t, process)
	err := adapter.Review(context.Background(), req)
	var failed *Error
	if !errors.As(err, &failed) || failed.Classification != UsageLimit || failed.Reason != "native_usage_limit" || failed.Message != "subscription usage limit was reached; vendor reports reset in 75h0m2s" || failed.ExitCode == nil || *failed.ExitCode != 3 {
		t.Fatalf("quota diagnosis=%v", err)
	}
	if len(process.specs) != 1 {
		t.Fatalf("quota triggered another model invocation: %d", len(process.specs))
	}
	if _, statErr := os.Stat(req.OutputPath); !os.IsNotExist(statErr) {
		t.Fatal("quota failure published incomplete review")
	}
	index := readEvidenceIndex(t, dir)
	if index.Outcome != string(UsageLimit) || len(index.Invocations) != 1 || index.Invocations[0].Outcome != string(UsageLimit) || index.Invocations[0].ExitCode != 3 || index.Invocations[0].NativeStatus != "ERROR" {
		t.Fatal("native quota outcome or exit evidence was lost")
	}
	if strings.Contains(FailureSummary(err), "private") {
		t.Fatal("native account details copied into public diagnosis")
	}
}

func antigravityQuotaDiagnostic(status string, code int, kind, notice string) string {
	body, _ := json.Marshal(map[string]any{
		"status": status, "error_code": code, "code_kind": kind,
		"short_error": notice, "retryable": true, "error_id": "private-error-id",
	})
	return "AGY_ERROR: " + string(body) + "\n"
}

// A declared native ERROR result is described at the adapter from allowlisted
// status fields only. PR #32's 1.2.11 result exited zero; CLI 1.2.10 notes
// say other headless API failures exit 3. Both keep native_failed, so no
// usage-limit recovery is offered, and unrecognized native text stays private.
func TestAntigravityDeclaredErrorDescription(t *testing.T) {
	const observed = "API error (attempt 1): UNAVAILABLE (code 503): Deadline expired before operation could complete."
	for _, tc := range []struct {
		name, nativeError, exit, want, reason string
		exitCode                              *int
	}{
		{"observed exit zero", observed, "0", "Antigravity's model service was unavailable (UNAVAILABLE, code 503); the request timed out", "native_api_error", nil},
		{"observed exit three", observed, "3", "Antigravity's model service was unavailable (UNAVAILABLE, code 503); the request timed out", "native_api_error", ptr(3)},
		{"unrecognized detail", "API error (attempt 2): RESOURCE_EXHAUSTED (code 429): quota for project private-project-7 exceeded", "0", "Antigravity's model service was at capacity or limiting requests (RESOURCE_EXHAUSTED, code 429)", "native_api_error", nil},
		{"unrecognized status", "API error (attempt 1): PERMISSION_DENIED (code 403): caller private@example.test lacks access", "3", "Antigravity reported an error; check the saved provider output for this run", "native_error_result", ptr(3)},
		{"free-form error", "backend said: token ya29.private-value rejected", "0", "Antigravity reported an error; check the saved provider output for this run", "native_error_result", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			process := successfulRecoveryProcess()
			process.initial = recoveryStream(recoveryConversation, "ERROR", "Private answer-shaped review text.", tc.nativeError)
			process.exitCode = tc.exit
			adapter, req, _, _ := recoveryAdapter(t, process)
			err := adapter.Review(context.Background(), req)
			var failed *Error
			if !errors.As(err, &failed) || failed.Classification != NativeFailed || failed.Phase != "native_result" || failed.Message != tc.want || failed.Reason != tc.reason || len(process.specs) != 1 {
				t.Fatalf("err=%v invocations=%d", err, len(process.specs))
			}
			if (tc.exitCode == nil) != (failed.ExitCode == nil) || tc.exitCode != nil && *failed.ExitCode != *tc.exitCode {
				t.Fatalf("exit code=%v", failed.ExitCode)
			}
			summary := FailureSummary(err)
			for _, private := range []string{"private", "Private", "ya29", "quota for project"} {
				if strings.Contains(summary, private) {
					t.Fatalf("native text copied into diagnostic: %q", summary)
				}
			}
			if _, statErr := os.Stat(req.OutputPath); !os.IsNotExist(statErr) {
				t.Fatal("failed native result published output")
			}
		})
	}
}

func ptr(v int) *int { return &v }

// The observed 1.1.25 envelope had an init identity, a result identity, an
// answer-shaped response, ERROR, and this exact interruption diagnostic.
func recoveryStream(id, status, body, message string) string {
	return recoveryStreamEvents(id, status, body, message)
}

func recoveryJSONDelta(id, text string) string {
	body, _ := json.Marshal(map[string]any{
		"event": "step_update", "conversation_id": id,
		"step_update": map[string]any{"conversation_id": id, "text": text},
	})
	return string(body)
}

func recoveryStreamEvents(id, status, body, message string, events ...string) string {
	init, _ := json.Marshal(map[string]any{"event": "init", "conversation_id": id, "init": map[string]any{"model": "test-model"}})
	result, _ := json.Marshal(map[string]any{"event": "result", "result": map[string]any{
		"conversation_id": id, "status": status, "response": body, "error": message,
	}})
	parts := append([]string{string(init)}, events...)
	return strings.Join(append(parts, string(result), ""), "\n")
}

type recoveryProcess struct {
	stallTimeout                                                time.Duration
	waitDelay                                                   time.Duration
	initial, continuation, stderr, continuationStderr, exitCode string
	retry, retryExitCode                                        string
	refreshToken                                                string
	hang                                                        string
	readyFIFO                                                   string
	failContinuationLaunch                                      bool
	terminate                                                   func(int, *uint32) error
	terminateContainer                                          func() error
	specs                                                       []ProcessSpec
	deadlines                                                   []time.Time
	after                                                       func(int)
}

func (r *recoveryProcess) Run(ctx context.Context, spec ProcessSpec) (ProcessResult, error) {
	if r.stallTimeout > 0 {
		spec.antigravityStallTimeout = r.stallTimeout
	}
	r.specs = append(r.specs, spec)
	deadline, _ := ctx.Deadline()
	r.deadlines = append(r.deadlines, deadline)
	if r.failContinuationLaunch && len(r.specs) == 2 {
		return ProcessResult{}, classified("", "process", LaunchFailed, "native process could not start")
	}
	spec.ExtraEnv = append(append([]EnvAssignment(nil), spec.ExtraEnv...),
		EnvAssignment{Name: "AGY_TEST_INVOCATION", Value: strconv.Itoa(len(r.specs))},
		EnvAssignment{Name: "AGY_TEST_INITIAL", Value: r.initial},
		EnvAssignment{Name: "AGY_TEST_CONTINUATION", Value: r.continuation},
		EnvAssignment{Name: "AGY_TEST_STDERR", Value: r.stderr},
		EnvAssignment{Name: "AGY_TEST_CONTINUATION_STDERR", Value: r.continuationStderr},
		EnvAssignment{Name: "AGY_TEST_RETRY", Value: r.retry},
		EnvAssignment{Name: "AGY_TEST_RETRY_EXIT", Value: r.retryExitCode},
		EnvAssignment{Name: "AGY_TEST_REFRESH_TOKEN", Value: r.refreshToken},
		EnvAssignment{Name: "AGY_TEST_HANG", Value: r.hang},
		EnvAssignment{Name: "AGY_TEST_READY", Value: r.readyFIFO},
		EnvAssignment{Name: "AGY_TEST_EXIT", Value: r.exitCode})
	result, err := (NativeRunner{terminate: r.terminate, terminateContainer: r.terminateContainer, waitDelay: r.waitDelay}).Run(ctx, spec)
	if r.after != nil {
		r.after(len(r.specs))
	}
	return result, err
}

func recoveryAdapter(t *testing.T, process *recoveryProcess) (Reviewer, ReviewRequest, string, *EvidenceReference) {
	t.Helper()
	req, root := testRequest(t)
	bin := filepath.Join(root, "agy-test")
	// Each native process writes its own diagnostic and checks conversation
	// state retained under the same projected HOME before continuing.
	script := `#!/bin/sh
conversation=
diagnostic=
while [ "$#" -gt 0 ]; do
  case "$1" in
    --conversation) conversation="$2"; shift ;;
    --log-file) diagnostic="$2"; shift ;;
  esac
  shift
done
signal_ready() {
  if [ -n "$AGY_TEST_READY" ]; then printf x > "$AGY_TEST_READY"; fi
}
if [ -z "$conversation" ] && [ "${AGY_TEST_INVOCATION:-1}" = "1" ]; then
  printf 'original native diagnostic\n' > "$diagnostic"
  printf 'private same-session state\n' > "$HOME/session-proof"
  if [ -n "$AGY_TEST_REFRESH_TOKEN" ]; then
    printf '%s' "$AGY_TEST_REFRESH_TOKEN" > "$JETSKI_APP_DATA_DIR/antigravity-oauth-token"
  fi
  printf '%s' "$AGY_TEST_INITIAL"
  printf '%s' "$AGY_TEST_STDERR" >&2
  if [ "$AGY_TEST_HANG" = initial ]; then signal_ready; sleep 20; fi
  if [ "$AGY_TEST_HANG" = spin ]; then while :; do :; done; fi
  if [ "$AGY_TEST_HANG" = sigterm ]; then kill -TERM $$; fi
  if [ "$AGY_TEST_HANG" = hold-stdout ]; then sleep 20 2>/dev/null & fi
  if [ "$AGY_TEST_HANG" = hold-stderr ]; then sleep 20 >/dev/null & fi
elif [ -z "$conversation" ]; then
  test ! -e "$HOME/session-proof" || exit 21
  if [ -n "$AGY_TEST_REFRESH_TOKEN" ]; then
    test "$(cat "$JETSKI_APP_DATA_DIR/antigravity-oauth-token")" = "$AGY_TEST_REFRESH_TOKEN" || exit 22
  fi
  printf 'retry native diagnostic\n' > "$diagnostic"
  printf '%s' "$AGY_TEST_RETRY"
  exit "${AGY_TEST_RETRY_EXIT:-0}"
else
  test -f "$HOME/session-proof" || exit 19
  printf 'continuation native diagnostic\n' > "$diagnostic"
  printf '%s' "$AGY_TEST_CONTINUATION"
  printf '%s' "$AGY_TEST_CONTINUATION_STDERR" >&2
  if [ "$AGY_TEST_HANG" = continuation ]; then signal_ready; sleep 20; fi
fi
exit "${AGY_TEST_EXIT:-0}"
`
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	ref := &EvidenceReference{}
	dir := filepath.Join(root, "evidence")
	adapter := testAdapter(t, Antigravity, Config{
		Binary: bin, AuthSource: filepath.Join(root, "auth"), Runtime: filepath.Join(root, "runtime"), Runner: process,
		Evidence: &EvidenceConfig{Directory: dir, Prefix: "output", Provider: Antigravity, Model: req.Model, Reasoning: req.Reasoning, Operation: "review", Result: ref},
	})
	return adapter, req, dir, ref
}

func successfulRecoveryProcess() *recoveryProcess {
	return &recoveryProcess{
		initial:      recoveryStream(recoveryConversation, "ERROR", "Never publish this original answer-shaped text.", antigravityStreamInterrupted),
		continuation: recoveryStream(recoveryConversation, "SUCCESS", "Recovered native review.\n", ""),
	}
}

func TestAntigravityRecoveryPreservesNativeSessionDeadlineAndEvidence(t *testing.T) {
	process := successfulRecoveryProcess()
	adapter, req, dir, ref := recoveryAdapter(t, process)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	deadline, _ := ctx.Deadline()
	if err := adapter.Review(ctx, req); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(req.OutputPath)
	if err != nil || string(body) != "Recovered native review.\n" {
		t.Fatalf("normalization received %q, err=%v", body, err)
	}
	if len(process.specs) != 2 || !process.deadlines[0].Equal(deadline) || !process.deadlines[1].Equal(deadline) {
		t.Fatalf("invocations/deadline changed: %d %v", len(process.specs), process.deadlines)
	}
	first, second := process.specs[0], process.specs[1]
	if argValue(first.Args, "--print") != reviewInstruction(req) || argValue(first.Args, "--conversation") != "" ||
		argValue(second.Args, "--print") != "Please continue the task you were working on." || argValue(second.Args, "--conversation") != recoveryConversation {
		t.Fatalf("native commands changed: %v / %v", first.Args, second.Args)
	}
	if first.Dir != second.Dir || first.Credential != second.Credential || !reflect.DeepEqual(first.ExtraEnv, second.ExtraEnv) {
		t.Fatal("continuation changed native isolation")
	}
	for _, flag := range []string{"--model", "--effort", "--output-format"} {
		if argValue(first.Args, flag) != argValue(second.Args, flag) {
			t.Fatalf("continuation changed %s", flag)
		}
	}
	if !containsArg(first.Args, "--dangerously-skip-permissions") || !containsArg(second.Args, "--dangerously-skip-permissions") {
		t.Fatal("continuation must retain unattended execution")
	}
	if containsArg(first.Args, "--disable-slash-commands") || containsArg(second.Args, "--disable-slash-commands") {
		t.Fatal("initial and continued reviews must preserve native slash commands")
	}
	firstTimeout, _ := time.ParseDuration(argValue(first.Args, "--print-timeout"))
	secondTimeout, _ := time.ParseDuration(argValue(second.Args, "--print-timeout"))
	if secondTimeout >= firstTimeout || secondTimeout <= 0 {
		t.Fatalf("timeout reset: %s -> %s", firstTimeout, secondTimeout)
	}
	if filepath.Join(first.DiagnosticSources[0].Root, first.DiagnosticSources[0].Path) == filepath.Join(second.DiagnosticSources[0].Root, second.DiagnosticSources[0].Path) {
		t.Fatal("continuation reused a diagnostic file")
	}
	rawIndex, err := os.ReadFile(filepath.Join(dir, "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	index, err := DecodeEvidenceIndex(rawIndex)
	if err != nil {
		t.Fatal(err)
	}
	if !ref.Complete || ref.SHA256 == "" || !index.Complete || index.Outcome != "success" || len(index.Invocations) != 2 {
		t.Fatalf("recovered success or evidence lost: %+v %+v", ref, index)
	}
	for i, invocation := range index.Invocations {
		if invocation.Number != i+1 || invocation.ConversationID != recoveryConversation || invocation.ExitCode != 0 ||
			invocation.Started == nil || invocation.Finished == nil || invocation.Finished.Before(*invocation.Started) {
			t.Fatalf("process terminal identity/timing missing: %+v", invocation)
		}
	}
	if index.Invocations[0].NativeStatus != "ERROR" || index.Invocations[0].Outcome != "native_failed" ||
		index.Invocations[1].NativeStatus != "SUCCESS" || index.Invocations[1].Outcome != "success" {
		t.Fatalf("native statuses lost: %+v", index.Invocations)
	}
	streams := map[string]string{}
	keys := map[string]bool{}
	for _, chunk := range index.Chunks {
		if keys[chunk.Key] {
			t.Fatal("overwritten evidence chunk")
		}
		keys[chunk.Key] = true
		data, err := os.ReadFile(filepath.Join(dir, filepath.Base(chunk.Key)))
		if err != nil || sha256Hex(data) != chunk.SHA256 || len(data) != chunk.Bytes {
			t.Fatalf("chunk integrity failed: %s %v", chunk.Key, err)
		}
		streams[fmt.Sprintf("%d/%s", chunk.Invocation, chunk.Stream)] += string(data)
	}
	for key, want := range map[string]string{
		"1/stdout": "Never publish this original answer-shaped text.", "2/stdout": "Recovered native review.",
		"1/diagnostic-1": "original native diagnostic", "2/diagnostic-1": "continuation native diagnostic",
		"1/invocation": req.BaseCommit, "2/invocation": recoveryConversation,
	} {
		if !strings.Contains(streams[key], want) {
			t.Fatalf("lost %s evidence: %q", key, streams[key])
		}
	}
	if ref.Path != "output/index.json" || ref.SHA256 != sha256Hex(rawIndex) || ref.SizeBytes != int64(len(rawIndex)) {
		t.Fatalf("local evidence reference does not match the decoded index: %+v", ref)
	}
}

func TestAntigravityNativeCancellationDoesNotRestart(t *testing.T) {
	for _, phase := range []string{"initial", "continuation"} {
		t.Run(phase, func(t *testing.T) {
			process := successfulRecoveryProcess()
			process.hang = phase
			adapter, req, dir, _ := recoveryAdapter(t, process)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			wantCalls := 1
			if phase == "continuation" {
				wantCalls = 2
			}
			process.readyFIFO = req.OutputPath + ".ready"
			if err := syscall.Mkfifo(process.readyFIFO, 0600); err != nil {
				t.Fatal(err)
			}
			pipe, err := os.OpenFile(process.readyFIFO, os.O_RDWR, 0600)
			if err != nil {
				t.Fatal(err)
			}
			defer pipe.Close()
			ready := make(chan error, 1)
			go func() {
				var marker [1]byte
				_, err := io.ReadFull(pipe, marker[:])
				ready <- err
				if err == nil {
					cancel()
				}
			}()
			err = adapter.Review(ctx, req)
			select {
			case readyErr := <-ready:
				if readyErr != nil {
					t.Fatalf("native readiness signal: %v", readyErr)
				}
			default:
				t.Fatalf("native %s process did not signal readiness before cancellation: %v", phase, err)
			}
			if Classify(err) != Cancelled || len(process.specs) != wantCalls {
				t.Fatalf("calls=%d err=%v", len(process.specs), err)
			}
			index := readEvidenceIndex(t, dir)
			last := index.Invocations[len(index.Invocations)-1]
			if index.Outcome != "cancelled" || last.Outcome != "cancelled" || last.Finished == nil {
				t.Fatalf("cancelled process evidence lost: %+v", index)
			}
			if _, err := os.Stat(req.OutputPath); !os.IsNotExist(err) {
				t.Fatal("cancelled success-shaped output published")
			}
		})
	}
}

func TestAntigravityRecoveryReportsIndexFailureWithoutDiscardingNativeOutcome(t *testing.T) {
	for _, success := range []bool{true, false} {
		t.Run(fmt.Sprintf("success=%t", success), func(t *testing.T) {
			process := successfulRecoveryProcess()
			if !success {
				process.continuation = process.initial
			}
			adapter, req, dir, ref := recoveryAdapter(t, process)
			// Occupy the immutable index identity only after both processes have
			// run. Chunk writes can still succeed; terminal index publication fails.
			const existing = "pre-existing immutable evidence must not be overwritten"
			process.after = func(attempt int) {
				if attempt != 2 {
					return
				}
				if err := os.MkdirAll(dir, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "index.json"), []byte(existing), 0600); err != nil {
					t.Fatal(err)
				}
			}
			err := adapter.Review(context.Background(), req)
			want := NativeFailed
			if success {
				want = Success
			}
			if Classify(err) != want || len(process.specs) != 2 {
				t.Fatalf("capture replaced native outcome: calls=%d err=%v", len(process.specs), err)
			}
			if ref.Complete || ref.Gap != "execution evidence index storage failed" || ref.SHA256 != "" || ref.SizeBytes != 0 {
				t.Fatalf("index failure not reported to downstream manifest: %+v", ref)
			}
			body, readErr := os.ReadFile(filepath.Join(dir, "index.json"))
			if readErr != nil || string(body) != existing {
				t.Fatalf("immutable identity overwritten: %q %v", body, readErr)
			}
			if success {
				output, inspectErr := InspectNativeFile(Antigravity, req.OutputPath)
				if inspectErr != nil || output.Classification != Success || string(output.Body) != "Recovered native review.\n" {
					t.Fatalf("capture failure discarded useful review: %+v %v", output, inspectErr)
				}
			} else if !strings.Contains(FailureMessage(err), "response was interrupted before the review finished") {
				t.Fatalf("capture replaced useful native failure: %v", err)
			}
		})
	}
}

func TestAntigravityDoesNotRecoverUnrelatedOrAmbiguousFailures(t *testing.T) {
	valid := successfulRecoveryProcess().initial
	otherID := "11111111-2222-3333-4444-555555555555"
	tests := []struct {
		name, stream, stderr, exit string
	}{
		{name: "auth", stream: recoveryStream(recoveryConversation, "ERROR", "", "Authentication required")},
		{name: "permission", stream: recoveryStream(recoveryConversation, "ERROR", "", "Permission denied")},
		{name: "model", stream: recoveryStream(recoveryConversation, "ERROR", "", "Invalid model")},
		{name: "generic network error", stream: recoveryStream(recoveryConversation, "ERROR", "", "Connection reset")},
		{name: "native timeout", stream: recoveryStream(recoveryConversation, "ERROR", "", "Print timeout exceeded")},
		{name: "absent identity", stream: recoveryStream("", "ERROR", "", antigravityStreamInterrupted)},
		{name: "option identity", stream: recoveryStream("--continue", "ERROR", "", antigravityStreamInterrupted)},
		{name: "path identity", stream: recoveryStream("../other-session", "ERROR", "", antigravityStreamInterrupted)},
		{name: "mismatched identity", stream: strings.Replace(valid, recoveryConversation, otherID, 1)},
		{name: "missing init", stream: strings.SplitN(valid, "\n", 2)[1]},
		{name: "duplicate result", stream: valid + strings.SplitN(valid, "\n", 2)[1]},
		{name: "trailing corrupt envelope", stream: valid + "{broken\n"},
		{name: "explicit error event", stream: strings.Replace(valid, "\n", "\n{\"event\":\"error\"}\n", 1)},
		{name: "unrecognized event kind", stream: strings.Replace(valid, "\n", "\n{\"event\":\"diagnostic\"}\n", 1)},
		{name: "duplicate conversation key", stream: strings.Replace(valid, `"conversation_id":`, `"conversation_id":"`+otherID+`","conversation_id":`, 1)},
		{name: "invalid utf8", stream: valid + string([]byte{0xff})},
		{name: "process failure", stream: valid, exit: "2"},
		{name: "contradictory auth diagnostic", stream: valid, stderr: "Authentication required\n"},
		{name: "contradictory permission diagnostic", stream: valid, stderr: "Permission denied\n"},
		{name: "contradictory model diagnostic", stream: valid, stderr: "Invalid model\n"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			process := successfulRecoveryProcess()
			process.initial, process.stderr, process.exitCode = test.stream, test.stderr, test.exit
			adapter, req, _, _ := recoveryAdapter(t, process)
			if err := adapter.Review(context.Background(), req); err == nil {
				t.Fatal("failed native review accepted")
			}
			if len(process.specs) != 1 {
				t.Fatalf("ambiguous failure continued: %d invocations", len(process.specs))
			}
			if _, err := os.Stat(req.OutputPath); !os.IsNotExist(err) {
				t.Fatal("error response published")
			}
		})
	}
}

func TestAntigravityContinuationMustSucceedInOriginalConversation(t *testing.T) {
	for _, test := range []struct{ name, output string }{
		{"second interruption", successfulRecoveryProcess().initial},
		{"different session", recoveryStream("11111111-2222-3333-4444-555555555555", "SUCCESS", "wrong conversation", "")},
		{"missing identity", `{"event":"result","result":{"status":"SUCCESS","response":"unbound success"}}`},
		{"success with error", recoveryStream(recoveryConversation, "SUCCESS", "contradictory success", antigravityStreamInterrupted)},
	} {
		t.Run(test.name, func(t *testing.T) {
			process := successfulRecoveryProcess()
			process.continuation = test.output
			adapter, req, dir, _ := recoveryAdapter(t, process)
			err := adapter.Review(context.Background(), req)
			if err == nil || len(process.specs) != 2 {
				t.Fatalf("bounded failed continuation: calls=%d err=%v", len(process.specs), err)
			}
			if test.name == "second interruption" && !strings.Contains(FailureMessage(err), "response was interrupted before the review finished") {
				t.Fatalf("lost useful safe error: %v", err)
			}
			if _, err := os.Stat(req.OutputPath); !os.IsNotExist(err) {
				t.Fatal("failed continuation published")
			}
			index := readEvidenceIndex(t, dir)
			if len(index.Invocations) != 2 || index.Outcome == "success" || !index.Complete {
				t.Fatalf("failed continuation evidence: %+v", index)
			}
		})
	}
}

func TestAntigravityRecoveryDeadlineCancellationAndMutation(t *testing.T) {
	for _, name := range []string{"insufficient deadline", "cancel during wait", "checkout mutation"} {
		t.Run(name, func(t *testing.T) {
			process := successfulRecoveryProcess()
			adapter, req, dir, _ := recoveryAdapter(t, process)
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			want := InvalidOutput
			switch name {
			case "insufficient deadline":
				var shorter context.CancelFunc
				ctx, shorter = context.WithTimeout(ctx, 2*time.Second)
				defer shorter()
				want = TimedOut
			case "cancel during wait":
				process.after = func(int) { time.AfterFunc(50*time.Millisecond, cancel) }
				want = Cancelled
			case "checkout mutation":
				process.after = func(int) {
					if err := os.WriteFile(filepath.Join(req.CheckoutPath, "README"), []byte("mutated\n"), 0644); err != nil {
						t.Fatal(err)
					}
				}
			}
			err := adapter.Review(ctx, req)
			if Classify(err) != want || len(process.specs) != 1 {
				t.Fatalf("calls=%d class=%s err=%v", len(process.specs), Classify(err), err)
			}
			if readEvidenceIndex(t, dir).Outcome != string(want) {
				t.Fatal("evidence lost overall failure")
			}
		})
	}
}

const splitKeyPayload = "QUJDREVGR0hJSktMTU5PUA=="

func TestAntigravityContinuationWithholdsPrivateKeySplitAcrossInvocations(t *testing.T) {
	for _, firstDelta := range []string{"-----BEGIN PRIVATE KEY-----", "note -----BEGIN PRIVATE KEY-----"} {
		t.Run(firstDelta, func(t *testing.T) {
			process := successfulRecoveryProcess()
			process.initial = recoveryStreamEvents(recoveryConversation, "ERROR", "Never publish this original answer-shaped text.", antigravityStreamInterrupted,
				recoveryJSONDelta(recoveryConversation, firstDelta))
			process.continuation = recoveryStreamEvents(recoveryConversation, "SUCCESS", "Recovered native review.\n", "",
				recoveryJSONDelta(recoveryConversation, splitKeyPayload+"\n"))
			process.stderr = "-----BEGIN PRIVATE KEY-----\n"
			process.continuationStderr = splitKeyPayload + "\n-----END PRIVATE KEY-----\n"
			adapter, req, dir, ref := recoveryAdapter(t, process)
			if err := adapter.Review(context.Background(), req); err != nil {
				t.Fatal(err)
			}
			body, err := os.ReadFile(req.OutputPath)
			if err != nil || string(body) != "Recovered native review.\n" {
				t.Fatalf("normalization received %q, err=%v", body, err)
			}
			if !ref.Complete {
				t.Fatalf("capture incomplete: %+v", ref)
			}
			var retained strings.Builder
			for _, chunk := range readEvidenceIndex(t, dir).Chunks {
				data, err := os.ReadFile(filepath.Join(dir, filepath.Base(chunk.Key)))
				if err != nil {
					t.Fatal(err)
				}
				retained.Write(data)
			}
			if strings.Contains(retained.String(), splitKeyPayload) {
				t.Fatal("continuation uploaded unredacted private-key payload")
			}
		})
	}
}

func TestAntigravityContinuationWithholdsUnterminatedPrivateKeyHeader(t *testing.T) {
	process := successfulRecoveryProcess()
	process.stderr = "-----BEGIN PRIVATE KEY-----"
	process.continuationStderr = splitKeyPayload + "\n-----END PRIVATE KEY-----\n"
	adapter, req, dir, ref := recoveryAdapter(t, process)
	if err := adapter.Review(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(req.OutputPath)
	if err != nil || string(body) != "Recovered native review.\n" {
		t.Fatalf("normalization received %q, err=%v", body, err)
	}
	if !ref.Complete {
		t.Fatalf("capture incomplete: %+v", ref)
	}
	var retained strings.Builder
	for _, chunk := range readEvidenceIndex(t, dir).Chunks {
		data, err := os.ReadFile(filepath.Join(dir, filepath.Base(chunk.Key)))
		if err != nil {
			t.Fatal(err)
		}
		retained.Write(data)
	}
	if strings.Contains(retained.String(), splitKeyPayload) {
		t.Fatal("unterminated private-key header leaked continuation payload")
	}
}

func TestAntigravityDoesNotPublishDuplicateResultStatus(t *testing.T) {
	req, root := testRequest(t)
	auth := filepath.Join(root, "auth")
	if err := os.Mkdir(auth, 0o700); err != nil {
		t.Fatal(err)
	}
	adapter := testAdapter(t, Antigravity, Config{
		Binary: "/bin/true", AuthSource: auth, Runtime: filepath.Join(root, "runtime"),
		Runner: &captureRunner{stdout: []byte(`{"event":"result","result":{"status":"ERROR","status":"SUCCESS","response":"do not publish this body"}}`)},
	})
	if err := adapter.Review(context.Background(), req); err == nil {
		t.Fatal("duplicate status published")
	}
	if _, err := os.Stat(req.OutputPath); !os.IsNotExist(err) {
		t.Fatal("duplicate-status body published")
	}
}

func TestAntigravityContinuationLaunchFailureKeepsOriginalNativeTiming(t *testing.T) {
	process := successfulRecoveryProcess()
	process.failContinuationLaunch = true
	adapter, req, dir, _ := recoveryAdapter(t, process)
	err := adapter.Review(context.Background(), req)
	if Classify(err) != LaunchFailed || len(process.specs) != 2 {
		t.Fatalf("calls=%d class=%s err=%v", len(process.specs), Classify(err), err)
	}
	if _, err := os.Stat(req.OutputPath); !os.IsNotExist(err) {
		t.Fatal("failed continuation published")
	}
	index := readEvidenceIndex(t, dir)
	if index.NativeStarted == nil || index.NativeFinished == nil || index.NativeElapsedMS == nil {
		t.Fatalf("aggregate native timing lost: %+v", index)
	}
	if len(index.Invocations) < 1 || index.Invocations[0].Finished == nil || !index.NativeFinished.Equal(*index.Invocations[0].Finished) {
		t.Fatalf("aggregate exit is not invocation 1: %+v", index)
	}
}

// Antigravity failures that share native_failed and a phase carry distinct
// reasons, and a failed continuation names its invocation.
func TestAntigravityNativeFailuresHaveStableReasons(t *testing.T) {
	valid := successfulRecoveryProcess().initial
	for _, tc := range []struct {
		name, stream, continuation, exit, reason string
		invocation                               int
	}{
		{name: "nonzero exit", stream: recoveryStream(recoveryConversation, "SUCCESS", "review\n", ""), exit: "2", reason: "native_exit_nonzero", invocation: 1},
		{name: "native error result", stream: recoveryStream(recoveryConversation, "ERROR", "", "Connection reset"), reason: "native_error_result", invocation: 1},
		{name: "stream error event", stream: strings.Replace(recoveryStream(recoveryConversation, "SUCCESS", "review\n", ""), "\n", "\n{\"event\":\"error\"}\n", 1), reason: "native_stream_error_event", invocation: 1},
		{name: "interrupted continuation", stream: valid, continuation: valid, reason: "native_stream_interrupted", invocation: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			process := successfulRecoveryProcess()
			process.initial, process.exitCode = tc.stream, tc.exit
			if tc.continuation != "" {
				process.continuation = tc.continuation
			}
			adapter, req, _, _ := recoveryAdapter(t, process)
			err := adapter.Review(context.Background(), req)
			var failed *Error
			if !errors.As(err, &failed) || failed.Classification != NativeFailed || failed.Reason != tc.reason || failed.Invocation != tc.invocation {
				t.Fatalf("failure=%+v err=%v", failed, err)
			}
		})
	}
}

const observedAntigravityStartupStream = `{"event":"result","result":{"conversation_id":"","status":"ERROR","response":"","error":"invalid model selection","duration_seconds":0,"num_turns":0,"usage":{"input_tokens":0,"output_tokens":0,"thinking_tokens":0,"cache_read_tokens":0,"total_tokens":0},"finished_reason":"error"}}` + "\n"

func hostedStartupProcess(retry string) *recoveryProcess {
	return &recoveryProcess{
		initial:            observedAntigravityStartupStream,
		exitCode:           "1",
		retry:              retry,
		terminateContainer: func() error { return nil },
	}
}

func TestAntigravityStartupRetryRecoversCleanly(t *testing.T) {
	const refreshed = `{"token":{"access_token":"refreshed-during-startup"}}`
	process := hostedStartupProcess(recoveryStream(recoveryConversation, "SUCCESS", "Recovered after startup retry.\n", ""))
	process.stderr = "server.go:762] failed to get model config: context canceled\ninvalid model selection\n"
	process.refreshToken = refreshed
	adapter, req, dir, ref := recoveryAdapter(t, process)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	deadline, _ := ctx.Deadline()
	if err := adapter.Review(ctx, req); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(req.OutputPath)
	if err != nil || string(body) != "Recovered after startup retry.\n" {
		t.Fatalf("published=%q err=%v", body, err)
	}
	if len(process.specs) != 2 || !process.deadlines[0].Equal(deadline) || !process.deadlines[1].Equal(deadline) {
		t.Fatalf("invocations/deadline changed: %d %v", len(process.specs), process.deadlines)
	}
	first, second := process.specs[0], process.specs[1]
	for _, flag := range []string{"--print", "--model", "--effort", "--output-format"} {
		if argValue(first.Args, flag) != argValue(second.Args, flag) {
			t.Fatalf("startup retry changed %s", flag)
		}
	}
	if argValue(second.Args, "--print") != reviewInstruction(req) || containsArg(second.Args, "--conversation") || !containsArg(second.Args, "--dangerously-skip-permissions") {
		t.Fatalf("startup retry changed review command: %v", second.Args)
	}
	firstTimeout, _ := time.ParseDuration(argValue(first.Args, "--print-timeout"))
	secondTimeout, _ := time.ParseDuration(argValue(second.Args, "--print-timeout"))
	if secondTimeout >= firstTimeout || secondTimeout <= 0 {
		t.Fatalf("startup retry reset timeout: %s -> %s", firstTimeout, secondTimeout)
	}
	if filepath.Join(first.DiagnosticSources[0].Root, first.DiagnosticSources[0].Path) == filepath.Join(second.DiagnosticSources[0].Root, second.DiagnosticSources[0].Path) {
		t.Fatal("startup retry reused diagnostic log path")
	}
	index := readEvidenceIndex(t, dir)
	if !ref.Complete || !index.Complete || index.Outcome != "success" || len(index.Invocations) != 2 {
		t.Fatalf("startup retry evidence: ref=%+v index=%+v", ref, index)
	}
	if index.Invocations[0].Number != 1 || index.Invocations[0].ExitCode != 1 || index.Invocations[0].ConversationID != "" ||
		index.Invocations[0].NativeStatus != "ERROR" || index.Invocations[0].Outcome != "native_failed" {
		t.Fatalf("invocation 1 evidence: %+v", index.Invocations[0])
	}
	if index.Invocations[1].Number != 2 || index.Invocations[1].ExitCode != 0 || index.Invocations[1].ConversationID != recoveryConversation ||
		index.Invocations[1].NativeStatus != "SUCCESS" || index.Invocations[1].Outcome != "success" {
		t.Fatalf("invocation 2 evidence: %+v", index.Invocations[1])
	}
	runtimeRoot := filepath.Join(filepath.Dir(req.OutputPath), "runtime")
	for _, name := range []string{"home-retry", "auth-retry"} {
		if _, err := os.Lstat(filepath.Join(runtimeRoot, name)); !os.IsNotExist(err) {
			t.Fatalf("retry directory %s was not cleaned up: %v", name, err)
		}
	}
}

func TestAntigravityZeroWorkStartupValidation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		stream string
		want   bool
	}{
		{"observed zero-work error", observedAntigravityStartupStream, true},
		{"crlf zero-work error", strings.TrimSuffix(observedAntigravityStartupStream, "\n") + "\r\n", true},
		{"decimal zero duration", strings.Replace(observedAntigravityStartupStream, `"duration_seconds":0`, `"duration_seconds":0.0`, 1), true},
		{"empty stdout", "", false},
		{"leading blank line", "\n" + observedAntigravityStartupStream, false},
		{"trailing blank line", observedAntigravityStartupStream + "\n", false},
		{"init before result", `{"event":"init","conversation_id":"` + recoveryConversation + `","init":{"model":"m"}}` + "\n" + observedAntigravityStartupStream, false},
		{"extra trailing line", observedAntigravityStartupStream + "{}\n", false},
		{"recognized upstream API error", strings.Replace(observedAntigravityStartupStream, `"invalid model selection"`, `"API error (attempt 1): RESOURCE_EXHAUSTED (code 429): rate limit"`, 1), false},
		{"stream interruption on zero-work result", strings.Replace(observedAntigravityStartupStream, `"invalid model selection"`, `"`+antigravityStreamInterrupted+`"`, 1), false},
		{"non-empty conversation_id", strings.Replace(observedAntigravityStartupStream, `"conversation_id":""`, `"conversation_id":"`+recoveryConversation+`"`, 1), false},
		{"null conversation_id", strings.Replace(observedAntigravityStartupStream, `"conversation_id":""`, `"conversation_id":null`, 1), false},
		{"status success", strings.Replace(observedAntigravityStartupStream, `"status":"ERROR"`, `"status":"SUCCESS"`, 1), false},
		{"non-empty response", strings.Replace(observedAntigravityStartupStream, `"response":""`, `"response":"partial"`, 1), false},
		{"empty error string", strings.Replace(observedAntigravityStartupStream, `"error":"invalid model selection"`, `"error":" "`, 1), false},
		{"finished_reason interrupted", strings.Replace(observedAntigravityStartupStream, `"finished_reason":"error"`, `"finished_reason":"interrupted"`, 1), false},
		{"nonzero turns", strings.Replace(observedAntigravityStartupStream, `"num_turns":0`, `"num_turns":1`, 1), false},
		{"nonzero duration", strings.Replace(observedAntigravityStartupStream, `"duration_seconds":0`, `"duration_seconds":0.1`, 1), false},
		{"nonzero input_tokens", strings.Replace(observedAntigravityStartupStream, `"input_tokens":0`, `"input_tokens":1`, 1), false},
		{"unknown nonzero usage counter", strings.Replace(observedAntigravityStartupStream, `"total_tokens":0`, `"total_tokens":0,"cache_creation_tokens":1`, 1), false},
		{"missing usage field", strings.Replace(observedAntigravityStartupStream, `,"total_tokens":0`, ``, 1), false},
		{"missing num_turns", strings.Replace(observedAntigravityStartupStream, `"num_turns":0,`, ``, 1), false},
		{"string zero", strings.Replace(observedAntigravityStartupStream, `"num_turns":0`, `"num_turns":"0"`, 1), false},
		{"negative zero", strings.Replace(observedAntigravityStartupStream, `"duration_seconds":0`, `"duration_seconds":-0`, 1), false},
		{"underflow scientific nonzero", strings.Replace(observedAntigravityStartupStream, `"duration_seconds":0`, `"duration_seconds":1e-400`, 1), false},
		{"duplicate key", strings.Replace(observedAntigravityStartupStream, `"num_turns":0`, `"num_turns":1,"num_turns":0`, 1), false},
		{"outer init key", strings.Replace(observedAntigravityStartupStream, `"event":"result"`, `"event":"result","init":{}`, 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := antigravityZeroWorkStartup([]byte(tc.stream)); got != tc.want {
				t.Fatalf("antigravityZeroWorkStartup(%s)=%v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

func TestAntigravityStartupFailuresWithoutRecovery(t *testing.T) {
	type configure func(t *testing.T, p *recoveryProcess, req ReviewRequest, cancel context.CancelFunc)
	set := func(apply func(p *recoveryProcess)) configure {
		return func(_ *testing.T, p *recoveryProcess, _ ReviewRequest, _ context.CancelFunc) { apply(p) }
	}
	mutateCheckoutAfter := func(invocation int) configure {
		return func(t *testing.T, p *recoveryProcess, req ReviewRequest, _ context.CancelFunc) {
			p.after = func(n int) {
				if n == invocation {
					if err := os.WriteFile(filepath.Join(req.CheckoutPath, "README"), []byte("mutated\n"), 0644); err != nil {
						t.Error(err)
					}
				}
			}
		}
	}
	interrupted := recoveryStream(recoveryConversation, "ERROR", "Incomplete review.", antigravityStreamInterrupted)
	for _, tc := range []struct {
		name        string
		configure   configure
		timeout     time.Duration
		wantCalls   int
		wantClass   Classification
		wantReason  string
		wantStartup bool
	}{
		{name: "auth required on stderr", wantCalls: 1, wantClass: AuthenticationRequired, configure: set(func(p *recoveryProcess) {
			p.stderr = "Authentication required. Please visit the URL to log in:\n"
		})},
		{name: "individual quota AGY_ERROR on stderr", wantCalls: 1, wantClass: UsageLimit, configure: set(func(p *recoveryProcess) {
			p.stderr = antigravityQuotaDiagnostic("RESOURCE_EXHAUSTED", 429, "http", "Model request failed: Individual quota reached. Resets in 2h0m0s")
			p.exitCode = "3"
		})},
		{name: "recognized upstream API error on zero-work result", wantCalls: 1, wantClass: NativeFailed, wantReason: "native_api_error", configure: set(func(p *recoveryProcess) {
			p.initial = strings.Replace(observedAntigravityStartupStream, `"invalid model selection"`, `"API error (attempt 1): RESOURCE_EXHAUSTED (code 429): rate limit"`, 1)
		})},
		{name: "prior work started", wantCalls: 1, wantClass: NativeFailed, configure: set(func(p *recoveryProcess) {
			p.initial = recoveryStream(recoveryConversation, "ERROR", "", "invalid model selection")
		})},
		{name: "unconfirmed process termination", wantCalls: 1, wantClass: NativeFailed, configure: set(func(p *recoveryProcess) {
			p.terminate = func(int, *uint32) error { return errors.New("process group still alive") }
		})},
		{name: "unconfirmed hosted native-UID termination", wantCalls: 1, wantClass: NativeFailed, configure: set(func(p *recoveryProcess) {
			p.terminateContainer = func() error { return errors.New("escaped native child still alive") }
		})},
		{name: "local process-group-only termination without container proof", wantCalls: 1, wantClass: NativeFailed,
			configure: set(func(p *recoveryProcess) { p.terminateContainer = nil })},
		{name: "exit 1 with descendant holding stdout past drain deadline", wantCalls: 1, wantClass: NativeFailed,
			configure: set(func(p *recoveryProcess) { p.waitDelay, p.hang = 150*time.Millisecond, "hold-stdout" })},
		{name: "exit 1 with descendant holding stderr past drain deadline", wantCalls: 1, wantClass: NativeFailed,
			configure: set(func(p *recoveryProcess) { p.waitDelay, p.hang = 150*time.Millisecond, "hold-stderr" })},
		{name: "signal termination", wantCalls: 1, wantClass: NativeFailed, configure: set(func(p *recoveryProcess) { p.hang = "sigterm" })},
		{name: "cancelled during wait", wantCalls: 1, wantClass: Cancelled, configure: func(_ *testing.T, p *recoveryProcess, _ ReviewRequest, cancel context.CancelFunc) {
			p.after = func(int) { time.AfterFunc(50*time.Millisecond, cancel) }
		}},
		{name: "checkout mutated after invocation 1", wantCalls: 1, wantClass: InvalidOutput, wantReason: "startup_checkout_changed", configure: mutateCheckoutAfter(1)},
		{name: "shared credential removed after invocation 1", wantCalls: 1, wantClass: NativeFailed, configure: func(t *testing.T, p *recoveryProcess, req ReviewRequest, _ context.CancelFunc) {
			p.after = func(int) {
				if err := os.Remove(filepath.Join(filepath.Dir(req.OutputPath), "auth", antigravityOAuthTokenName)); err != nil {
					t.Error(err)
				}
			}
		}},
		{name: "insufficient remaining deadline with clean checkout", timeout: 2 * time.Second, wantCalls: 1, wantClass: NativeFailed,
			wantReason: "startup_retry_deadline_insufficient", wantStartup: true, configure: set(func(*recoveryProcess) {})},
		{name: "deadline under four seconds skips wait and declines retry", timeout: 3500 * time.Millisecond, wantCalls: 1, wantClass: NativeFailed,
			wantReason: "startup_retry_deadline_insufficient", wantStartup: true, configure: set(func(*recoveryProcess) {})},
		{name: "retry also fails before work", wantCalls: 2, wantClass: NativeFailed, wantReason: "native_startup_failed", wantStartup: true,
			configure: set(func(p *recoveryProcess) { p.retry, p.retryExitCode = observedAntigravityStartupStream, "1" })},
		{name: "retry interrupted mid-stream does not chain continuation", wantCalls: 2, wantClass: NativeFailed, wantReason: "native_stream_interrupted",
			configure: set(func(p *recoveryProcess) { p.retry = interrupted })},
		{name: "retry mutates checkout", wantCalls: 2, wantClass: InvalidOutput, wantReason: "startup_checkout_changed", configure: func(t *testing.T, p *recoveryProcess, req ReviewRequest, cancel context.CancelFunc) {
			p.retry, p.retryExitCode = observedAntigravityStartupStream, "1"
			mutateCheckoutAfter(2)(t, p, req, cancel)
		}},
		{name: "zero-work continuation after prior work", wantCalls: 2, wantClass: NativeFailed,
			configure: set(func(p *recoveryProcess) {
				p.initial, p.exitCode, p.continuation = interrupted, "0", observedAntigravityStartupStream
			})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			process := hostedStartupProcess(recoveryStream(recoveryConversation, "SUCCESS", "Should never run.\n", ""))
			adapter, req, dir, _ := recoveryAdapter(t, process)
			if tc.timeout == 0 {
				tc.timeout = 15 * time.Second
			}
			ctx, cancel := context.WithTimeout(context.Background(), tc.timeout)
			defer cancel()
			tc.configure(t, process, req, cancel)
			err := adapter.Review(ctx, req)
			var failed *Error
			if len(process.specs) != tc.wantCalls || Classify(err) != tc.wantClass || tc.wantReason != "" && (!errors.As(err, &failed) || failed.Reason != tc.wantReason) {
				t.Fatalf("calls=%d class=%s err=%v", len(process.specs), Classify(err), err)
			}
			if _, statErr := os.Stat(req.OutputPath); !os.IsNotExist(statErr) {
				t.Fatal("failed startup published output")
			}
			index := readEvidenceIndex(t, dir)
			if len(index.Invocations) != tc.wantCalls || index.Complete != (process.waitDelay == 0) ||
				process.waitDelay > 0 && index.Gap != "native output pipe did not drain before its wait deadline" {
				t.Fatalf("evidence: %+v", index)
			}
			gotStartup := ProviderOutcomeText(Antigravity, string(Classify(err)), FailureSummary(err)) == antigravityStartupOutcomeText
			if gotStartup != tc.wantStartup {
				t.Fatalf("startup guidance=%v, want %v (summary=%q)", gotStartup, tc.wantStartup, FailureSummary(err))
			}
		})
	}
}

func TestAntigravityStartupRetryRejectsDeletedNestedCredentialLink(t *testing.T) {
	req, root := testRequest(t)
	auth := filepath.Join(root, "auth")
	nested := filepath.Join(auth, "antigravity-cli")
	if err := os.MkdirAll(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nested, antigravityOAuthTokenName), []byte(`{"token":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(root, "agy-nested-delete")
	script := "#!/bin/sh\nrm -rf \"$JETSKI_APP_DATA_DIR\"\nprintf '%s' \"$AGY_TEST_INITIAL\"\nexit 1\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	process := hostedStartupProcess(recoveryStream(recoveryConversation, "SUCCESS", "Should never run.\n", ""))
	adapter := testAdapter(t, Antigravity, Config{
		Binary: bin, AuthSource: auth, Runtime: filepath.Join(root, "runtime"), Runner: process,
	})
	err := adapter.Review(context.Background(), req)
	if len(process.specs) != 1 {
		t.Fatalf("calls=%d, want 1 (broken nested link must block retry): %v", len(process.specs), err)
	}
	if ProviderOutcomeText(Antigravity, string(Classify(err)), FailureSummary(err)) == antigravityStartupOutcomeText {
		t.Fatalf("broken nested credential link rendered safe-rerun guidance: %q", FailureSummary(err))
	}
	if !strings.Contains(FailureSummary(err), "auth-source") {
		t.Fatalf("missing auth-source failure after nested link removal: %q", FailureSummary(err))
	}
}

func TestAntigravityStartupRetryRechecksDeadlineAfterCheckout(t *testing.T) {
	req, root := testRequest(t)
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	shimDir := filepath.Join(root, "git-shim")
	if err := os.Mkdir(shimDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Each git invocation takes ~100ms, so a 4.05s budget still has >3s right
	// after the 1s wait but drops below 3s once CheckoutIntegrity finishes.
	shim := fmt.Sprintf("#!/bin/sh\nsleep 0.1\nexec %q \"$@\"\n", realGit)
	if err := os.WriteFile(filepath.Join(shimDir, "git"), []byte(shim), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	exit1 := 1
	startupErr := &Error{Provider: Antigravity, Phase: antigravityStartupPhase, Classification: NativeFailed, Message: antigravityStartupMessage, Reason: "native_startup_failed", ExitCode: &exit1}
	ctx, cancel := context.WithTimeout(context.Background(), 4050*time.Millisecond)
	defer cancel()
	err = waitAntigravityStartupRetry(ctx, req, startupErr)
	var failed *Error
	if !errors.As(err, &failed) || failed.Reason != "startup_retry_deadline_insufficient" {
		t.Fatalf("err=%v, want startup_retry_deadline_insufficient", err)
	}
}
