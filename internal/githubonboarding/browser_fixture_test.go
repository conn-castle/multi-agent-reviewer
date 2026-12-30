//go:build browserfixture

package githubonboarding

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/managementconfig"
)

func TestWriteBrowserSetupFixture(t *testing.T) {
	dir := os.Getenv("MAR_BROWSER_FIXTURE_DIR")
	if dir == "" {
		t.Fatal("MAR_BROWSER_FIXTURE_DIR is required")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	identity := BrowserIdentity{Account: "123456789012", Region: "us-east-1", Admin: managementconfig.User{ID: 77, Login: "approved-admin", Type: "User"}, Release: strings.Repeat("a", 64)}
	if raw := os.Getenv("MAR_BROWSER_FIXTURE_IDENTITY"); raw != "" {
		var selected struct {
			Account, Region, Administrator string
			AdminID                        int64
		}
		if err := json.Unmarshal([]byte(raw), &selected); err != nil {
			t.Fatal(err)
		}
		identity.Account, identity.Region, identity.Admin = selected.Account, selected.Region, managementconfig.User{ID: selected.AdminID, Login: selected.Administrator, Type: "User"}
	}
	t.Setenv("AWS_REGION", identity.Region)
	selectedOwner := Owner{ID: 42, Login: "example-org", Type: "Organization"}
	if os.Getenv("MAR_BROWSER_FIXTURE_IDENTITY") != "" {
		selectedOwner = Owner{ID: identity.Admin.ID, Login: identity.Admin.Login, Type: "User"}
	}
	now := time.Now()
	token := strings.Repeat("s", 43)
	p := &memoryParameters{values: map[string]string{managementconfig.OutputsParameter: `{"url":"https://customer.example"}`}}
	for key, value := range map[string]any{"identity": identity, "attempt": BrowserAttempt{Digest: SetupDigest(token), Expires: now.Add(time.Hour).Unix()}, "progress": BrowserProgress{Phase: "connect_github", Message: "Connect GitHub"}} {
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

	redemption := httptest.NewRecorder()
	h.ServeHTTP(redemption, httptest.NewRequest("GET", "https://customer.example/setup?token="+token, nil))
	if redemption.Code != 303 {
		t.Fatal("setup token did not redeem")
	}
	response, _ := json.Marshal(map[string]any{"status": redemption.Code, "headers": redemption.Header()})
	if err := os.WriteFile(filepath.Join(dir, "browser-setup-entry.json"), response, 0600); err != nil {
		t.Fatal(err)
	}
	welcome := httptest.NewRecorder()
	welcomeRequest := httptest.NewRequest("GET", "https://customer.example/setup/welcome", nil)
	welcomeRequest.AddCookie(&http.Cookie{Name: setupCookie, Value: token})
	h.ServeHTTP(welcome, welcomeRequest)
	if welcome.Code != 200 {
		t.Fatal("welcome page failed")
	}
	if err := os.WriteFile(filepath.Join(dir, "browser-setup-welcome.html"), welcome.Body.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	for name, owner := range map[string]string{"found": identity.Admin.Login, "error": "other-user"} {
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
		_ = WriteSetup(context.Background(), p, "selection", selectedOwner, true)
		_ = WriteSetup(context.Background(), p, "progress", BrowserProgress{Phase: phase, Execution: "arn:aws:states:" + identity.Region + ":" + identity.Account + ":execution:MultiAgentReviewerInstaller:github-1", Release: strings.Repeat("a", 64), Message: "Preparing your GitHub setup in AWS."}, true)
		if name != "preparing" {
			_ = WriteSetup(context.Background(), p, "onboarding", strings.Repeat("a", 43), true)
			state := strings.Repeat("a", 43)
			request := Request{State: state, Owner: selectedOwner.Login, OwnerType: selectedOwner.Type, OwnerID: selectedOwner.ID, Admin: identity.Admin.Login, AdminID: identity.Admin.ID, AppName: "MAR " + selectedOwner.Login, LifecycleURL: "https://lifecycle.example", ManagementURL: "https://customer.example", WebhookURL: "https://webhook.example", ExpiresAt: now.Add(time.Hour)}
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
				// Finish setup started a minute before this view.
				return BuildStatus{State: "RUNNING", Running: "arn:aws:states:" + identity.Region + ":" + identity.Account + ":execution:MultiAgentReviewerInstaller:complete-2", StartedAt: now.Add(-time.Minute)}, nil
			}
			return BuildStatus{State: "SUCCEEDED"}, nil
		}
		variant := httptest.NewRecorder()
		h.ServeHTTP(variant, req)
		if err := os.WriteFile(filepath.Join(dir, "browser-setup-"+name+".html"), variant.Body.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
	}
	// Render each approval checkpoint with no active AWS build.
	delete(p.values, SetupPrefix+"complete")
	state := strings.Repeat("a", 43)
	for _, name := range []string{"awaiting-app", "app-approved", "awaiting-repositories", "repositories-returned", "repositories-not-approved", "verifying-repositories"} {
		approvalHandler := h
		approvalHandler.Status = func(context.Context) (BuildStatus, error) { return BuildStatus{State: "SUCCEEDED"}, nil }
		phase := AwaitingAppApproval
		if name != "awaiting-app" {
			p.values[path(state, "complete")] = "mar-test"
		}
		if name == "awaiting-repositories" || name == "repositories-returned" || name == "repositories-not-approved" || name == "verifying-repositories" {
			phase = AwaitingRepositoryApproval
			p.values[path(state, "ready")] = "mar-test"
		}
		progress := BrowserProgress{Phase: string(phase), Release: identity.Release}
		if name == "repositories-not-approved" {
			progress.Message = RepositoryAccessNotFound
		}
		if err := WriteSetup(context.Background(), p, "progress", progress, true); err != nil {
			t.Fatal(err)
		}
		approvalRequest := req
		if name == "repositories-returned" || name == "repositories-not-approved" {
			approvalRequest = httptest.NewRequest("GET", "https://customer.example/setup?github=returned", nil)
			approvalRequest.AddCookie(&http.Cookie{Name: setupCookie, Value: token})
		}
		if name == "verifying-repositories" {
			approvalHandler.Status = func(context.Context) (BuildStatus, error) {
				return BuildStatus{State: "RUNNING", Running: "arn:aws:states:us-east-1:123456789012:execution:MultiAgentReviewerInstaller:github-verify"}, nil
			}
		}
		approval := httptest.NewRecorder()
		approvalHandler.ServeHTTP(approval, approvalRequest)
		if approval.Code != http.StatusOK {
			t.Fatalf("approval checkpoint %s: HTTP %d", name, approval.Code)
		}
		if err := os.WriteFile(filepath.Join(dir, "browser-setup-"+name+".html"), approval.Body.Bytes(), 0600); err != nil {
			t.Fatal(err)
		}
		if name == "awaiting-app" {
			request, err := (Handler{Parameters: p}).loadRequest(context.Background(), state)
			if err != nil {
				t.Fatal(err)
			}
			manifest, err := json.Marshal(request.manifest())
			if err != nil {
				t.Fatal(err)
			}
			form := url.Values{"manifest": {string(manifest)}}
			handoff := httptest.NewRequest("POST", "https://customer.example/setup/create-app?state="+state, strings.NewReader(form.Encode()))
			handoff.Header.Set("Origin", "https://customer.example")
			handoff.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			handoff.AddCookie(&http.Cookie{Name: setupCookie, Value: token})
			response := httptest.NewRecorder()
			approvalHandler.ServeHTTP(response, handoff)
			if response.Code != http.StatusTemporaryRedirect {
				t.Fatalf("GitHub App handoff: HTTP %d", response.Code)
			}
			if err := os.WriteFile(filepath.Join(dir, "browser-setup-create-app.location"), []byte(response.Header().Get("Location")), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	delete(p.values, path(state, "complete"))
	delete(p.values, path(state, "ready"))
	// A request that no longer matches the approved installation is a
	// definitive answer while the workflow still runs.
	{
		_ = WriteSetup(context.Background(), p, "progress", BrowserProgress{Phase: "connecting_github", Execution: "arn:aws:states:" + identity.Region + ":" + identity.Account + ":execution:MultiAgentReviewerInstaller:github-1", Release: strings.Repeat("a", 64), Message: "Preparing your GitHub setup in AWS."}, true)
		delete(p.values, SetupPrefix+"complete")
		state := strings.Repeat("a", 43)
		saved := p.values[path(state, "request")]
		request := Request{State: state, Owner: "example-org", OwnerType: "Organization", OwnerID: 43, Admin: identity.Admin.Login, AdminID: identity.Admin.ID, AppName: "MAR " + selectedOwner.Login, LifecycleURL: "https://lifecycle.example", ManagementURL: "https://customer.example", WebhookURL: "https://webhook.example", ExpiresAt: now.Add(time.Hour)}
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
	bridge, parameters, _, state, bridgeRequest := fixture(t)
	if os.Getenv("MAR_BROWSER_FIXTURE_IDENTITY") != "" {
		bridge.Now = func() time.Time { return now }
		bridgeRequest.Owner, bridgeRequest.OwnerType, bridgeRequest.OwnerID = selectedOwner.Login, selectedOwner.Type, selectedOwner.ID
		bridgeRequest.Admin, bridgeRequest.AdminID, bridgeRequest.AppName, bridgeRequest.ExpiresAt = identity.Admin.Login, identity.Admin.ID, "MAR "+selectedOwner.Login, now.Add(time.Hour)
		raw, _ := json.Marshal(bridgeRequest)
		parameters.values[path(state, "request")] = string(raw)
		_ = WriteSetup(context.Background(), parameters, "identity", identity, true)
		_ = WriteSetup(context.Background(), parameters, "attempt", BrowserAttempt{Digest: SetupDigest(token), Expires: now.Add(time.Hour).Unix()}, true)
	}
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
		if os.Getenv("MAR_BROWSER_FIXTURE_IDENTITY") != "" {
			request.AddCookie(&http.Cookie{Name: setupCookie, Value: token})
		}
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
	h.Status = func(context.Context) (BuildStatus, error) { return BuildStatus{State: "FAILED"}, nil }
	const failureReason = "github_connection_failed"
	_ = WriteSetup(context.Background(), p, "progress", BrowserProgress{Phase: "failed", Reason: failureReason, Release: strings.Repeat("a", 64), Message: SetupFailureMessage(failureReason)}, true)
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
	for name, phase := range map[string]string{"final-completing": "completing", "final-linking": "linking_account", "final-complete": "complete", "final-link-failed": "failed"} {
		reason, message := "", ""
		if phase == "failed" {
			reason = "account_connection_failed"
			message = SetupFailureMessage(reason)
			_ = WriteSetup(context.Background(), p, "complete", strings.Repeat("a", 64), true)
		}
		_ = WriteSetup(context.Background(), p, "progress", BrowserProgress{Phase: phase, Reason: reason, Message: message, Release: strings.Repeat("a", 64)}, true)
		running := phase == "completing" || phase == "linking_account"
		final.Status = func(context.Context) (BuildStatus, error) {
			if running {
				return BuildStatus{State: "RUNNING", Running: "arn:aws:states:" + identity.Region + ":" + identity.Account + ":execution:MultiAgentReviewerInstaller:complete-2", StartedAt: now.Add(-time.Minute)}, nil
			}
			if phase == "failed" {
				return BuildStatus{State: "FAILED"}, nil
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
