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
		return []byte(fmtResponse(200, body)), nil
	}}
	_, _, err := c.Get(ctx, "repos/acme/widget/pulls/3")
	var failure *RequestError
	if !errors.As(err, &failure) || failure.RequestID != "test-request" || failure.ResponseSHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte(body))) || failure.ResponseBytes != len(body) || calls != 1 {
		t.Fatalf("missing malformed-response evidence: calls=%d err=%v", calls, err)
	}
	c.Run = func(context.Context, string, []string, RunOpts) ([]byte, error) {
		return []byte(fmtResponse(200, `{"data":{}}`)), nil
	}
	if _, err := c.GraphQLRead(ctx, []byte(`{"operationName":"ReviewThreads","query":"query ReviewThreads { viewer { login } }","variables":{"token":"PRIVATE_INPUT"}}`)); err != nil {
		t.Fatal(err)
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
	if e := seen["POST/GraphQL/ReviewThreads"]; e.Resource != "graphql" || e.Outcome != "success" {
		t.Fatalf("GraphQL timing: %+v", e)
	}
	if strings.Contains(logs.String()+err.Error(), "PRIVATE_") {
		t.Fatal("payload leaked to diagnostics")
	}
}
