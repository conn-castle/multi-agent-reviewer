package githubcli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

func TestReadDiagnosticsIdentifyRequestWithoutPayload(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	ctx := telemetry.Local(context.Background(), "prepare", "abcdefghijklmnop")
	body := "PRIVATE_RESPONSE malformed JSON"
	calls := 0
	c := Client{Run: func(context.Context, string, []string, RunOpts) ([]byte, error) {
		calls++
		return []byte("HTTP/2.0 200 OK\r\nX-Github-Request-Id: test-request\r\n\r\n" + body), nil
	}}
	_, _, err := c.Get(ctx, "repos/acme/widget/pulls/3")
	var failure *RequestError
	if !errors.As(err, &failure) || failure.RequestID != "test-request" || failure.ResponseSHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte(body))) || failure.ResponseBytes != len(body) || calls != 1 {
		t.Fatalf("missing malformed-response evidence: calls=%d err=%v", calls, err)
	}
	seen := map[string]telemetry.Event{}
	for _, line := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n")) {
		var record struct {
			Event telemetry.Event `json:"event"`
		}
		if err := json.Unmarshal(line, &record); err != nil {
			t.Fatal(err)
		}
		if record.Event.Phase == "completed" {
			seen[record.Event.Operation] = record.Event
		}
	}
	if e := seen["GET"]; e.Resource != "repos/acme/widget/pulls/3" || e.Outcome != "failed" || e.RequestID != "test-request" || e.HTTPStatus != 200 || e.ResponseSHA256 == "" {
		t.Fatalf("REST timing: %+v", e)
	}
	if strings.Contains(logs.String()+err.Error(), "PRIVATE_") {
		t.Fatal("payload leaked to diagnostics")
	}
}

func TestWriteAndIdentityRequestsEmitQueryEvents(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	ctx := telemetry.Local(context.Background(), "finalize", "abcdefghijklmnop")
	c := Client{Run: func(_ context.Context, _ string, args []string, _ RunOpts) ([]byte, error) {
		for _, arg := range args {
			if arg == "graphql" {
				return []byte("HTTP/2.0 200 OK\r\nX-Github-Request-Id: gql-7\r\n\r\n{\"data\":{\"viewer\":{\"login\":\"mar[bot]\"}}}"), nil
			}
		}
		raw := []byte("HTTP/2.0 422 Unprocessable Entity\r\nX-Github-Request-Id: post-7\r\n\r\n{\"message\":\"Validation Failed\"}")
		return raw, &CommandError{Name: "gh", ExitCode: 1, Stdout: raw}
	}}
	if _, err := c.ViewerLogin(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Post(ctx, "repos/acme/widget/pulls/3/reviews", []byte(`{"body":"PRIVATE_REVIEW"}`), nil); err == nil {
		t.Fatal("rejected POST succeeded")
	}
	seen := map[string]telemetry.Event{}
	for _, line := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n")) {
		var record struct {
			Level string          `json:"level"`
			Msg   string          `json:"msg"`
			Event telemetry.Event `json:"event"`
		}
		if err := json.Unmarshal(line, &record); err != nil {
			t.Fatal(err)
		}
		if record.Msg == "stage_timing" && record.Event.Name == "github_query" && record.Event.Phase == "completed" {
			seen[record.Event.Operation] = record.Event
		}
	}
	if e := seen["POST/viewer"]; e.Resource != "graphql" || e.Outcome != "success" || e.RequestID != "gql-7" || e.HTTPStatus != 200 || e.RunID != "abcdefghijklmnop" {
		t.Fatalf("GraphQL identity event: %+v", e)
	}
	if e := seen["POST"]; e.Resource != "repos/acme/widget/pulls/3/reviews" || e.Outcome != "failed" || e.RequestID != "post-7" || e.HTTPStatus != 422 || e.ResponseSHA256 == "" {
		t.Fatalf("review POST event: %+v", e)
	}
	if strings.Contains(logs.String(), "PRIVATE_") {
		t.Fatalf("payload leaked to diagnostics: %s", logs.String())
	}
}
