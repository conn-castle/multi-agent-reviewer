package management

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

type settingsMemory struct {
	doc   reviewsettings.Document
	saves int
	err   error
}

func (s *settingsMemory) Load(context.Context) (reviewsettings.Document, error) {
	raw, _ := json.Marshal(s.doc)
	var d reviewsettings.Document
	err := json.Unmarshal(raw, &d)
	return d, err
}
func (s *settingsMemory) Save(_ context.Context, d reviewsettings.Document, revision int64) error {
	if s.err != nil {
		return s.err
	}
	if revision != s.doc.Revision {
		return reviewsettings.ErrConflict
	}
	d.Revision++
	s.doc = d
	s.saves++
	return nil
}

func TestDefaultsSavePreservesOverridesAndFailedEntries(t *testing.T) {
	f := newFixture(t)
	d := reviewsettings.Empty()
	d.Repositories["42"] = reviewsettings.Override{Name: "acme/widget", Reviewers: map[string]reviewsettings.Reviewer{"claude": {Enabled: true, Selection: reviewsettings.Selection{Model: "repo-model", Reasoning: "high"}}}}
	store := &settingsMemory{doc: d}
	f.h.Settings = store
	f.h.Readiness = func(context.Context) (InstallationStatus, error) {
		return InstallationStatus{Repositories: []Repository{{ID: 42, Name: "acme/widget"}}, Total: 1}, nil
	}
	cookie := f.login(t)
	page := f.request("GET", "/settings", nil, cookie)
	form := url.Values{"csrf": {csrf(t, page)}, "revision": {"0"}}
	for p, v := range d.Defaults.Reviewers {
		form.Set(p+"_model", v.Model)
		form.Set(p+"_reasoning", v.Reasoning)
		form.Set(p+"_enabled", "on")
	}
	form.Set("synthesis_model", "separate-final-model")
	form.Set("synthesis_reasoning", "high")
	form.Set("codex_model", "--invalid")
	response := f.request("POST", "/settings", form, cookie)
	if response.Code != 400 || !strings.Contains(response.Body.String(), `value="--invalid"`) || !strings.Contains(response.Body.String(), `id="codex_error"`) || store.saves != 0 {
		t.Fatal("invalid form was not preserved", response.Code)
	}
	if !strings.Contains(response.Body.String(), `<option value="42"`) {
		t.Fatal("invalid defaults submission lost repository selector")
	}
	form.Set("codex_model", "new-default")
	store.err = errors.New("database unavailable")
	response = f.request("POST", "/settings", form, cookie)
	if response.Code != 503 || !strings.Contains(response.Body.String(), `value="new-default"`) || !strings.Contains(response.Body.String(), "edits are preserved") || store.saves != 0 {
		t.Fatal("failed save lost draft", response.Code)
	}
	store.err = nil
	response = f.request("POST", "/settings", form, cookie)
	if response.Code != 303 {
		t.Fatal(response.Code, response.Body.String())
	}
	snapshot, err := store.doc.Resolve(42)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Settings.Reviewers["claude"].Model != "repo-model" || !snapshot.Settings.Reviewers["claude"].Enabled || snapshot.Settings.Reviewers["codex"].Model != "new-default" || snapshot.Settings.Synthesis.Model != "separate-final-model" {
		t.Fatal(snapshot)
	}
	f.h.Readiness = func(context.Context) (InstallationStatus, error) {
		return InstallationStatus{}, errors.New("GitHub unavailable")
	}
	page = f.request("GET", "/settings", nil, cookie)
	if page.Code != 200 || !strings.Contains(page.Body.String(), "repository list is unavailable") {
		t.Fatal("GitHub outage blocked defaults UI", page.Code)
	}
	form.Set("revision", "1")
	form.Set("codex_model", "defaults-during-outage")
	if response = f.request("POST", "/settings", form, cookie); response.Code != 303 {
		t.Fatal("GitHub outage blocked defaults save", response.Code)
	}
	form.Set("repository", "42")
	form.Set("revision", "2")
	if response = f.request("POST", "/settings", form, cookie); response.Code != 503 || store.saves != 2 {
		t.Fatal("repository edit bypassed live GitHub check", response.Code, store.saves)
	}
	response = f.request("GET", "/settings?saved=1&repository=42", nil, cookie)
	if response.Code != 503 || strings.Contains(response.Body.String(), "No settings were changed") {
		t.Fatal("failed GET falsely denied a preceding save", response.Code)
	}
}

