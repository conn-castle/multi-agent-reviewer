package githubcli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

func TestReadDiagnosticsIdentifyRequestWithoutPayload(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	ctx, storage := captureQueryTimings(t, "prepare")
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
	for _, event := range storage.events {
		if event.Phase == "completed" {
			seen[event.Operation] = event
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
	ctx, storage := captureQueryTimings(t, "finalize")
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
	for _, event := range storage.events {
		if event.Name == "github_query" && event.Phase == "completed" {
			seen[event.Operation] = event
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

// PR #180 review: values read from GitHub keep main's stored projection, and
// only log fields built from them pass logctx.Token.
func TestGitHubValuesAreScreenedOnlyInLogFields(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(logctx.New(&logs, "finalize"))
	t.Cleanup(func() { slog.SetDefault(previous) })
	ctx, storage := captureQueryTimings(t, "finalize")
	raw := []byte("HTTP/2.0 422 Unprocessable Entity\r\nX-Github-Request-Id: PRIVATE<id>\r\n\r\n" +
		`{"message":"Validation Failed","errors":[{"resource":"PRIVATE<resource>","field":"comments[0].line","code":"PRIVATE code"}]}`)
	c := Client{Run: func(context.Context, string, []string, RunOpts) ([]byte, error) {
		return raw, &CommandError{Name: "gh", ExitCode: 1, Stdout: raw}
	}}
	_, err := c.Post(ctx, "repos/acme/widget/pulls/3/reviews", []byte(`{}`), nil)
	// The error, its stored text and the stored timing event keep main's
	// projection: values without whitespace or a credential are kept. Only
	// log fields built from them apply logctx.Token.
	var failure *RequestError
	if !errors.As(err, &failure) || failure.RequestID != "PRIVATE<id>" || failure.Diagnostic.Field != "comments[0].line" ||
		failure.Diagnostic.Resource != "PRIVATE<resource>" || failure.Diagnostic.Code != "" || !strings.Contains(err.Error(), "PRIVATE<resource> comments[0].line") {
		t.Fatalf("stored projection changed: %+v", failure)
	}
	slog.ErrorContext(ctx, "stage_failure", logctx.CauseOf(err).Attr())
	var failed bool
	for _, line := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n")) {
		var record struct {
			Msg    string          `json:"msg"`
			Detail string          `json:"detail"`
			Event  telemetry.Event `json:"event"`
		}
		if err := json.Unmarshal(line, &record); err != nil {
			t.Fatal(err)
		}
		if record.Msg == "stage_failure" {
			// comments[0].line is not identifier-shaped, so the log detail
			// falls back to the HTTP status.
			failed = strings.Contains(record.Detail, "GitHub rejected the request as invalid (HTTP 422;") &&
				strings.Contains(record.Detail, "request_id=unavailable") && !strings.Contains(record.Detail, "PRIVATE")
		}
	}
	if e := storage.events[len(storage.events)-1]; e.Phase != "completed" || e.HTTPStatus != 422 || e.RequestID != "PRIVATE<id>" || !failed {
		t.Fatalf("stored event or log detail wrong: %s", logs.String())
	}
}

type queryTimingStore struct {
	artifacts.Store
	events []telemetry.Event
}

func (s *queryTimingStore) PutImmutable(_ context.Context, _, _ string, body io.Reader, _ int64, _, _ string) error {
	var event telemetry.Event
	if err := json.NewDecoder(body).Decode(&event); err != nil {
		return err
	}
	s.events = append(s.events, event)
	return nil
}

func captureQueryTimings(t *testing.T, stage string) (context.Context, *queryTimingStore) {
	t.Helper()
	t.Setenv("ECS_CONTAINER_METADATA_URI_V4", "")
	storage := &queryTimingStore{}
	ctx, _, err := telemetry.With(telemetry.Local(t.Context(), stage, "abcdefghijklmnop"), storage, "bucket", "prefix")
	if err != nil {
		t.Fatal(err)
	}
	return ctx, storage
}
