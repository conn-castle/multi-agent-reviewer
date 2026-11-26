package management

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/retention"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

func workspaceFixture(t *testing.T) (*fixture, *settingsMemory, *http.Cookie, string) {
	t.Helper()
	f := newFixture(t)
	store := &settingsMemory{doc: reviewsettings.Empty()}
	f.h.Settings = store
	f.h.Readiness = func(context.Context) (InstallationStatus, error) {
		return InstallationStatus{Repositories: []Repository{{ID: 42, Name: "acme/widget"}}, Total: 1}, nil
	}
	cookie := f.login(t)
	return f, store, cookie, csrf(t, f.request("GET", "/", nil, cookie))
}

func workspaceForm(t *testing.T, token string, revision int64, repository string, config workspaceConfig) url.Values {
	t.Helper()
	body, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	return url.Values{"csrf": {token}, "revision": {strconv.FormatInt(revision, 10)}, "repository": {repository}, "config": {string(body)}}
}

func TestWorkspaceSnapshotRequiresCurrentAdministratorAndExcludesPrivateState(t *testing.T) {
	f, _, cookie, _ := workspaceFixture(t)
	if got := f.request("GET", "/api/workspace", nil); got.Code != 401 {
		t.Fatalf("unsigned snapshot: %d", got.Code)
	}
	response := f.request("GET", "/api/workspace", nil, cookie)
	if response.Code != 200 || !strings.HasPrefix(response.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("snapshot: %d %s", response.Code, response.Body.String())
	}
	var snapshot struct {
		Revision     int64                 `json:"revision"`
		Repositories []workspaceRepository `json:"repositories"`
		Defaults     workspaceConfig       `json:"defaults"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &snapshot); err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Repositories) != 1 || snapshot.Repositories[0].ID != 42 || snapshot.Repositories[0].Name != "acme/widget" || snapshot.Repositories[0].Overrides.Reviewers != nil {
		t.Fatalf("repository inheritance lost: %+v", snapshot)
	}
	if snapshot.Defaults.Reviewers == nil || len(*snapshot.Defaults.Reviewers) != 5 {
		t.Fatal("canonical reviewer configuration missing")
	}
	for _, secret := range []string{f.config.ClientSecret, "Verifier", "KeyAttempt", "private-key", "refresh_token"} {
		if strings.Contains(response.Body.String(), secret) {
			t.Fatalf("snapshot leaked private state: %s", secret)
		}
	}
	// Revoking the grant generation also revokes API access for the old cookie.
	f.config.Generation = secret()
	if got := f.request("GET", "/api/workspace", nil, cookie); got.Code != 401 {
		t.Fatalf("stale authorization remained valid: %d", got.Code)
	}
}

func TestWorkspaceSnapshotShowsEachRepositoryOverOnlyItsOwnOverride(t *testing.T) {
	f, store, cookie, _ := workspaceFixture(t)
	f.h.Readiness = func(context.Context) (InstallationStatus, error) {
		return InstallationStatus{Repositories: []Repository{{ID: 42, Name: "acme/widget"}, {ID: 43, Name: "acme/gadget"}, {ID: 44, Name: "acme/tool"}}, Total: 3}, nil
	}
	one := 1
	stage := store.doc.Defaults.NormalizeSelection()
	stage.Model = "gpt-6-astra"
	store.doc.Repositories = map[string]reviewsettings.Override{
		"42": {Name: "acme/widget", AutomaticFollowups: &one},
		"44": {Name: "acme/tool", NormalizeFields: workspaceAgentOverride(&stage)},
	}
	response := f.request("GET", "/api/workspace", nil, cookie)
	var snapshot struct {
		Repositories []workspaceRepository `json:"repositories"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &snapshot); response.Code != 200 || err != nil || len(snapshot.Repositories) != 3 {
		t.Fatalf("snapshot: %d %s", response.Code, response.Body.String())
	}
	widget, gadget, tool := snapshot.Repositories[0].Overrides, snapshot.Repositories[1].Overrides, snapshot.Repositories[2].Overrides
	if widget.Followups == nil || *widget.Followups != 1 || widget.Reviewers != nil || widget.Normalize != nil || widget.Consolidate != nil {
		t.Fatalf("follow-up override: %+v", widget)
	}
	if !reflect.DeepEqual(gadget, workspaceConfig{}) {
		t.Fatalf("a repository without an override took another repository's: %+v", gadget)
	}
	if tool.Normalize == nil || *tool.Normalize != (workspaceStage{providerNames[stage.Agent], "gpt-6-astra", stage.Reasoning}) || tool.Consolidate != nil || tool.Followups != nil {
		t.Fatalf("stage override: %+v", tool)
	}
}