func TestSettingsAuthenticatedEditingInheritanceAndConflict(t *testing.T) {
	f := newFixture(t)
	store := &settingsMemory{doc: reviewsettings.Empty()}
	f.h.Settings = store
	f.h.Readiness = func(context.Context) (InstallationStatus, error) {
		return InstallationStatus{Total: 1, Repositories: []Repository{{ID: 42, Name: "acme/widget"}}}, nil
	}
	if got := f.request("GET", "/settings", nil); got.Code != 200 || !strings.Contains(got.Body.String(), "Sign in with GitHub") || strings.Contains(got.Body.String(), `id="review-settings-form"`) || strings.Contains(got.Body.String(), "acme/widget") {
		t.Fatal("signed-out settings did not show a private sign-in page")
	}
	if got := f.request("POST", "/settings", url.Values{}); got.Code != 401 || store.saves != 0 {
		t.Fatal("anonymous settings write accepted", got.Code)
	}
	cookie := f.login(t)
	page := f.request("GET", "/settings?repository=42", nil, cookie)
	if page.Code != 200 || !strings.Contains(page.Body.String(), `data-source="codex_source" checked`) || !strings.Contains(page.Body.String(), `/assets/settings.js`) {
		t.Fatal(page.Code, page.Body.String())
	}
	form := url.Values{"csrf": {csrf(t, page)}, "revision": {"0"}, "repository": {"42"}}
	for _, p := range []string{"codex", "claude", "antigravity", "grok", "synthesis"} {
		form.Set(p+"_inherit", "on")
	}
	form.Del("claude_inherit")
	form.Set("claude_model", "custom-claude")
	form.Set("claude_reasoning", "high")
	form.Del("synthesis_inherit")
	form.Set("synthesis_model", "custom-synthesis")
	form.Set("synthesis_reasoning", "medium")
	if got := f.request("POST", "/settings", form, cookie); got.Code != 303 {
		t.Fatal(got.Code, got.Body.String())
	}
	snap, _ := store.doc.Resolve(42)
	if snap.Settings.Reviewers["claude"].Enabled || snap.Settings.Reviewers["claude"].Model != "custom-claude" || snap.Settings.Synthesis.Model != "custom-synthesis" {
		t.Fatal(snap)
	}
	if got := f.request("POST", "/settings", form, cookie); got.Code != 409 || store.saves != 1 {
		t.Fatal("stale form overwrote settings", got.Code)
	}
	form.Set("revision", "1")
	form.Set("repository", "99")
	if got := f.request("POST", "/settings", form, cookie); got.Code != 403 {
		t.Fatal("uninstalled repository accepted", got.Code)
	}
	form.Set("repository", "42")
	form.Set("csrf", "invalid")
	if got := f.request("POST", "/settings", form, cookie); got.Code != 403 {
		t.Fatal("CSRF bypass", got.Code)
	}
	form.Set("csrf", csrf(t, page))
	form.Set("claude_inherit", "on")
	form.Set("synthesis_inherit", "on")
	if got := f.request("POST", "/settings", form, cookie); got.Code != 303 {
		t.Fatal(got.Code, got.Body.String())
	}
	if len(store.doc.Repositories) != 0 {
		t.Fatal("reset left a pinned override")
	}
}

