//go:build browserfixture

package githubonboarding

import (
	"context"
	"encoding/json"
	"github.com/conn-castle/multi-agent-reviewer/internal/management"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWriteBrowserSetupFixture(t *testing.T) {
	dir := os.Getenv("MAR_BROWSER_FIXTURE_DIR")
	if dir == "" {
		t.Fatal("MAR_BROWSER_FIXTURE_DIR is required")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	token := strings.Repeat("s", 43)
	p := &connectSSM{values: map[string]string{}}
	for key, value := range map[string]any{"identity": BrowserIdentity{Admin: management.User{ID: 77, Login: "approved-admin", Type: "User"}, Release: strings.Repeat("a", 64)}, "attempt": BrowserAttempt{Digest: SetupDigest(token), Expires: now.Add(time.Hour).Unix()}, "progress": BrowserProgress{Phase: "connect_github", Message: "Connect GitHub"}} {
		if err := WriteSetup(context.Background(), p, key, value, false); err != nil {
			t.Fatal(err)
		}
	}
	h := BrowserSetup{Parameters: p, Now: func() time.Time { return now }}
	req := httptest.NewRequest("GET", "https://customer.example/setup", nil)
	req.AddCookie(&http.Cookie{Name: setupCookie, Value: token})
	out := httptest.NewRecorder()
	h.ServeHTTP(out, req)
	if out.Code != 200 {
		t.Fatalf("setup response %d", out.Code)
	}
	if err := os.WriteFile(filepath.Join(dir, "browser-setup.html"), out.Body.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	headers, _ := json.Marshal(out.Header())
	if err := os.WriteFile(filepath.Join(dir, "browser-setup.headers.json"), headers, 0600); err != nil {
		t.Fatal(err)
	}
}
