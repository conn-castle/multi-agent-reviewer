package logctx_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-lambda-go/lambda/messages"
	"github.com/aws/aws-lambda-go/lambdacontext"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
)

func TestLambdaRuntimeIdentityAndPayload(t *testing.T) {
	if mode := os.Getenv("MAR_TEST_LAMBDA_RUNTIME"); mode != "" {
		slog.SetDefault(logctx.New(os.Stdout, "runtime-test"))
		handler := func(ctx context.Context) (string, error) {
			slog.InfoContext(ctx, "handler record")
			switch mode {
			case "success":
				return "done", nil
			case "panic", "panic-unwrapped", "panic-after-error":
				if mode == "panic-after-error" {
					slog.ErrorContext(ctx, "already logged")
				}
				panicFromHandler(100)
			case "logged-error":
				done := make(chan struct{})
				go func() {
					defer close(done)
					slog.Default().With("worker", true).ErrorContext(context.WithoutCancel(ctx), "already logged")
				}()
				<-done
			case "detached-error":
				slog.Error("already logged")
			case "authored-error":
				return "", failure.Wrap("could not finish invocation", errors.New("PRIVATE_DEPENDENCY_TEXT"))
			}
			return "", messages.InvokeResponse_Error{Type: "provider_reconciliation_failed", Message: "typed failure"}
		}
		if mode == "unwrapped" || mode == "panic-unwrapped" {
			lambda.Start(handler)
		} else {
			lambda.Start(logctx.Lambda(handler))
		}
		return
	}

	const invocationID = "invocation-1"
	type receipt struct{ path, body string }
	run := func(t *testing.T, mode, wantSuffix string) ([]map[string]any, string) {
		t.Helper()
		posted := make(chan receipt, 1)
		var nextRequests atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			const base = "/2018-06-01/runtime/invocation/"
			switch {
			case r.Method == "GET" && r.URL.Path == base+"next" && nextRequests.Add(1) == 1:
				w.Header().Set("Lambda-Runtime-Aws-Request-Id", invocationID)
				w.Header().Set("Lambda-Runtime-Deadline-Ms", fmt.Sprint(time.Now().Add(time.Minute).UnixMilli()))
				fmt.Fprint(w, "{}")
			case r.Method == "POST" && strings.HasPrefix(r.URL.Path, base+invocationID):
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
				}
				posted <- receipt{r.URL.Path, string(body)}
				w.WriteHeader(http.StatusAccepted)
			default:
				http.Error(w, "test runtime stopped", http.StatusGone)
			}
		}))
		defer server.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLambdaRuntimeIdentityAndPayload$")
		cmd.Env = append(os.Environ(), "MAR_TEST_LAMBDA_RUNTIME="+mode, "AWS_LAMBDA_RUNTIME_API="+strings.TrimPrefix(server.URL, "http://"), "AWS_LAMBDA_MAX_CONCURRENCY=1")
		raw, err := cmd.CombinedOutput()
		if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 1 || ctx.Err() != nil {
			t.Fatalf("expected runner to exit with status 1: %v %s", err, raw)
		}
		if strings.HasPrefix(mode, "panic") && nextRequests.Load() != 1 {
			t.Fatalf("runtime asked for another invocation after panic: %s", raw)
		}
		var got receipt
		select {
		case got = <-posted:
		default:
			t.Fatalf("no invocation result was posted: %s", raw)
		}
		if !strings.HasSuffix(got.path, "/"+wantSuffix) {
			t.Fatalf("unexpected runtime invocation result: %+v", got)
		}
		lines := logctxtest.Lines(t, raw)
		logctxtest.RequireCommon(t, lines, "runtime-test")
		if lines[0]["msg"] != "handler record" {
			t.Fatalf("unexpected invocation log: %s", raw)
		}
		return lines, got.body
	}

	fallback := func(t *testing.T, logs []map[string]any, count int) map[string]any {
		t.Helper()
		var caught []map[string]any
		for _, line := range logs {
			if line["msg"] == "invocation_failed" {
				caught = append(caught, line)
			}
		}
		if len(caught) != count {
			t.Fatalf("got %d invocation_failed records, want %d: %v", len(caught), count, logs)
		}
		if count == 0 {
			return nil
		}
		if got := caught[0]; got["level"] != "ERROR" || got["lambda_request_id"] != invocationID {
			t.Fatalf("fallback lost identity or severity: %v", got)
		}
		return caught[0]
	}
	t.Run("success", func(t *testing.T) {
		logs, body := run(t, "success", "response")
		fallback(t, logs, 0)
		if logs[0]["lambda_request_id"] != invocationID || body != `"done"` {
			t.Fatalf("wrong identity or response: %v %s", logs, body)
		}
	})
	t.Run("typed error", func(t *testing.T) {
		bare, baseline := run(t, "unwrapped", "error")
		fallback(t, bare, 0)
		logs, wrapped := run(t, "wrapped", "error")
		if got := fallback(t, logs, 1); !strings.Contains(fmt.Sprint(got["error_types"]), "messages.InvokeResponse_Error") {
			t.Fatalf("fallback lost error type: %v", got)
		}
		if logs[0]["lambda_request_id"] != invocationID || wrapped != baseline || !strings.Contains(wrapped, `"errorType":"provider_reconciliation_failed"`) {
			t.Fatalf("wrong identity or error: %v %s, baseline %s", logs, wrapped, baseline)
		}
	})
	t.Run("already logged in invocation", func(t *testing.T) {
		logs, _ := run(t, "logged-error", "error")
		fallback(t, logs, 0)
		if logs[1]["msg"] != "already logged" || logs[1]["level"] != "ERROR" || logs[1]["lambda_request_id"] != invocationID {
			t.Fatalf("missing invocation error record: %v", logs)
		}
	})
	t.Run("detached error does not suppress fallback", func(t *testing.T) {
		logs, _ := run(t, "detached-error", "error")
		fallback(t, logs, 1)
	})
	t.Run("authored cause", func(t *testing.T) {
		logs, _ := run(t, "authored-error", "error")
		got := fallback(t, logs, 1)
		if got["detail"] != "could not finish invocation" || strings.Contains(fmt.Sprint(got), "PRIVATE_DEPENDENCY_TEXT") {
			t.Fatalf("wrong authored cause: %v", got)
		}
	})
	t.Run("panic reaches runtime", func(t *testing.T) {
		bare, baseline := run(t, "panic-unwrapped", "error")
		fallback(t, bare, 0)
		var want messages.InvokeResponse_Error
		if err := json.Unmarshal([]byte(baseline), &want); err != nil || want.Message != "PRIVATE_PANIC_VALUE" || len(want.StackTrace) == 0 {
			t.Fatalf("unwrapped panic payload = %s (%v)", baseline, err)
		}
		for _, mode := range []string{"panic", "panic-after-error"} {
			logs, body := run(t, mode, "error")
			var got messages.InvokeResponse_Error
			if err := json.Unmarshal([]byte(body), &got); err != nil || got.Message != want.Message || got.Type != want.Type || len(got.StackTrace) == 0 {
				t.Fatalf("wrapped panic payload = %s, unwrapped = %s (%v)", body, baseline, err)
			}
			record := fallback(t, logs, 1)
			stack, _ := record["stack"].(string)
			if record["panic"] != true || record["panic_type"] != "string" || !strings.Contains(stack, "panicFromHandler") || len(stack) != 4096 ||
				strings.Contains(fmt.Sprint(record), "PRIVATE_PANIC_VALUE") {
				t.Fatalf("invalid panic record: %v", record)
			}
		}
	})
}

