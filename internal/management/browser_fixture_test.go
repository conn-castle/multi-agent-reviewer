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
	license := newLicenseFixture(t)
	licenseSession := license.login(t)
	licensePage := license.request("GET", "/license", nil, licenseSession)
	write("license-connect", licensePage)
	writeOutcome("license-start", license.request("POST", "/license", url.Values{"csrf": {csrf(t, licensePage)}, "action": {"connect"}}, licenseSession), 303)
	write("license-waiting", license.request("GET", "/license", nil, licenseSession))

	settings := newFixture(t)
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
	emptyStages.Repositories["42"] = reviewsettings.Override{Name: "acme/widget", SynthesisFields: &reviewsettings.SelectionOverride{}}
	settings.h.Settings = &settingsMemory{doc: emptyStages}
	write("settings-empty-synthesis", settings.request("GET", "/settings?repository=42", nil, session))
	settings.h.Settings = &settingsMemory{doc: reviewsettings.Empty()}
	legacyPage := settings.request("GET", "/settings", nil, session)
	legacyDraft := blockSettingsForm(csrf(t, legacyPage), 0, reviewsettings.Defaults())
	legacyDraft.Set("reviewer_list_version", "2")
	legacyDraft.Del("repository")
	for _, block := range []string{"reviewers", "followups", "_normalization", "_combination"} {
		legacyDraft.Del(block + "_inherit")
	}
	legacyDraft.Set("synthesis_model", "bad model")
	legacyDraft.Set("synthesis_reasoning", "high")
	writeOutcome("settings-legacy-installation-error", settings.request("POST", "/settings", legacyDraft, session), 400)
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
	partial.Repositories["42"] = reviewsettings.Override{Name: "acme/widget", ReviewerFields: map[string]reviewsettings.InstanceOverride{
		"codex":  {Provider: "codex", SelectionOverride: reviewsettings.SelectionOverride{Model: &model}},
		"claude": {Provider: "claude", SelectionOverride: reviewsettings.SelectionOverride{ReviewIntensity: &intensity}},
	}, SynthesisFields: &reviewsettings.SelectionOverride{Model: &synthesis}, AutomaticFollowups: &followups}
	savedStore := &settingsMemory{doc: partial}
	settings.h.Settings = savedStore
	write("settings-partial", settings.request("GET", "/settings?repository=42", nil, session))
	resetDoc := reviewsettings.Empty()
	label := "Stored Codex label"
	enabled := false
	reasoning := resetDoc.Defaults.Reviewers["codex"].Reasoning
	resetDoc.Repositories["42"] = reviewsettings.Override{Name: "acme/widget", ReviewerFields: map[string]reviewsettings.InstanceOverride{
		"codex":  {Provider: "codex", Label: &label, Enabled: &enabled, SelectionOverride: reviewsettings.SelectionOverride{Model: &model, Reasoning: &reasoning}},
		"claude": {Provider: "claude", SelectionOverride: reviewsettings.SelectionOverride{ReviewIntensity: &intensity}},
	}}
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
	remove := url.Values{"csrf": {csrf(t, original)}, "repository": {"42"}, "revision": {"0"}, "remove_all": {"on"}}
	writeOutcome("settings-removal-unconfirmed", settings.request("POST", "/settings", remove, session), 503)
	removalStore.doc.Revision = 1
	removalStore.err = nil
	write("settings-removal-current", settings.request("GET", "/settings?repository=42", nil, session))
	settings.h.Readiness = func(context.Context) (InstallationStatus, error) { return InstallationStatus{}, nil }
	removalStore.doc.Revision = 0
	removalStore.err = errors.New("fixture storage failure")
	remove = url.Values{"csrf": {csrf(t, original)}, "revision": {"0"}, "remove_inaccessible": {"42"}}
	writeOutcome("settings-inaccessible-removal-unconfirmed", settings.request("POST", "/settings", remove, session), 503)
	removalStore.doc.Revision = 1
	removalStore.err = nil
	write("settings-inaccessible-removal-current", settings.request("GET", "/settings", nil, session))
	settings.h.Readiness = func(context.Context) (InstallationStatus, error) {
		return InstallationStatus{Total: 1, Repositories: []Repository{{ID: 42, Name: "acme/widget"}}}, nil
	}
	recovery := reviewsettings.Empty()
	recovery.Defaults.Instances = recovery.Defaults.ReviewerInstances()[1:]
	recovery.Defaults.Reviewers = nil
	recovery.Repositories["42"] = reviewsettings.Override{Name: "acme/widget", ReviewerFields: map[string]reviewsettings.InstanceOverride{
		"codex": {Provider: "codex", Enabled: &enabled},
	}}
	recoveryStore := &settingsMemory{doc: recovery}
	settings.h.Settings = recoveryStore
	writeOutcome("settings-recovery", settings.request("GET", "/settings?repository=42", nil, session), 503)
	recoveryStore.doc.Revision = 1
	remove = url.Values{"csrf": {csrf(t, original)}, "repository": {"42"}, "revision": {"0"}, "remove_all": {"on"}}
	writeOutcome("settings-recovery-conflict", settings.request("POST", "/settings", remove, session), 409)
	writeOutcome("settings-recovery-current", settings.request("GET", "/settings?repository=42", nil, session), 503)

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
