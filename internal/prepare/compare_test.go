package prepare

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestNoChangesUsesOnlyAnEmptyGitHubDiff(t *testing.T) {
	previous, head := strings.Repeat("a", 40), strings.Repeat("b", 40)
	for _, tc := range []struct {
		name, contentType, body string
		status                  int
		wantEmpty               bool
		wantError               bool
	}{
		{"empty diff", "application/vnd.github.diff; charset=utf-8", "", 200, true, false},
		{"changed diff", "application/vnd.github.diff", "diff --git a/README b/README\n", 200, false, false},
		{"wrong response type", "application/json", `{"files":[]}`, 200, false, true},
		{"checkpoint commit missing", "application/json", "not found", 404, false, false},
		{"GitHub failure", "application/json", "PRIVATE_RESPONSE", 503, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != fmt.Sprintf("/repos/acme/widget/compare/%s...%s", previous, head) || r.Header.Get("Authorization") != "Bearer synthetic" || r.Header.Get("Accept") != "application/vnd.github.diff" {
					t.Errorf("unexpected comparison request: %s, %s, %s", r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("Accept"))
				}
				w.Header().Set("Content-Type", tc.contentType)
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			unchanged, err := NoChanges(context.Background(), server.Client(), server.URL, "synthetic", "acme/widget", previous, head)
			if (err != nil) != tc.wantError || unchanged != tc.wantEmpty {
				t.Fatalf("unchanged=%t err=%v", unchanged, err)
			}
			if err != nil && strings.Contains(err.Error(), "PRIVATE_RESPONSE") {
				t.Fatal("GitHub response leaked into the error")
			}
		})
	}
	if _, err := NoChanges(context.Background(), nil, "", "synthetic", "acme/widget", previous, previous); err == nil || errors.Is(err, context.Canceled) {
		t.Fatalf("identical commit IDs are not an empty follow-up comparison: %v", err)
	}
}
