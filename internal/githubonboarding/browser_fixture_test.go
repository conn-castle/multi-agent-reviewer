//go:build browserfixture

package githubonboarding

import (
	"context"
	"encoding/json"
	"errors"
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
	p := &connectSSM{values: map[string]string{management.OutputsParameter: `{"url":"https://customer.example"}`}}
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

	for name, owner := range map[string]string{"found": "approved-admin", "error": "other-user"} {
		lookup := httptest.NewRequest("POST", "https://customer.example/setup/lookup", strings.NewReader("kind=User&organization=&owner="+owner))
		lookup.Header.Set("Origin", "https://customer.example")
		lookup.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		lookup.AddCookie(&http.Cookie{Name: setupCookie, Value: token})
		result := httptest.NewRecorder()
		h.ServeHTTP(result, lookup)
		if err := os.WriteFile(filepath.Join(dir, "browser-setup-"+name+".html"), result.Body.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
	}
	// Render the same production handler at each customer-visible boundary.
	for _, name := range []string{"preparing", "ready", "connected", "deploying"} {
		phase := "connecting_github"
		if name == "connected" || name == "deploying" {
			phase = "confirm_installation"
		}
		_ = WriteSetup(context.Background(), p, "selection", Owner{ID: 42, Login: "example-org", Type: "Organization"}, true)
		_ = WriteSetup(context.Background(), p, "progress", BrowserProgress{Phase: phase, Execution: "arn:aws:states:us-east-1:123456789012:execution:MultiAgentReviewerInstaller:github-1", Release: strings.Repeat("a", 64), Message: "Preparing your GitHub setup in AWS."}, true)
		if name != "preparing" {
			_ = WriteSetup(context.Background(), p, "onboarding", strings.Repeat("a", 43), true)
			state := strings.Repeat("a", 43)
			request := Request{State: state, Owner: "example-org", OwnerType: "Organization", OwnerID: 42, Admin: "approved-admin", AdminID: 77, AppName: "MAR example", ManagementURL: "https://customer.example", WebhookURL: "https://webhook.example", ExpiresAt: now.Add(time.Hour)}
			raw, _ := json.Marshal(request)
			p.values[path(state, "request")] = string(raw)
		}
		if name == "deploying" {
			_ = WriteSetup(context.Background(), p, "complete", strings.Repeat("a", 64), true)
		}
		active := name != "connected"
		h.Status = func(context.Context) (BuildStatus, error) {
			if active {
				// A run other than the one that wrote the progress.
				return BuildStatus{State: "RUNNING", Running: "arn:aws:states:us-east-1:123456789012:execution:MultiAgentReviewerInstaller:complete-2"}, nil
			}
			return BuildStatus{State: "SUCCEEDED"}, nil
		}
		variant := httptest.NewRecorder()
		h.ServeHTTP(variant, req)
		if err := os.WriteFile(filepath.Join(dir, "browser-setup-"+name+".html"), variant.Body.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
	}
	// A request that no longer matches the approved installation is a
	// definitive answer while the workflow still runs.
	{
		_ = WriteSetup(context.Background(), p, "progress", BrowserProgress{Phase: "connecting_github", Execution: "arn:aws:states:us-east-1:123456789012:execution:MultiAgentReviewerInstaller:github-1", Release: strings.Repeat("a", 64), Message: "Preparing your GitHub setup in AWS."}, true)
		delete(p.values, SetupPrefix+"complete")
		state := strings.Repeat("a", 43)
		saved := p.values[path(state, "request")]
		request := Request{State: state, Owner: "example-org", OwnerType: "Organization", OwnerID: 43, Admin: "approved-admin", AdminID: 77, AppName: "MAR example", ManagementURL: "https://customer.example", WebhookURL: "https://webhook.example", ExpiresAt: now.Add(time.Hour)}
		raw, _ := json.Marshal(request)
		p.values[path(state, "request")] = string(raw)
		h.Status = func(context.Context) (BuildStatus, error) { return BuildStatus{State: "RUNNING"}, nil }
		mismatch := httptest.NewRecorder()
		h.ServeHTTP(mismatch, req)
		if mismatch.Code != http.StatusConflict {
			t.Fatalf("mismatched request response %d", mismatch.Code)
		}
		if err := os.WriteFile(filepath.Join(dir, "browser-setup-request-mismatch.html"), mismatch.Body.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
		p.values[path(state, "request")] = saved
	}
	// The callback bridge uses the real onboarding handler and canonical
	// worker status, including a saved App whose installer has stopped.
	bridge, parameters, _, state, _ := fixture(t)
	parameters.values[path(state, "complete")] = "mar-test"
	for _, name := range []string{"github-waiting", "github-ready", "github-stopped", "github-unavailable"} {
		bridge.Status = func(context.Context) (BuildStatus, error) {
			switch name {
			case "github-stopped":
				return BuildStatus{State: "FAILED"}, nil
			case "github-unavailable":
				return BuildStatus{}, errors.New("throttled")
			}
			return BuildStatus{State: "RUNNING"}, nil
		}
		delete(parameters.values, path(state, "ready"))
		if name == "github-ready" {
			parameters.values[path(state, "ready")] = "mar-test"
		}
		request := httptest.NewRequest("GET", "https://customer.example/github/setup?state="+state+"&flow=browser", nil)
		request.Header.Set("X-MAR-Status", "1")
		result := httptest.NewRecorder()
		bridge.ServeHTTP(result, request)
		if name == "github-stopped" {
			// Stopped work is reported by the installation status.
			if result.Code != http.StatusSeeOther {
				t.Fatalf("stopped bridge response %d", result.Code)
			}
			if err := os.WriteFile(filepath.Join(dir, "browser-setup-"+name+".location"), []byte(result.Header().Get("Location")), 0600); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if name == "github-unavailable" && result.Code != http.StatusServiceUnavailable {
			t.Fatalf("transient bridge response %d", result.Code)
		}
		if err := os.WriteFile(filepath.Join(dir, "browser-setup-"+name+".html"), result.Body.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
	}
	// A stopped GitHub step offers Resume beside Refresh status.
	delete(p.values, SetupPrefix+"complete")
	_ = WriteSetup(context.Background(), p, "progress", BrowserProgress{Phase: "failed", Release: strings.Repeat("a", 64), Message: "Installation stopped."}, true)
	h.Status = func(context.Context) (BuildStatus, error) { return BuildStatus{State: "FAILED"}, nil }
	stopped := httptest.NewRecorder()
	h.ServeHTTP(stopped, req)
	if err := os.WriteFile(filepath.Join(dir, "browser-setup-failed.html"), stopped.Body.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	// A transient status read failure renders the real 503 installation page.
	h.Status = func(context.Context) (BuildStatus, error) { return BuildStatus{}, errors.New("throttled") }
	unavailable := httptest.NewRecorder()
	h.ServeHTTP(unavailable, req)
	if unavailable.Code != 503 {
		t.Fatalf("transient failure response %d", unavailable.Code)
	}
	if err := os.WriteFile(filepath.Join(dir, "browser-setup-unavailable.html"), unavailable.Body.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	// After the final update replaces bootstrap, the full function renders the
	// same page read-only until AWS reports completion.
	final := h
	final.Final = true
	for name, phase := range map[string]string{"final-completing": "completing", "final-complete": "complete"} {
		_ = WriteSetup(context.Background(), p, "progress", BrowserProgress{Phase: phase, Release: strings.Repeat("a", 64)}, true)
		running := phase == "completing"
		final.Status = func(context.Context) (BuildStatus, error) {
			if running {
				return BuildStatus{State: "RUNNING", Running: "arn:aws:states:us-east-1:123456789012:execution:MultiAgentReviewerInstaller:complete-2"}, nil
			}
			return BuildStatus{State: "SUCCEEDED"}, nil
		}
		variant := httptest.NewRecorder()
		final.ServeHTTP(variant, req)
		if err := os.WriteFile(filepath.Join(dir, "browser-setup-"+name+".html"), variant.Body.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "browser-setup.js"), browserScript, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "setup.css"), setupCSS, 0600); err != nil {
		t.Fatal(err)
	}
	headers, _ := json.Marshal(out.Header())
	if err := os.WriteFile(filepath.Join(dir, "browser-setup.headers.json"), headers, 0600); err != nil {
		t.Fatal(err)
	}
}