func TestWorkspaceSettingsSavePreservesInstanceIdentityAndIndependentInheritance(t *testing.T) {
	f, store, cookie, token := workspaceFixture(t)
	settings := workspaceDefaults(store.doc.Defaults)
	rows := *settings.Reviewers
	copy := rows[0]
	copy.ID, copy.Label, copy.Model = "codex_security", "Security pass", "gpt-6-astra"
	rows = append(rows, copy)
	settings.Reviewers = &rows
	response := f.request("POST", "/api/workspace/settings", workspaceForm(t, token, 0, "", settings), cookie)
	if response.Code != 200 {
		t.Fatalf("save defaults: %d %s", response.Code, response.Body.String())
	}
	got := store.doc.Defaults.ReviewerInstances()
	if len(got) != 6 || got[0].ID != "codex" || got[5].ID != copy.ID || got[5].Provider != "codex" || got[5].Model != "gpt-6-astra" {
		t.Fatalf("reviewer instances changed: %+v", got)
	}
	one := 1
	response = f.request("POST", "/api/workspace/settings", workspaceForm(t, token, 1, "42", workspaceConfig{Followups: &one}), cookie)
	if response.Code != 200 {
		t.Fatalf("repository save: %d %s", response.Code, response.Body.String())
	}
	effective, err := store.doc.Resolve(42)
	if err != nil || effective.Settings.FollowupLimit() != 1 || len(effective.Settings.ReviewerInstances()) != 6 || store.doc.Repositories["42"].Instances != nil {
		t.Fatalf("independent inheritance lost: %+v %v", effective, err)
	}
	response = f.request("POST", "/api/workspace/settings", workspaceForm(t, token, 2, "42", workspaceConfig{}), cookie)
	if response.Code != 200 || !store.doc.Repositories["42"].Empty() {
		t.Fatalf("reset did not restore inheritance: %d %+v", response.Code, store.doc.Repositories)
	}
}

func TestWorkspaceSettingsRejectStaleRevisionInaccessibleRepositoryAndInvalidModels(t *testing.T) {
	f, store, cookie, token := workspaceFixture(t)
	config := workspaceDefaults(store.doc.Defaults)
	for _, tc := range []struct {
		name, repository string
		revision         int64
		change           func(*workspaceConfig)
		status           int
	}{
		{"stale", "", 5, nil, 409},
		{"inaccessible", "43", 0, nil, 403},
		{"duplicate-instance", "", 0, func(c *workspaceConfig) { rows := *c.Reviewers; rows = append(rows, rows[0]); c.Reviewers = &rows }, 400},
		{"invalid-stage", "", 0, func(c *workspaceConfig) { c.Normalize = &workspaceStage{"Unsupported", "model", "low"} }, 400},
		{"invalid-gemini-effort", "", 0, func(c *workspaceConfig) {
			rows := append([]workspaceReviewer{}, (*c.Reviewers)...)
			rows[2].Reasoning = "high"
			c.Reviewers = &rows
		}, 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := config
			if tc.change != nil {
				tc.change(&changed)
			}
			response := f.request("POST", "/api/workspace/settings", workspaceForm(t, token, tc.revision, tc.repository, changed), cookie)
			if response.Code != tc.status {
				t.Fatalf("got %d: %s", response.Code, response.Body.String())
			}
			if store.doc.Revision != 0 {
				t.Fatal("rejected submission changed settings")
			}
		})
	}
}

