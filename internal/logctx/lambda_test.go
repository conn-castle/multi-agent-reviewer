package logctx_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-lambda-go/lambda/messages"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
)

func TestLambdaRuntimeIdentityAndPayload(t *testing.T) {
	if mode := os.Getenv("MAR_TEST_LAMBDA_RUNTIME"); mode != "" {
		slog.SetDefault(logctx.New(os.Stdout, "runtime-test"))
		handler := func(ctx context.Context) (string, error) {
			slog.InfoContext(ctx, "handler record")
			if mode != "success" {
				return "", messages.InvokeResponse_Error{Type: "provider_reconciliation_failed", Message: "typed failure"}
			}
			return "done", nil
		}
		if mode == "unwrapped" {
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
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			const base = "/2018-06-01/runtime/invocation/"
			switch {
			case r.Method == "GET" && r.URL.Path == base+"next" && len(posted) == 0:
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
		if err == nil || ctx.Err() != nil {
			t.Fatalf("expected runner to exit when fake runtime closes: %v %s", err, raw)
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
		if lines[0]["msg"] != "handler record" || bytes.Contains(raw, []byte("invocation_failed")) {
			t.Fatalf("unexpected invocation log: %s", raw)
		}
		return lines, got.body
	}

	t.Run("success", func(t *testing.T) {
		logs, body := run(t, "success", "response")
		if logs[0]["lambda_request_id"] != invocationID || body != `"done"` {
			t.Fatalf("wrong identity or response: %v %s", logs, body)
		}
	})
	t.Run("typed error", func(t *testing.T) {
		_, baseline := run(t, "unwrapped", "error")
		logs, wrapped := run(t, "wrapped", "error")
		if logs[0]["lambda_request_id"] != invocationID || wrapped != baseline || !strings.Contains(wrapped, `"errorType":"provider_reconciliation_failed"`) {
			t.Fatalf("wrong identity or error: %v %s, baseline %s", logs, wrapped, baseline)
		}
	})
}