// Make the stack exceed the log limit so the runtime test can detect a
// missing bound. Go does not inline recursive calls.
func panicFromHandler(depth int) {
	if depth == 0 {
		panic("PRIVATE_PANIC_VALUE")
	}
	panicFromHandler(depth - 1)
}

// The wire payload cannot prove identity of an error or panic. Invoke through
// the public Lambda handler to check it receives and returns the same values.
func TestLambdaPreservesResultAndPanicValues(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(logctx.New(&logs, "test"))
	t.Cleanup(func() { slog.SetDefault(previous) })
	ctx := lambdacontext.NewContext(context.Background(), &lambdacontext.LambdaContext{AwsRequestID: "one"})
	payload := []byte("original result")
	failure := errors.New("original error")
	handler := logctx.Lambda(testInvocationHandler(func(_ context.Context, input []byte) ([]byte, error) {
		if len(input) != 0 {
			return nil, failure
		}
		return payload, nil
	}))
	got, err := handler.Invoke(ctx, nil)
	if err != nil || len(got) != len(payload) || &got[0] != &payload[0] {
		t.Fatalf("Invoke returned %q, %v", got, err)
	}
	if got, err := handler.Invoke(ctx, []byte("failure input")); got != nil || err != failure {
		t.Fatalf("Invoke returned %q, %v instead of the original error", got, err)
	}
	t.Run("panic identity", func(t *testing.T) {
		handler := logctx.Lambda(func() { panic(failure) })
		defer func() {
			if got := recover(); got != failure {
				t.Fatalf("Invoke panicked with %v, want the original error object", got)
			}
		}()
		_, _ = handler.Invoke(ctx, nil)
	})
}