func TestWorkspaceSettingsRejectNullWithoutChangingStoredSettings(t *testing.T) {
	f, store, cookie, token := workspaceFixture(t)
	form := url.Values{"csrf": {token}, "revision": {"0"}, "repository": {""}, "config": {"null"}}
	response := f.request("POST", "/api/workspace/settings", form, cookie)
	if response.Code != 400 || store.doc.Revision != 0 {
		t.Fatalf("null settings accepted: %d revision=%d", response.Code, store.doc.Revision)
	}
}

func TestWorkspaceSettingsRetainOriginCSRFAndDuplicateFieldChecks(t *testing.T) {
	f, store, cookie, token := workspaceFixture(t)
	form := workspaceForm(t, token, 0, "", workspaceDefaults(store.doc.Defaults))
	r := httptest.NewRequest("POST", f.config.Origin+"/api/workspace/settings", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.Header.Set("Origin", "https://untrusted.example")
	r.AddCookie(cookie)
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	if w.Code != 403 {
		t.Fatalf("origin accepted: %d", w.Code)
	}
	form.Set("csrf", "invalid")
	if w = f.request("POST", "/api/workspace/settings", form, cookie); w.Code != 403 {
		t.Fatalf("CSRF accepted: %d", w.Code)
	}
	form.Set("csrf", token)
	form.Add("revision", "0")
	if w = f.request("POST", "/api/workspace/settings", form, cookie); w.Code != 400 {
		t.Fatalf("duplicate field accepted: %d", w.Code)
	}
	if store.doc.Revision != 0 {
		t.Fatal("rejected requests changed settings")
	}
}

func TestWorkspaceShellEmbedsTheAPISnapshotOnceAndEscapesIt(t *testing.T) {
	f, _ := connectionFixture(t)
	checks := 0
	f.h.Readiness = func(context.Context) (InstallationStatus, error) {
		checks++
		return InstallationStatus{Repositories: []Repository{{ID: 42, Name: "acme/widget"}}, Total: 1}, nil
	}
	hostile := `</script><script>alert(1)</script><!--`
	f.h.InstallationComplete = func(context.Context) (bool, string, error) { return false, hostile, nil }
	cookie := f.login(t)
	checks = 0
	page := f.request("GET", "/", nil, cookie)
	if page.Code != 200 || checks != 1 {
		t.Fatalf("initial page: %d, repository checks %d", page.Code, checks)
	}
	body := page.Body.String()
	if strings.Contains(body, hostile) {
		t.Fatal("snapshot text escaped its inert JSON block")
	}
	const open = `<script type="application/json" id="workspace-bootstrap">`
	start := strings.Index(body, open)
	end := strings.Index(body[start+len(open):], "</script>")
	if start < 0 || end < 0 {
		t.Fatal("initial page omitted the workspace snapshot")
	}
	var embedded, api map[string]any
	if err := json.Unmarshal([]byte(body[start+len(open):start+len(open)+end]), &embedded); err != nil {
		t.Fatalf("embedded snapshot is not JSON: %v", err)
	}
	response := f.request("GET", "/api/workspace", nil, cookie)
	if err := json.Unmarshal(response.Body.Bytes(), &api); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(embedded, api) || embedded["installationMessage"] != hostile {
		t.Fatalf("embedded snapshot differs from the API:\n%v\n%v", embedded, api)
	}
	// The no-JavaScript fallback still renders its management forms.
	if !strings.Contains(body, `<noscript>`) || !strings.Contains(body, `action="/access/preview"`) {
		t.Fatal("no-JavaScript fallback lost its forms")
	}
}

type unreadableSettings struct{ settingsMemory }

func (*unreadableSettings) Load(context.Context) (reviewsettings.Document, error) {
	return reviewsettings.Document{}, errors.New("settings table unavailable")
}

type unlistableGrants struct{ *memoryStore }

func (unlistableGrants) List(context.Context, string) ([]Record, error) {
	return nil, errors.New("grants unavailable")
}

func TestWorkspaceSnapshotAndSaveReportDependencyFailures(t *testing.T) {
	f, store, cookie, token := workspaceFixture(t)
	read := func() (int, map[string]any) {
		response := f.request("GET", "/api/workspace", nil, cookie)
		var body map[string]any
		_ = json.Unmarshal(response.Body.Bytes(), &body)
		return response.Code, body
	}
	// Installation status that cannot be read is shown as unconfirmed, not
	// as installed, and the workspace remains usable.
	f.h.InstallationComplete = func(context.Context) (bool, string, error) { return true, "", errors.New("ssm throttled") }
	if code, body := read(); code != 200 || body["installed"] != false || body["ready"] != false || !strings.Contains(body["installationMessage"].(string), "could not be confirmed") {
		t.Fatalf("installation failure: %d %v", code, body)
	}
	f.h.InstallationComplete = nil
	f.h.Store = unlistableGrants{f.store}
	if code, body := read(); code != 503 || body["error"] != "workspace_administrators_unavailable" {
		t.Fatalf("grant failure: %d %v", code, body)
	}
	f.h.Store = f.store
	f.h.Settings = &unreadableSettings{}
	if code, body := read(); code != 503 || body["error"] != "workspace_settings_unavailable" {
		t.Fatalf("settings failure: %d %v", code, body)
	}
	f.h.Settings = store
	// A save that loses a concurrent write is a conflict; any other storage
	// failure is unconfirmed. Neither changes the saved settings.
	config := workspaceDefaults(store.doc.Defaults)
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{{reviewsettings.ErrConflict, 409, "workspace_settings_conflict"}, {errors.New("dynamodb unavailable"), 503, "workspace_settings_save_failed"}} {
		store.err = tc.err
		response := f.request("POST", "/api/workspace/settings", workspaceForm(t, token, 0, "", config), cookie)
		if response.Code != tc.status || !strings.Contains(response.Body.String(), tc.code) || store.doc.Revision != 0 {
			t.Fatalf("save failure %v: %d %s", tc.err, response.Code, response.Body)
		}
	}
}

func TestWorkspaceConnectionActionsMapStaleAndInvalidRequests(t *testing.T) {
	f, cloud := connectionFixture(t)
	f.h.Readiness = func(context.Context) (InstallationStatus, error) {
		return InstallationStatus{Repositories: []Repository{{ID: 42, Name: "acme/widget"}}, Total: 1}, nil
	}
	cookie := f.login(t)
	token := csrf(t, f.request("GET", "/", nil, cookie))
	post := func(provider string, values url.Values) (int, string) {
		values.Set("csrf", token)
		response := f.request("POST", "/api/workspace/connections/"+provider, values, cookie)
		return response.Code, response.Body.String()
	}
	if code, body := post("codex", url.Values{"action": {"start"}, "attempt": {""}}); code != 200 || !strings.Contains(body, `"Attempt"`) {
		t.Fatalf("start: %d %s", code, body)
	}
	attempt := currentAttempt(t, f)
	for _, tc := range []struct {
		name   string
		values url.Values
		status int
	}{
		{"disconnect a replaced attempt", url.Values{"action": {"disconnect"}, "attempt": {"0000000000000000"}}, 409},
		{"disconnect a running sign-in", url.Values{"action": {"disconnect"}, "attempt": {attempt.ID}}, 409},
		{"respond without an approval prompt", url.Values{"action": {"respond"}, "attempt": {attempt.ID}, "response": {"code#state"}}, 400},
		{"unsupported action", url.Values{"action": {"approve"}}, 400},
		{"unexpected field", url.Values{"action": {"check"}, "provider": {"claude"}}, 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if code, body := post("codex", tc.values); code != tc.status {
				t.Fatalf("got %d: %s", code, body)
			}
		})
	}
	if code, _ := post("unknown", url.Values{"action": {"check"}}); code != 404 {
		t.Fatalf("unknown provider: %d", code)
	}
	if len(cloud.starts) != 1 {
		t.Fatalf("rejected actions started tasks: %d", len(cloud.starts))
	}
}

