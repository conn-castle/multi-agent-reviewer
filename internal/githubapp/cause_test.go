package githubapp

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
)

// PR #180 review: a failed reporting mint logs both the mint class and
// GitHub's response diagnosis (status and request ID), never GitHub's text.
func TestReportingMintFailureLogsGitHubDiagnosis(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Github-Request-Id", "ABCD:1234")
		w.WriteHeader(http.StatusForbidden)
		w.Write([]byte(`{"message":"PRIVATE_GITHUB_RESPONSE"}`))
	}))
	defer server.Close()
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(logctx.New(&logs, "test"))
	t.Cleanup(func() { slog.SetDefault(previous) })
	client := Client{Config: Config{Owner: "acme", AppID: 1, InstallationID: 2}, APIURL: server.URL}
	key := testKey(t, false)
	_, err := logctxtest.Invoke(t, t.Context(), logctx.Lambda(func(ctx context.Context) error {
		_, err := client.MintReporting(ctx, "repo", key)
		return err
	}), nil)
	if err == nil {
		t.Fatal("a rejected mint succeeded")
	}
	lines := logctxtest.Lines(t, logs.Bytes())
	if len(lines) == 0 || strings.Contains(logs.String(), "PRIVATE") {
		t.Fatalf("missing record or leaked GitHub text: %s", &logs)
	}
	detail, _ := lines[len(lines)-1]["detail"].(string)
	if lines[len(lines)-1]["msg"] != "invocation_failed" || !strings.HasPrefix(detail, ErrMintStatus.Error()+"; GitHub POST ") ||
		!strings.Contains(detail, "http_status=403") || !strings.Contains(detail, "request_id=ABCD:1234") {
		t.Fatalf("mint failure lost GitHub's diagnosis: %s", &logs)
	}
}