type testInvocationHandler func(context.Context, []byte) ([]byte, error)

func (fn testInvocationHandler) Invoke(ctx context.Context, raw []byte) ([]byte, error) {
	return fn(ctx, raw)
}

func TestLambdaStartScreensFunctionURLIdentity(t *testing.T) {
	const setupToken = "private-setup-token"
	const oauthState = "private-oauth-state"
	const delivery = "ghp_abcdefghijklmnopqrstuvwxyz0123456789"
	for _, test := range []struct {
		name, path, route, delivery string
	}{
		{"route", "/setup/" + setupToken + "/oauth/" + oauthState, "setup", "legitimate-delivery"},
		{"delivery", "/auth/callback", "sign_in", delivery},
	} {
		t.Run(test.name, func(t *testing.T) {
			var logs bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(logctx.New(&logs, "function-url"))
			t.Cleanup(func() { slog.SetDefault(previous) })
			handler := logctx.LambdaWithStart(func(context.Context, events.LambdaFunctionURLRequest) (string, error) {
				return "ok", nil
			})
			ctx := lambdacontext.NewContext(t.Context(), &lambdacontext.LambdaContext{AwsRequestID: "lambda-request"})
			_, err := logctxtest.Invoke(t, ctx, handler, events.LambdaFunctionURLRequest{
				RawPath: test.path, RawQueryString: "state=" + oauthState,
				Headers:        map[string]string{"x-github-delivery": test.delivery},
				RequestContext: events.LambdaFunctionURLRequestContext{RequestID: "http-request="},
			})
			if err != nil {
				t.Fatal(err)
			}
			lines := logctxtest.Lines(t, logs.Bytes())
			if len(lines) != 1 || lines[0]["operation"] != "invocation_start" ||
				lines[0]["route"] != test.route || lines[0]["http_request_id"] != "http-request=" {
				t.Fatalf("incorrect Function URL phase identity: %v", lines)
			}
			if test.name == "delivery" {
				digest := fmt.Sprintf("%x", sha256.Sum256([]byte(delivery)))
				if lines[0]["delivery_id"] != nil || lines[0]["delivery_sha256"] != digest {
					t.Fatalf("hostile delivery was not screened: %v", lines[0])
				}
			}
			for _, secret := range []string{setupToken, oauthState, delivery} {
				if strings.Contains(logs.String(), secret) {
					t.Fatalf("private data reached the Function URL phase: %s", &logs)
				}
			}
		})
	}
}

func TestReviewPhaseOmitsExecutionOnlyWithCompleteReviewIdentity(t *testing.T) {
	const execution = "arn:aws:states:us-east-1:123456789012:execution:ReviewMachine:abcdefghijklmnop"
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(logctx.New(&logs, "phase-test"))
	t.Cleanup(func() { slog.SetDefault(previous) })

	withRun := logctx.With(t.Context(), logctx.RunID, "abcdefghijklmnop", "execution_arn", execution)
	bound := logctx.ReviewExecution(withRun, execution)
	logctx.Phase(bound, "operation")
	logctx.Phase(withRun, "operation")
	logctx.Phase(logctx.With(t.Context(), logctx.Generation, 0, "execution_arn", execution), "operation")
	slog.InfoContext(bound, "receipt")
	slog.WarnContext(bound, "warning")
	slog.ErrorContext(bound, "error")
	lines := logctxtest.Lines(t, logs.Bytes())
	if len(lines) != 6 || lines[0]["run_id"] == nil || lines[0]["generation"] != float64(0) || lines[0]["execution_arn"] != nil {
		t.Fatalf("phase did not retain its shortened identity: %v", lines)
	}
	for _, row := range lines[1:] {
		if row["execution_arn"] != execution {
			t.Errorf("execution ARN missing from %v", row)
		}
	}
}