// A failed reconnect retires the connected receipt but keeps the saved
// credentials, so removal stays available once no native writer can remain.
func TestWorkspaceDisconnectRemainsAvailableAfterAFailedReconnect(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  types.ExecutionStatus
		stopped time.Duration
		offered bool
	}{
		{"failed", types.ExecutionStatusFailed, 0, true},
		{"timed out while its native task may still run", types.ExecutionStatusTimedOut, 16 * time.Minute, false},
		{"timed out after its native task stopped", types.ExecutionStatusTimedOut, 17 * time.Minute, true},
		{"still running", types.ExecutionStatusRunning, 0, false},
		// The login start was not confirmed and may still be created.
		{"start unconfirmed", "", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, cloud := connectionFixture(t)
			f.h.Readiness = func(context.Context) (InstallationStatus, error) {
				return InstallationStatus{Repositories: []Repository{{ID: 42, Name: "acme/widget"}}, Total: 1}, nil
			}
			cookie := f.login(t)
			token := csrf(t, f.request("GET", "/", nil, cookie))
			post := func(values url.Values) int {
				values.Set("csrf", token)
				return f.request("POST", "/api/workspace/connections/codex", values, cookie).Code
			}
			codex := func() workspaceConnection {
				var snapshot struct {
					Connections []workspaceConnection `json:"connections"`
				}
				response := f.request("GET", "/api/workspace", nil, cookie)
				if err := json.Unmarshal(response.Body.Bytes(), &snapshot); err != nil {
					t.Fatalf("snapshot: %d %v", response.Code, err)
				}
				for _, c := range snapshot.Connections {
					if c.Provider == "Codex" {
						return c
					}
				}
				t.Fatalf("Codex connection absent: %s", response.Body.String())
				return workspaceConnection{}
			}
			if code := post(url.Values{"action": {"start"}, "attempt": {""}}); code != 200 {
				t.Fatalf("connect: %d", code)
			}
			connected := currentAttempt(t, f)
			cloud.states[connected.arn()] = types.ExecutionStatusSucceeded
			publishConnectionResult(t, f.h.Connections, connected)
			if view := codex(); !view.Connected || !view.Disconnect {
				t.Fatalf("connected account: %+v", view)
			}
			cloud.failStart = tc.status == ""
			if code := post(url.Values{"action": {"start"}, "attempt": {connected.ID}}); code != 200 && !cloud.failStart {
				t.Fatalf("reconnect: %d", code)
			}
			cloud.failStart = false
			reconnect := currentAttempt(t, f)
			if reconnect.ID == connected.ID {
				t.Fatal("reconnect did not record a new sign-in")
			}
			if tc.status != "" {
				cloud.states[reconnect.arn()] = tc.status
			}
			if tc.stopped > 0 {
				at := f.now.Add(-tc.stopped)
				cloud.stoppedAt = &at
			}
			view := codex()
			if view.Connected || view.Disconnect != tc.offered {
				t.Fatalf("after %s reconnect: %+v", tc.status, view)
			}
			starts := len(cloud.starts)
			code := post(url.Values{"action": {"disconnect"}, "attempt": {reconnect.ID}})
			if !tc.offered {
				if code != 409 || len(cloud.starts) != starts || currentAttempt(t, f).ID != reconnect.ID {
					t.Fatalf("disconnect replaced a sign-in that may still write credentials: %d", code)
				}
				return
			}
			removal := currentAttempt(t, f)
			if code != 200 || removal.Operation != "disconnect" || removal.Retired == nil || removal.Retired.ID != reconnect.ID {
				t.Fatalf("disconnect after %s reconnect: %d %+v", tc.status, code, removal)
			}
			if len(cloud.starts) != starts+1 || *cloud.starts[starts].Name != removal.ID {
				t.Fatal("credential removal task was not started")
			}
		})
	}
}

