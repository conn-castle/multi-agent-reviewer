package prepare

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

func TestResolveAdmissionIdentityHTTPBoundary(t *testing.T) {
	for _, code := range []int{200, 403, 502} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			var logs bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(previous) })
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/repos/acme/widget/pulls/3" || r.Header.Get("Authorization") != "Bearer synthetic" || r.UserAgent() == "" {
					t.Error("wrong request")
				}
				w.Header().Set("X-Github-Request-Id", "github-request-one")
				w.WriteHeader(code)
				if code != 200 {
					fmt.Fprint(w, "secret-server-response")
					return
				}
				fmt.Fprintf(w, `{"number":3,"base":{"sha":%q,"repo":{"id":42,"full_name":"acme/widget"}},"head":{"sha":%q}}`, strings.Repeat("a", 40), strings.Repeat("b", 40))
			}))
			defer server.Close()
			identity, err := ResolveIdentity(telemetry.Local(context.Background(), "admission", "abcdefghijklmnop"), server.Client(), server.URL, "synthetic", "acme/widget", 3)
			if code == 200 {
				if err != nil || identity.RepositoryID != 42 || identity.Head != strings.Repeat("b", 40) {
					t.Fatal(identity, err)
				}
			} else if err == nil || strings.Contains(err.Error(), "secret-server-response") {
				t.Fatal(err)
			}
			if logs.Len() != 0 {
				t.Fatalf("admission identity call emitted redundant logs: %s", &logs)
			}
		})
	}
}