func TestInaccessibleOverrideCleanup(t *testing.T) {
	f := newFixture(t)
	d := reviewsettings.Empty()
	d.Repositories["99"] = reviewsettings.Override{Name: "acme/retired", Reviewers: map[string]reviewsettings.Reviewer{"claude": {Enabled: true, Selection: reviewsettings.Selection{Model: "retired-model", Reasoning: "low"}}}}
	d.Repositories["42"] = reviewsettings.Override{Name: "acme/widget", Reviewers: map[string]reviewsettings.Reviewer{"grok": {Enabled: true, Selection: reviewsettings.Selection{Model: "repo-model", Reasoning: "high"}}}}
	store := &settingsMemory{doc: d}
	f.h.Settings = store
	f.h.Readiness = func(context.Context) (InstallationStatus, error) {
		return InstallationStatus{Repositories: []Repository{{ID: 42, Name: "acme/widget"}}, Total: 1}, nil
	}
	cookie := f.login(t)
	page := f.request("GET", "/settings", nil, cookie)
	if page.Code != 200 || !strings.Contains(page.Body.String(), "acme/retired") || !strings.Contains(page.Body.String(), `name="remove_inaccessible" value="99"`) {
		t.Fatal("inaccessible override was hidden", page.Body.String())
	}
	form := url.Values{"csrf": {csrf(t, page)}, "revision": {"0"}, "remove_inaccessible": {"42"}}
	if got := f.request("POST", "/settings", form, cookie); got.Code != 403 || store.saves != 0 || store.doc.Repositories["42"].Name != "acme/widget" {
		t.Fatal("accessible override was removed as inaccessible", got.Code, store.saves)
	}
	form.Set("remove_inaccessible", "99")
	if got := f.request("POST", "/settings", form, cookie); got.Code != 303 || store.saves != 1 {
		t.Fatal("inaccessible override was not removed", got.Code, store.saves)
	}
	if _, ok := store.doc.Repositories["99"]; ok || store.doc.Repositories["42"].Name != "acme/widget" {
		t.Fatal("cleanup removed the wrong override", store.doc.Repositories)
	}
	form.Set("revision", "1")
	form.Set("remove_inaccessible", "99")
	if got := f.request("POST", "/settings", form, cookie); got.Code != 403 || store.saves != 1 {
		t.Fatal("missing stored override was treated as removable", got.Code)
	}
	f.h.Readiness = func(context.Context) (InstallationStatus, error) {
		return InstallationStatus{}, errors.New("GitHub unavailable")
	}
	form.Set("remove_inaccessible", "42")
	if got := f.request("POST", "/settings", form, cookie); got.Code != 503 || store.saves != 1 {
		t.Fatal("cleanup bypassed GitHub outage", got.Code, store.saves)
	}
}

func TestIncompleteRepositoryListDoesNotAuthorizeOrphanCleanup(t *testing.T) {
	f := newFixture(t)
	d := reviewsettings.Empty()
	d.Repositories["99"] = reviewsettings.Override{Name: "acme/retired", Reviewers: map[string]reviewsettings.Reviewer{"claude": {Enabled: true, Selection: reviewsettings.Selection{Model: "retired-model", Reasoning: "low"}}}}
	store := &settingsMemory{doc: d}
	f.h.Settings = store
	f.h.Readiness = func(context.Context) (InstallationStatus, error) {
		return InstallationStatus{Repositories: []Repository{{ID: 42, Name: "acme/widget"}}, Total: 2, Incomplete: true}, nil
	}
	cookie := f.login(t)
	page := f.request("GET", "/settings", nil, cookie)
	if page.Code != 200 || strings.Contains(page.Body.String(), `name="remove_inaccessible"`) || !strings.Contains(page.Body.String(), "repository list is incomplete") {
		t.Fatal("incomplete list treated stored overrides as inaccessible", page.Body.String())
	}
	if got := f.request("GET", "/settings?repository=99", nil, cookie); got.Code != 503 {
		t.Fatal("missing page treated as unauthorized", got.Code)
	}
	form := url.Values{"csrf": {csrf(t, page)}, "revision": {"0"}, "remove_inaccessible": {"99"}}
	if got := f.request("POST", "/settings", form, cookie); got.Code != 503 || store.saves != 0 {
		t.Fatal("incomplete list allowed orphan cleanup", got.Code, store.saves)
	}
}