func TestWorkspaceAssetsAreCachedOnlyAtTheirExactVersion(t *testing.T) {
	f := newFixture(t)
	for _, tc := range []struct {
		method, path string
		status       int
		cache        string
	}{
		{"GET", "/assets/dashboard.js?v=" + workspaceVersion, 200, "public, max-age=31536000, immutable"},
		{"GET", "/assets/dashboard.css?v=" + workspaceVersion, 200, "public, max-age=31536000, immutable"},
		{"GET", "/assets/sign-in.js?v=" + workspaceVersion, 200, "public, max-age=31536000, immutable"},
		{"GET", "/assets/sign-in.js?v=stale", 200, "no-store"},
		{"GET", "/assets/dashboard.js", 200, "no-store"},
		{"GET", "/assets/dashboard.js?v=stale", 200, "no-store"},
		{"GET", "/assets/providers/claude-mark.svg", 200, "no-store"},
		{"GET", "/assets/providers/missing.svg", 404, "no-store"},
		{"POST", "/assets/dashboard.js", 405, "no-store"},
	} {
		response := f.request(tc.method, tc.path, nil)
		if response.Code != tc.status || response.Header().Get("Cache-Control") != tc.cache {
			t.Fatalf("%s %s: %d %q", tc.method, tc.path, response.Code, response.Header().Get("Cache-Control"))
		}
	}
	if got := f.request("GET", "/assets/dashboard.js", nil).Header().Get("Content-Type"); got != "text/javascript; charset=utf-8" {
		t.Fatalf("script content type: %q", got)
	}
}

