//go:build browserfixture

package management

import (
	"context"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	sfntypes "github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

// Browser tests consume pages rendered by the real management templates and
// handler. A separate local HTTP server serves these files without cloud access.
func TestWriteBrowserFixtures(t *testing.T) {
	dir := os.Getenv("MAR_BROWSER_FIXTURE_DIR")
	if dir == "" {
		t.Fatal("MAR_BROWSER_FIXTURE_DIR is required for browser fixture generation")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(name string, w *httptest.ResponseRecorder) {
		t.Helper()
		if w.Code != 200 {
			t.Fatalf("%s: response %d: %s", name, w.Code, w.Body.String())
		}
		if err := os.WriteFile(filepath.Join(dir, name+".html"), w.Body.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	settings := newFixture(t)
	settings.h.Settings = &settingsMemory{doc: reviewsettings.Empty()}
	settings.h.Readiness = func(context.Context) (InstallationStatus, error) {
		return InstallationStatus{Total: 1, Repositories: []Repository{{ID: 42, Name: "acme/widget"}}}, nil
	}
	session := settings.login(t)
	write("settings-installation", settings.request("GET", "/settings", nil, session))
	write("settings-repository", settings.request("GET", "/settings?repository=42", nil, session))

	connection, cloud := connectionFixture(t)
	session = connection.login(t)
	initial := connection.request("GET", "/connections/codex", nil, session)
	start := connection.request("POST", "/connections/codex", url.Values{"csrf": {csrf(t, initial)}}, session)
	if start.Code != 303 {
		t.Fatalf("connection start: %d: %s", start.Code, start.Body.String())
	}
	waiting := connection.request("GET", "/connections/codex", nil, session)
	if !strings.Contains(waiting.Body.String(), `data-poll="true"`) {
		t.Fatal("connection fixture is not polling")
	}
	write("connection-waiting", waiting)
	attempt := currentAttempt(t, connection)
	cloud.states[attempt.arn()] = sfntypes.ExecutionStatusSucceeded
	write("connection-complete", connection.request("GET", "/connections/codex", nil, session))

	response := httptest.NewRecorder()
	render(context.Background(), response, 200, page{
		Title: "Connect Claude", User: connection.user, CSRF: "fixture-csrf",
		Connection: &connectionView{
			Provider: "claude", Name: "Claude", State: "Authorization code needed",
			Message: "Enter the authorization code to continue.", Attempt: "fixture-attempt",
			Response: true, Refresh: true,
		},
	})
	write("connection-response", response)
}
