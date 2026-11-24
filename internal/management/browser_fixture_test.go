//go:build browserfixture

package management

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	sfntypes "github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/branding"
	"github.com/conn-castle/multi-agent-reviewer/internal/modelcatalog"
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
	writeOutcome := func(name string, w *httptest.ResponseRecorder, want int) {
		t.Helper()
		if w.Code != want {
			t.Fatalf("%s: response %d: %s", name, w.Code, w.Body.String())
		}
		if err := os.WriteFile(filepath.Join(dir, name+".html"), w.Body.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		headers, err := json.Marshal(w.Header())
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name+".headers.json"), headers, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	write := func(name string, w *httptest.ResponseRecorder) { writeOutcome(name, w, 200) }
	identity := branding.Installation{Account: "123456789012", Region: "us-east-1", Administrator: "owner"}
	var reviewIdentity struct {
		Account, Region, Administrator string
		AdminID                        int64
	}
	if raw := os.Getenv("MAR_BROWSER_FIXTURE_IDENTITY"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &reviewIdentity); err != nil {
			t.Fatal(err)
		}
		identity = branding.Installation{Account: reviewIdentity.Account, Region: reviewIdentity.Region, Administrator: reviewIdentity.Administrator}
	}
	decorate := func(f *fixture) {
		if reviewIdentity.AdminID > 0 {
			f.user = User{ID: reviewIdentity.AdminID, Login: identity.Administrator, Type: "User"}
			f.config.Owner = f.user
		}
		f.h.Installation = func(context.Context) (branding.Installation, error) { return identity, nil }
	}
	license := newLicenseFixture(t)
	decorate(license.fixture)
	licenseSession := license.login(t)
	licensePage := license.request("GET", "/license", nil, licenseSession)
	write("license-connect", licensePage)
	writeOutcome("license-start", license.request("POST", "/license", url.Values{"csrf": {csrf(t, licensePage)}, "action": {"connect"}}, licenseSession), 303)
	write("license-waiting", license.request("GET", "/license", nil, licenseSession))

	settings := newFixture(t)
	decorate(settings)
	settings.h.Settings = &settingsMemory{doc: reviewsettings.Empty()}
	settings.h.Readiness = func(context.Context) (InstallationStatus, error) {
		return InstallationStatus{Total: 1, Repositories: []Repository{{ID: 42, Name: "acme/widget"}}}, nil
	}
	session := settings.login(t)
	write("settings-installation", settings.request("GET", "/settings", nil, session))
	write("settings-repository", settings.request("GET", "/settings?repository=42", nil, session))
	catalogFixture, catalogCloud := connectionFixture(t)
	catalogFixture.h.Readiness = settings.h.Readiness
	catalogStore := addCatalog(catalogFixture, catalogCloud)
	catalogStore.rows["claude"] = modelcatalog.Catalog{Updated: catalogFixture.now.Unix(), Choices: modelcatalog.Choices{Models: []string{"haiku", "sonnet"}, Efforts: []string{"low", "medium", "high"}}}
	catalogSession := catalogFixture.login(t)
	write("settings-model-catalog", catalogFixture.request("GET", "/settings?repository=42", nil, catalogSession))

	emptyStages := reviewsettings.Empty()
	emptyStages.Defaults.Normalization = &reviewsettings.AgentSelection{Agent: "claude", Selection: reviewsettings.Selection{Model: "sonnet", Reasoning: "high"}}
	emptyStages.Defaults.Combination = &reviewsettings.AgentSelection{Agent: "muse", Selection: reviewsettings.Selection{Model: "muse-spark-1.3", Reasoning: "high"}}
	emptyStages.Repositories["42"] = reviewsettings.Override{Name: "acme/widget"}
	settings.h.Settings = &settingsMemory{doc: emptyStages}
	write("settings-inherited-stages", settings.request("GET", "/settings?repository=42", nil, session))
	settings.h.Settings = &settingsMemory{doc: reviewsettings.Empty()}
	stagePage := settings.request("GET", "/settings?repository=42", nil, session)
	stageSwitch := blockSettingsForm(csrf(t, stagePage), 0, reviewsettings.Defaults())
	stageSwitch.Del("_normalization_inherit")
	stageSwitch.Set("_normalization_agent", "claude")
	writeOutcome("settings-stage-switch-error", settings.request("POST", "/settings", stageSwitch, session), 400)
	partial := reviewsettings.Empty()
	model := "future-codex"
	intensity := "low"
	synthesis := "future-synthesis"
	followups := 0
	rows := partial.Defaults.ReviewerInstances()
	rows[0].Model = model
	rows[1].ReviewIntensity = intensity
	stage := partial.Defaults.NormalizationSelection()
	stage.Model = synthesis
	partial.Repositories["42"] = reviewsettings.Override{Name: "acme/widget", Instances: rows, NormalizationFields: &reviewsettings.AgentSelectionOverride{Agent: &stage.Agent, Model: &stage.Model, Reasoning: &stage.Reasoning}, CombinationFields: &reviewsettings.AgentSelectionOverride{Agent: &stage.Agent, Model: &stage.Model, Reasoning: &stage.Reasoning}, AutomaticFollowups: &followups}

	savedStore := &settingsMemory{doc: partial}
	settings.h.Settings = savedStore
	write("settings-customized", settings.request("GET", "/settings?repository=42", nil, session))
	resetDoc := reviewsettings.Empty()
	label := "Stored Codex label"
	enabled := false
	resetRows := resetDoc.Defaults.ReviewerInstances()
	resetRows[0].Label, resetRows[0].Enabled, resetRows[0].Model = label, enabled, model
	resetRows[1].ReviewIntensity = intensity
	resetDoc.Repositories["42"] = reviewsettings.Override{Name: "acme/widget", Instances: resetRows}

	settings.h.Settings = &settingsMemory{doc: resetDoc}
	write("settings-list-reset", settings.request("GET", "/settings?repository=42", nil, session))
	settings.h.Settings = savedStore
	original := settings.request("GET", "/settings?repository=42", nil, session)
	snapshot, err := partial.Resolve(42)
	if err != nil {
		t.Fatal(err)
	}
	form := blockSettingsForm(csrf(t, original), 0, snapshot.Settings)
	for _, block := range []string{"reviewers", "followups", "_normalization", "_combination"} {
		form.Del(block + "_inherit")
	}
	form.Set("codex_model", customChoice)
	form.Set("codex_model_custom", "edited-codex")
	savedStore.err = reviewsettings.ErrConflict
	writeOutcome("settings-conflict", settings.request("POST", "/settings", form, session), 409)
	savedStore.err = errors.New("fixture storage failure")
	writeOutcome("settings-save-error", settings.request("POST", "/settings", form, session), 503)
	savedStore.err = nil
	removalStore := &settingsMemory{doc: partial, err: errors.New("fixture storage failure")}
	settings.h.Settings = removalStore
	remove := url.Values{"reviewer_list_version": {"4"}, "csrf": {csrf(t, original)}, "repository": {"42"}, "revision": {"0"}, "remove_all": {"on"}}
	writeOutcome("settings-removal-unconfirmed", settings.request("POST", "/settings", remove, session), 503)
	removalStore.doc.Revision = 1
	removalStore.err = nil
	write("settings-removal-current", settings.request("GET", "/settings?repository=42", nil, session))
	settings.h.Readiness = func(context.Context) (InstallationStatus, error) { return InstallationStatus{}, nil }
	removalStore.doc.Revision = 0
	removalStore.err = errors.New("fixture storage failure")
	remove = url.Values{"reviewer_list_version": {"4"}, "csrf": {csrf(t, original)}, "revision": {"0"}, "remove_inaccessible": {"42"}}
	writeOutcome("settings-inaccessible-removal-unconfirmed", settings.request("POST", "/settings", remove, session), 503)
	removalStore.doc.Revision = 1
	removalStore.err = nil
	write("settings-inaccessible-removal-current", settings.request("GET", "/settings", nil, session))
	settings.h.Readiness = func(context.Context) (InstallationStatus, error) {
		return InstallationStatus{Total: 1, Repositories: []Repository{{ID: 42, Name: "acme/widget"}}}, nil
	}
	recovery := reviewsettings.Empty()
	recovery.Defaults.Instances = recovery.Defaults.ReviewerInstances()[1:]

	// Corrupt current stage data remains removable without a migration.
	agent := "claude"
	recovery.Repositories["42"] = reviewsettings.Override{Name: "acme/widget", NormalizationFields: &reviewsettings.AgentSelectionOverride{Agent: &agent}}

	recoveryStore := &settingsMemory{doc: recovery}
	settings.h.Settings = recoveryStore
	writeOutcome("settings-recovery", settings.request("GET", "/settings?repository=42", nil, session), 503)
	recoveryStore.doc.Revision = 1
	remove = url.Values{"reviewer_list_version": {"4"}, "csrf": {csrf(t, original)}, "repository": {"42"}, "revision": {"0"}, "remove_all": {"on"}}
	writeOutcome("settings-recovery-conflict", settings.request("POST", "/settings", remove, session), 409)
	writeOutcome("settings-recovery-current", settings.request("GET", "/settings?repository=42", nil, session), 503)

	connection, cloud := connectionFixture(t)
	decorate(connection)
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
	publishConnectionResult(t, connection.h.Connections, attempt)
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

	workspace, workspaceCloud := connectionFixture(t)
	decorate(workspace)
	workspace.h.Settings = &settingsMemory{doc: reviewsettings.Empty()}
	workspace.h.Connections.Machines = map[string]string{}
	for _, provider := range reviewsettings.Providers {
		workspace.h.Connections.Machines[provider] = "arn:aws:states:us-east-1:123456789012:stateMachine:" + provider
	}
	workspace.h.Readiness = settings.h.Readiness
	write("workspace-sign-in", workspace.request("GET", "/", nil))
	write("workspace", workspace.request("GET", "/", nil, workspace.login(t)))
	workspace.h.Licensing = &LicenseConnection{Store: workspace.store}
	workspace.store.records["licensing/state"] = Record{License: &licenseState{Installation: "c39b4041-1eb8-4811-9654-23ebd3e24a43", AccountID: qaAccount, Connection: "connected", Use: "commercial", Status: "trial_not_started"}}
	write("workspace-linked", workspace.request("GET", "/", nil, workspace.login(t)))
	required := page{User: workspace.user, Owner: workspace.config.Owner}
	workspace.h.readiness(context.Background(), &required)
	for _, entry := range required.Providers {
		if !entry.Required {
			continue
		}
		provider := entry.Provider
		path := "/connections/" + provider
		session := workspace.login(t)
		initial := workspace.request("GET", path, nil, session)
		started := workspace.request("POST", path, url.Values{"csrf": {csrf(t, initial)}}, session)
		if started.Code != 303 {
			t.Fatalf("provider fixture start %s: %d", provider, started.Code)
		}
		connection := workspace.h.Connections.forProvider(provider)
		record, err := connection.current(context.Background())
		if err != nil || record.Connection == nil {
			t.Fatal("provider fixture has no saved attempt")
		}
		publishConnectionResult(t, connection, *record.Connection)
		workspaceCloud.states[record.Connection.arn()] = sfntypes.ExecutionStatusSucceeded
	}
	write("workspace-ready", workspace.request("GET", "/", nil, workspace.login(t)))

	if reviewIdentity.AdminID == 0 {
		reviewIdentity.AdminID = 77
	}
	owner := User{ID: reviewIdentity.AdminID, Login: identity.Administrator}
	signedIn := Record{User: owner, CSRF: "fixture-csrf"}
	for name, view := range map[string]struct {
		session Record
		ready   bool
	}{
		"bootstrap-sign-in":            {Record{}, true},
		"bootstrap-sign-in-unverified": {Record{}, false},
		"bootstrap-github-unverified":  {signedIn, false},
		"bootstrap-finish":             {signedIn, true},
		"bootstrap-other-user":         {Record{User: User{ID: owner.ID + 1, Login: "another-admin"}, CSRF: "fixture-csrf"}, true},
	} {
		out := httptest.NewRecorder()
		renderBootstrap(branding.WithInstallation(context.Background(), identity), out, Config{Owner: owner}, view.session, view.ready)
		write(name, out)
	}
}