func TestWorkspaceReportsReviewRetentionHealth(t *testing.T) {
	f, _, cookie, _ := workspaceFixture(t)
	now := f.h.now()
	f.h.RetentionActivated = now.Add(-90 * 24 * time.Hour)
	for _, row := range []struct {
		checkpoint retention.Checkpoint
		err        error
		want       string
	}{
		{retention.Checkpoint{LastCompleted: now.Add(-43 * 24 * time.Hour), ProtectedUntil: now.Add(16 * 24 * time.Hour), Failures: 2}, nil, ""},
		{retention.Checkpoint{LastCompleted: now.Add(-44 * 24 * time.Hour), ProtectedUntil: now.Add(15 * 24 * time.Hour)}, nil, "Retention renewal is overdue for review history."},
		{retention.Checkpoint{}, nil, "Retention renewal is overdue for review history."},
		{retention.Checkpoint{LastCompleted: now, Failures: 3}, nil, "Retention renewal has failed repeatedly for review history."},
		{retention.Checkpoint{}, errors.New("private read error"), "Retention health could not be read for review history."},
	} {
		f.h.RetentionCheckpoint = func(context.Context) (retention.Checkpoint, error) { return row.checkpoint, row.err }
		res := f.request("GET", "/api/workspace", nil, cookie)
		var view workspaceView
		if err := json.Unmarshal(res.Body.Bytes(), &view); err != nil || res.Code != 200 {
			t.Fatalf("workspace response %d: %v", res.Code, err)
		}
		if row.want == "" && view.RetentionWarning != "" || row.want != "" &&
			(!strings.Contains(view.RetentionWarning, row.want) || !strings.Contains(view.RetentionWarning, "ReviewRetention Lambda logs")) {
			t.Fatalf("warning = %q, expected %q", view.RetentionWarning, row.want)
		}
	}
}