// A phase keeps the ARN unless its run ID and generation name it exactly in
// the review workflow. Other workflows and mismatches keep it.
func TestPhaseKeepsExecutionItsIdentityCannotRebuild(t *testing.T) {
	const run = "abcdefghijklmnop"
	unrecognized := "arn:aws:states:us-east-1:123456789012:execution:ReviewMachine:manual-check"
	fixture := "arn:aws:states:us-east-1:123456789012:execution:FixtureMachine:" + run
	resume := "arn:aws:states:us-east-1:123456789012:execution:ReviewMachine:resume-" + run + "-2"
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(logctx.New(&logs, "phase-test"))
	t.Cleanup(func() { slog.SetDefault(previous) })

	logctx.Phase(logctx.ReviewExecution(t.Context(), unrecognized), "operation")
	logctx.Phase(logctx.ReviewExecution(t.Context(), fixture), "operation")
	// A payload run ID that disagrees with the execution name.
	logctx.Phase(logctx.With(logctx.ReviewExecution(t.Context(), resume), logctx.RunID, "qrstuvwxyz012345"), "operation")
	logctx.Phase(logctx.ReviewExecution(t.Context(), resume), "operation")
	// A run ID with no generation cannot rebuild a resume name.
	unnumbered := "arn:aws:states:us-east-1:123456789012:execution:ReviewMachine:resume-" + run + "-"
	logctx.Phase(logctx.With(t.Context(), "execution_arn", unnumbered, logctx.RunID, run), "operation")
	lines := logctxtest.Lines(t, logs.Bytes())
	if len(lines) != 5 {
		t.Fatalf("lines=%v", lines)
	}
	for i, want := range []any{unrecognized, fixture, resume, nil, unnumbered} {
		if lines[i]["execution_arn"] != want {
			t.Errorf("line %d execution_arn=%v, want %v: %v", i, lines[i]["execution_arn"], want, lines[i])
		}
	}
	if lines[0]["run_id"] != nil || lines[0]["generation"] != nil {
		t.Fatalf("unrecognized execution should retain only its ARN: %v", lines[0])
	}
	if lines[3]["run_id"] != run || lines[3]["generation"] != float64(2) {
		t.Fatalf("resume identity=%v", lines[3])
	}
}

// One field of an unexpected JSON type does not cost the start record the
// identities that did decode.
func TestLambdaStartKeepsIdentityDespiteAMistypedField(t *testing.T) {
	const execution = "arn:aws:states:us-east-1:123456789012:execution:ReviewMachine:abcdefghijklmnop"
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(logctx.New(&logs, "start-test"))
	t.Cleanup(func() { slog.SetDefault(previous) })
	handler := logctx.LambdaWithStart(func(context.Context, json.RawMessage) (string, error) { return "ok", nil })
	payload := json.RawMessage(`{"execution_arn":"` + execution + `","launch_attempt":"1","id":{"nested":true}}`)
	if _, err := logctxtest.Invoke(t, t.Context(), handler, payload); err != nil {
		t.Fatal(err)
	}
	lines := logctxtest.Lines(t, logs.Bytes())
	if len(lines) != 1 || lines[0]["run_id"] != "abcdefghijklmnop" || lines[0]["generation"] != float64(0) || lines[0]["launch_attempt"] != nil {
		t.Fatalf("start record lost its decoded identity: %v", lines)
	}
}

// A nested request without its own run ID keeps the top-level run ID.
func TestLambdaStartKeepsTopLevelRunWhenNestedRequestHasNone(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(logctx.New(&logs, "start-test"))
	t.Cleanup(func() { slog.SetDefault(previous) })
	handler := logctx.LambdaWithStart(func(context.Context, json.RawMessage) (string, error) { return "ok", nil })
	if _, err := logctxtest.Invoke(t, t.Context(), handler, json.RawMessage(`{"run_id":"abcdefghijklmnop","request":"{}"}`)); err != nil {
		t.Fatal(err)
	}
	lines := logctxtest.Lines(t, logs.Bytes())
	if len(lines) != 1 || lines[0]["run_id"] != "abcdefghijklmnop" {
		t.Fatalf("start record lost its run ID: %v", lines)
	}
}