func TestWorkspaceReportsArchiveRetentionHealth(t *testing.T) {
	f, _, cookie, _ := workspaceFixture(t)
	now := f.h.now()
	f.h.RetentionCheckpoint = func(context.Context) (retention.Checkpoint, error) {
		return retention.Checkpoint{ProtectedUntil: now.Add(30 * 24 * time.Hour)}, nil
	}
	for _, row := range []struct {
		name          string
		activationAge time.Duration
		checkpoint    retention.Checkpoint
		want          string
	}{
		{"missing during grace period", 74 * 24 * time.Hour, retention.Checkpoint{}, ""},
		{"missing after grace period", 75 * 24 * time.Hour, retention.Checkpoint{}, "Retention renewal is overdue for archived review copies."},
		{"first cycle restarted", 91 * 24 * time.Hour, retention.Checkpoint{CycleStarted: now.Add(-time.Hour)}, "Retention renewal is overdue for archived review copies."},
		{"repeated failures during grace period", 24 * time.Hour, retention.Checkpoint{CycleStarted: now.Add(-time.Hour), Failures: 3}, "Retention renewal has failed repeatedly for archived review copies."},
		{"completed cycle still protected", 91 * 24 * time.Hour, retention.Checkpoint{ProtectedUntil: now.Add(16 * 24 * time.Hour)}, ""},
		{"completed cycle overdue", 91 * 24 * time.Hour, retention.Checkpoint{ProtectedUntil: now.Add(15 * 24 * time.Hour)}, "Retention renewal is overdue for archived review copies."},
	} {
		t.Run(row.name, func(t *testing.T) {
			f.h.RetentionActivated = now.Add(-row.activationAge)
			f.h.ArchiveRetentionCheckpoint = func(context.Context) (retention.Checkpoint, error) { return row.checkpoint, nil }
			res := f.request("GET", "/api/workspace", nil, cookie)
			var view workspaceView
			if err := json.Unmarshal(res.Body.Bytes(), &view); err != nil || res.Code != 200 {
				t.Fatalf("workspace response %d: %v", res.Code, err)
			}
			if row.want == "" && view.RetentionWarning != "" || row.want != "" && !strings.Contains(view.RetentionWarning, row.want) {
				t.Fatalf("archive checkpoint %+v gave warning %q, expected %q", row.checkpoint, view.RetentionWarning, row.want)
			}
		})
	}
}

func TestWorkspaceReportsBothRetentionWarningsAndLogsCheckpointReadFailures(t *testing.T) {
	f, _, cookie, _ := workspaceFixture(t)
	logs := captureLogs(t)
	f.h.RetentionActivated = f.h.now().Add(-91 * 24 * time.Hour)
	checkWarnings := func(history, archive string) {
		t.Helper()
		res := f.request("GET", "/api/workspace", nil, cookie)
		var view workspaceView
		if err := json.Unmarshal(res.Body.Bytes(), &view); err != nil || res.Code != 200 {
			t.Fatalf("workspace response %d: %v", res.Code, err)
		}
		if !strings.Contains(view.RetentionWarning, history) || !strings.Contains(view.RetentionWarning, archive) ||
			strings.Count(view.RetentionWarning, "ReviewRetention Lambda logs") != 1 {
			t.Fatalf("expected both checkpoint warnings with shared guidance, got %q", view.RetentionWarning)
		}
	}
	f.h.RetentionCheckpoint = func(context.Context) (retention.Checkpoint, error) {
		return retention.Checkpoint{}, nil
	}
	f.h.ArchiveRetentionCheckpoint = func(context.Context) (retention.Checkpoint, error) {
		return retention.Checkpoint{Failures: 3}, nil
	}
	checkWarnings("Retention renewal is overdue for review history.", "Retention renewal has failed repeatedly for archived review copies.")

	f.h.RetentionCheckpoint = func(context.Context) (retention.Checkpoint, error) {
		return retention.Checkpoint{}, errors.New("private history read error")
	}
	f.h.ArchiveRetentionCheckpoint = func(context.Context) (retention.Checkpoint, error) {
		return retention.Checkpoint{}, errors.New("private archive read error")
	}
	checkWarnings("Retention health could not be read for review history.", "Retention health could not be read for archived review copies.")
	checkpoints := map[string]int{}
	for _, record := range logs.all() {
		if record["msg"] == "review_retention_health_read_failed" {
			key, _ := record["checkpoint"].(string)
			checkpoints[key]++
		}
	}
	if !reflect.DeepEqual(checkpoints, map[string]int{"review-retention": 1, "review-retention-archive": 1}) {
		t.Fatalf("checkpoint read failures in logs = %v", checkpoints)
	}
}
