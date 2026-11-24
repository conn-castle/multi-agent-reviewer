package management

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dynamodbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/modelcatalog"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

func hasSelectedOption(page, id, value string) bool {
	start := strings.Index(page, `id="`+id+`"`)
	if start < 0 {
		return false
	}
	end := strings.Index(page[start:], "</select>")
	return end >= 0 && strings.Contains(page[start:start+end], `value="`+value+`" selected`)
}

func openTag(page, id string) string {
	needle := `id="` + id + `"`
	start := strings.Index(page, needle)
	if start < 0 {
		return ""
	}
	tagStart := strings.LastIndex(page[:start], "<")
	tagEnd := strings.Index(page[start:], ">")
	if tagStart < 0 || tagEnd < 0 {
		return ""
	}
	return page[tagStart : start+tagEnd]
}

func TestCustomSelectorChoiceSavesNativeValues(t *testing.T) {
	f := newFixture(t)
	store := &settingsMemory{doc: reviewsettings.Empty()}
	f.h.Settings = store
	f.h.Readiness = func(context.Context) (InstallationStatus, error) { return InstallationStatus{}, nil }
	cookie := f.login(t)
	page := f.request("GET", "/settings", nil, cookie)
	form := defaultSettingsForm(csrf(t, page), 0, store.doc.Defaults)
	for _, fixtureReviewer := range store.doc.Defaults.ReviewerInstances() {
		provider, reviewer := fixtureReviewer.Provider, fixtureReviewer.Reviewer
		form.Set(provider+"_model", reviewer.Model)
		form.Set(provider+"_reasoning", reviewer.Reasoning)
		form.Set(provider+"_enabled", "on")
	}
	form.Set("grok_model", customChoice)
	form.Set("grok_model_custom", "grok-future")
	form.Set("grok_reasoning", customChoice)
	form.Set("grok_reasoning_custom", "bad effort")
	response := f.request("POST", "/settings", form, cookie)
	if response.Code != 400 || !hasSelectedOption(response.Body.String(), "grok_reasoning", customChoice) || !strings.Contains(response.Body.String(), `value="bad effort"`) {
		t.Fatal("invalid custom effort did not remain editable after rejection")
	}
	form.Set("grok_reasoning_custom", "future")
	if response = f.request("POST", "/settings", form, cookie); response.Code != 303 {
		t.Fatalf("custom selector was not saved: %d %s", response.Code, response.Body.String())
	}
	if got := store.doc.Defaults.Instances[3].Reviewer; got.Model != "grok-future" || got.Reasoning != "future" {
		t.Fatalf("custom choice changed during save: %+v", got)
	}
	page = f.request("GET", "/settings", nil, cookie)
	if !hasSelectedOption(page.Body.String(), "grok_model", "grok-future") {
		t.Fatal("saved custom model was not available as a selected option")
	}
}

func TestAntigravityFixedEffortRejectsConflictsAndHidesTheControl(t *testing.T) {
	for _, tc := range []struct {
		model, effort, wantModel, wantEffort string
		omitEffort                           bool
	}{
		{model: "Gemini 3.8 Flash (High)", wantModel: "gemini-3.8-flash-high", wantEffort: "high", omitEffort: true},
		{model: "Gemini 3.8 Flash (High)", effort: "high", wantModel: "gemini-3.8-flash-high", wantEffort: "high"},
		{model: "gemini-3.8-flash-medium", effort: "medium", wantModel: "gemini-3.8-flash-medium", wantEffort: "medium"},
		{model: "claude-opus-4-6-thinking", effort: "medium", wantModel: "claude-opus-4-6-thinking", wantEffort: "medium"},
	} {
		for _, repo := range []string{"", "42"} {
			t.Run(tc.model+"/"+tc.effort+"/"+repo, func(t *testing.T) {
				f := newFixture(t)
				store := &settingsMemory{doc: reviewsettings.Empty()}
				f.h.Settings = store
				f.h.Readiness = func(context.Context) (InstallationStatus, error) {
					return InstallationStatus{Total: 1, Repositories: []Repository{{ID: 42, Name: "acme/widget"}}}, nil
				}
				cookie := f.login(t)
				page := f.request("GET", "/settings?repository="+repo, nil, cookie)
				body := page.Body.String()
				if !hasSelectedOption(body, "antigravity_model", "gemini-3.8-flash-low") {
					t.Fatal("fixed variant was not selected")
				}
				custom := openTag(body, "antigravity_model_custom")
				if !strings.Contains(custom, `value="gemini-3.8-flash-low"`) || strings.Contains(custom, "Gemini ") {
					t.Fatalf("custom model input is not the stored native ID: %s", custom)
				}
				if !strings.Contains(openTag(body, "antigravity_effort_field"), "hidden") || !strings.Contains(openTag(body, "antigravity_reasoning"), "disabled") {
					t.Fatal("matching fixed effort was editable on the initial page")
				}
				if strings.Contains(openTag(body, "codex_reasoning"), "disabled") {
					t.Fatal("independent effort was disabled")
				}
				form := defaultSettingsForm(csrf(t, page), 0, store.doc.Defaults)
				if repo != "" {
					form.Set("repository", repo)
				}
				form.Set("antigravity_model", tc.model)
				if tc.omitEffort {
					form.Del("antigravity_reasoning")
				} else {
					form.Set("antigravity_reasoning", tc.effort)
				}
				response := f.request("POST", "/settings", form, cookie)
				if response.Code != 303 {
					t.Fatal(response.Code, response.Body.String())
				}
				id, _ := strconv.ParseInt(repo, 10, 64)
				if id == 0 {
					id = 42
				}
				snapshot, err := store.doc.Resolve(id)
				if err != nil {
					t.Fatal(err)
				}
				got, _ := snapshot.Settings.FindInstance("antigravity")
				if got.Model != tc.wantModel || got.Reasoning != tc.wantEffort {
					t.Fatalf("stored %+v", got)
				}
				if repo != "" && store.doc.Defaults.Instances[2].Reviewer.Model != "gemini-3.8-flash-low" {
					t.Fatal("override changed defaults")
				}
				if codex, _ := snapshot.Settings.FindInstance("codex"); codex.Reviewer != reviewsettings.DefaultReviewer("codex") {
					t.Fatal("unrelated provider changed")
				}
				page = f.request("GET", "/settings?repository="+repo, nil, cookie)
				body = page.Body.String()
				effortHidden := strings.Contains(openTag(body, "antigravity_effort_field"), "hidden")
				effortDisabled := strings.Contains(openTag(body, "antigravity_reasoning"), "disabled")
				if reviewsettings.AntigravityModelEffort(tc.wantModel) == tc.wantEffort {
					if !effortHidden || !effortDisabled {
						t.Fatal("matching fixed effort stayed editable")
					}
				} else if effortHidden || effortDisabled {
					t.Fatal("independent effort hidden")
				}
			})
		}
	}
}

func TestAntigravityConflictingEffortIsRejected(t *testing.T) {
	for _, tc := range []struct{ model, effort, message string }{
		{"Gemini 3.8 Flash (High)", "low", "fixes reasoning to high"},
		{"gemini-3.8-flash-low", "forged", "fixes reasoning to low"},
		{"Gemini 3.1 Pro (High)", "low", "fixes reasoning to high"},
		{"gemini-3.8-flash-high", "", "reasoning must be a provider effort value"},
	} {
		t.Run(tc.model+"/"+tc.effort, func(t *testing.T) {
			f := newFixture(t)
			store := &settingsMemory{doc: reviewsettings.Empty()}
			f.h.Settings = store
			f.h.Readiness = func(context.Context) (InstallationStatus, error) { return InstallationStatus{}, nil }
			cookie := f.login(t)
			page := f.request("GET", "/settings", nil, cookie)
			form := defaultSettingsForm(csrf(t, page), 0, store.doc.Defaults)
			for _, fixtureReviewer := range store.doc.Defaults.ReviewerInstances() {
				p, v := fixtureReviewer.Provider, fixtureReviewer.Reviewer
				form.Set(p+"_model", v.Model)
				form.Set(p+"_reasoning", v.Reasoning)
				form.Set(p+"_enabled", "on")
			}
			form.Set("synthesis_model", "gpt-5.6-luna")
			form.Set("synthesis_reasoning", "low")
			form.Set("antigravity_model", tc.model)
			form.Set("antigravity_reasoning", tc.effort)
			response := f.request("POST", "/settings", form, cookie)
			body := response.Body.String()
			if response.Code != 400 || store.saves != 0 || !strings.Contains(body, tc.message) {
				t.Fatalf("conflict was not rejected: %d saves=%d %s", response.Code, store.saves, body)
			}
			if got := store.doc.Defaults.Instances[2].Reviewer; got.Model != "gemini-3.8-flash-low" || got.Reasoning != "low" {
				t.Fatalf("rejected save changed stored settings: %+v", got)
			}
			if strings.Contains(openTag(body, "antigravity_effort_field"), "hidden") || strings.Contains(openTag(body, "antigravity_reasoning"), "disabled") {
				t.Fatal("rejected effort stayed hidden")
			}
			if tc.effort == "forged" && !strings.Contains(body, `value="forged"`) {
				t.Fatal("rejected custom effort was not preserved")
			}
			if tc.effort == "low" && !hasSelectedOption(body, "antigravity_reasoning", "low") {
				t.Fatal("rejected effort selection was not preserved")
			}
		})
	}
}

type settingsMemory struct {
	doc reviewsettings.Document
	// attempts counts every Save call; saves counts the ones that stored.
	attempts, saves int
	err             error
	loadErr         error
}

func (s *settingsMemory) Load(context.Context) (reviewsettings.Document, error) {
	if s.loadErr != nil {
		return reviewsettings.Document{}, s.loadErr
	}
	raw, _ := json.Marshal(s.doc)
	var d reviewsettings.Document
	err := json.Unmarshal(raw, &d)
	return d, err
}
func (s *settingsMemory) Save(_ context.Context, d reviewsettings.Document, revision int64) error {
	s.attempts++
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
	d.Repositories["42"] = reviewsettings.Override{Name: "acme/widget", Instances: customReviewerBlock(map[string]reviewsettings.Reviewer{"claude": {Enabled: true, Selection: reviewsettings.Selection{Model: "repo-model", Reasoning: "high", ReviewIntensity: "medium"}}})}
	store := &settingsMemory{doc: d}
	f.h.Settings = store
	f.h.Readiness = func(context.Context) (InstallationStatus, error) {
		return InstallationStatus{Repositories: []Repository{{ID: 42, Name: "acme/widget"}}, Total: 1}, nil
	}
	cookie := f.login(t)
	page := f.request("GET", "/settings", nil, cookie)
	if !hasSelectedOption(page.Body.String(), "claude_reasoning", "high") || !hasSelectedOption(page.Body.String(), "claude_review_intensity", "medium") {
		t.Fatal("new installation did not display independent high reasoning / medium review intensity")
	}
	if strings.Contains(page.Body.String(), "recommends approval or changes") || !strings.Contains(page.Body.String(), "advisory COMMENT review") {
		t.Fatal("synthesis copy still describes approval-or-change recommendations")
	}
	form := defaultSettingsForm(csrf(t, page), 0, store.doc.Defaults)
	for _, fixtureReviewer := range d.Defaults.ReviewerInstances() {
		p, v := fixtureReviewer.Provider, fixtureReviewer.Reviewer
		form.Set(p+"_model", v.Model)
		form.Set(p+"_reasoning", v.Reasoning)
		form.Set(p+"_enabled", "on")
	}
	form.Set("_normalization_model", "separate-final-model")
	form.Set("_normalization_reasoning", "high")
	form.Set("codex_model", "--invalid")
	response := f.request("POST", "/settings", form, cookie)
	if response.Code != 400 || !strings.Contains(response.Body.String(), `value="--invalid"`) || !strings.Contains(response.Body.String(), `id="codex_error"`) || store.saves != 0 {
		t.Fatal("invalid form was not preserved", response.Code)
	}
	if !hasSelectedOption(response.Body.String(), "codex_model", customChoice) {
		t.Fatal("invalid custom model did not remain editable after rejection")
	}
	if !strings.Contains(response.Body.String(), `<option value="42"`) {
		t.Fatal("invalid defaults submission lost repository selector")
	}
	form.Set("codex_model", customChoice)
	form.Set("codex_model_custom", "new-default")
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
	claude, _ := snapshot.Settings.FindInstance("claude")
	codex, _ := snapshot.Settings.FindInstance("codex")
	if claude.Model != "repo-model" || !claude.Enabled || codex.Model != reviewsettings.DefaultReviewer("codex").Model || snapshot.Settings.NormalizationSelection().Model != "separate-final-model" {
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

func TestClaudeSettingsSaveIndependentIntensity(t *testing.T) {
	f := newFixture(t)
	d := reviewsettings.Empty()
	store := &settingsMemory{doc: d}
	f.h.Settings = store
	cookie := f.login(t)
	page := f.request("GET", "/settings", nil, cookie)
	form := defaultSettingsForm(csrf(t, page), 0, store.doc.Defaults)
	for _, fixtureReviewer := range d.Defaults.ReviewerInstances() {
		p, v := fixtureReviewer.Provider, fixtureReviewer.Reviewer
		form.Set(p+"_model", v.Model)
		form.Set(p+"_reasoning", v.Reasoning)
		form.Set(p+"_enabled", "on")
	}
	form.Set("synthesis_model", d.Defaults.NormalizationSelection().Model)
	form.Set("synthesis_reasoning", d.Defaults.NormalizationSelection().Reasoning)
	form.Set("claude_model", "opus")
	form.Set("claude_reasoning", "high")
	form.Set("claude_review_intensity", "max")
	bad := f.request("POST", "/settings", form, cookie)
	if bad.Code != 400 || store.saves != 0 || !strings.Contains(bad.Body.String(), `aria-invalid="true"`) {
		t.Fatalf("invalid intensity accepted: %d", bad.Code)
	}
	form.Set("claude_review_intensity", "low")
	if response := f.request("POST", "/settings", form, cookie); response.Code != 303 {
		t.Fatal(response.Code, response.Body.String())
	}
	got := store.doc.Defaults.Instances[1].Reviewer
	if got.Model != "opus" || got.Reasoning != "high" || got.ReviewIntensity != "low" {
		t.Fatalf("coupled settings: %+v", got)
	}
	page = f.request("GET", "/settings", nil, cookie)
	if !hasSelectedOption(page.Body.String(), "claude_review_intensity", "low") || !hasSelectedOption(page.Body.String(), "claude_reasoning", "high") {
		t.Fatal("saved controls not displayed independently")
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
	if page.Code != 200 || !strings.Contains(page.Body.String(), `name="reviewers_inherit" checked`) || !strings.Contains(page.Body.String(), `/assets/settings.js`) {
		t.Fatal(page.Code, page.Body.String())
	}
	form := blockSettingsForm(csrf(t, page), 0, store.doc.Defaults)
	form.Del("reviewers_inherit")
	form.Del("claude_enabled")
	form.Set("claude_model", "custom-claude")
	form.Set("claude_reasoning", "high")
	form.Del("_normalization_inherit")
	form.Set("_normalization_agent", "codex")
	form.Set("_normalization_model", "custom-synthesis")
	form.Set("_normalization_reasoning", "medium")
	if got := f.request("POST", "/settings", form, cookie); got.Code != 303 {
		t.Fatal(got.Code, got.Body.String())
	}
	snap, _ := store.doc.Resolve(42)
	claude, _ := snap.Settings.FindInstance("claude")
	if claude.Enabled || claude.Model != "custom-claude" || snap.Settings.NormalizationSelection().Model != "custom-synthesis" {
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
	form = blockSettingsForm(csrf(t, page), 1, store.doc.Defaults)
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
	d.Repositories["99"] = reviewsettings.Override{Name: "acme/retired", Instances: customReviewerBlock(map[string]reviewsettings.Reviewer{"claude": {Enabled: true, Selection: reviewsettings.Selection{Model: "retired-model", Reasoning: "low"}}})}
	d.Repositories["42"] = reviewsettings.Override{Name: "acme/widget", Instances: customReviewerBlock(map[string]reviewsettings.Reviewer{"grok": {Enabled: true, Selection: reviewsettings.Selection{Model: "repo-model", Reasoning: "high"}}})}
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
	form := url.Values{"reviewer_list_version": {"4"}, "csrf": {csrf(t, page)}, "revision": {"0"}, "remove_inaccessible": {"42"}}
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
	d.Repositories["99"] = reviewsettings.Override{Name: "acme/retired", Instances: customReviewerBlock(map[string]reviewsettings.Reviewer{"claude": {Enabled: true, Selection: reviewsettings.Selection{Model: "retired-model", Reasoning: "low"}}})}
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
	form := url.Values{"reviewer_list_version": {"4"}, "csrf": {csrf(t, page)}, "revision": {"0"}, "remove_inaccessible": {"99"}}
	if got := f.request("POST", "/settings", form, cookie); got.Code != 503 || store.saves != 0 {
		t.Fatal("incomplete list allowed orphan cleanup", got.Code, store.saves)
	}
}

// settingsTable is an in-memory DynamoDB table behind the production
// reviewsettings.DynamoStore, so a Save runs the real document validation.
type settingsTable struct {
	item map[string]dynamodbtypes.AttributeValue
	puts int
}

func (s *settingsTable) GetItem(context.Context, *dynamodb.GetItemInput, ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	return &dynamodb.GetItemOutput{Item: s.item}, nil
}
func (s *settingsTable) PutItem(_ context.Context, in *dynamodb.PutItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	s.puts++
	s.item = in.Item
	return &dynamodb.PutItemOutput{}, nil
}

// nearLimitDocument is a valid revision-1 settings document whose JSON is
// just under the settings storage limit, filled with stored overrides.
func nearLimitDocument(t *testing.T) reviewsettings.Document {
	t.Helper()
	const limit = reviewsettings.MaxDocumentBytes
	d := reviewsettings.Empty()
	d.Revision = 1
	size := func() int {
		raw, err := json.Marshal(d)
		if err != nil {
			t.Fatal(err)
		}
		return len(raw)
	}
	id := 1000
	add := func() {
		d.Repositories[strconv.Itoa(id)] = reviewsettings.Override{Name: "acme/" + strings.Repeat("x", 100)}
		id++
	}
	for size() < limit-20000 {
		for range 100 {
			add()
		}
	}
	for size() < limit-300 {
		add()
	}
	// One last override sized to land 20 bytes under the limit.
	d.Repositories["999"] = reviewsettings.Override{Name: "acme/x"}
	d.Repositories["999"] = reviewsettings.Override{Name: "acme/x" + strings.Repeat("x", limit-20-size())}
	if got := size(); got != limit-20 || d.Validate() != nil {
		t.Fatalf("document size %d, validation %v", got, d.Validate())
	}
	return d
}

func TestSettingsSaveOverStorageLimitIsARejectedClientOutcome(t *testing.T) {
	f := newFixture(t)
	d := nearLimitDocument(t)
	raw, _ := json.Marshal(d)
	table := &settingsTable{item: map[string]dynamodbtypes.AttributeValue{"pk": &dynamodbtypes.AttributeValueMemberS{Value: reviewsettings.Key}, "data": &dynamodbtypes.AttributeValueMemberS{Value: string(raw)}, "revision": &dynamodbtypes.AttributeValueMemberN{Value: "1"}}}
	f.h.Settings = reviewsettings.DynamoStore{API: table, Table: "settings"}
	f.h.Readiness = func(context.Context) (InstallationStatus, error) {
		return InstallationStatus{Repositories: []Repository{{ID: 42, Name: "acme/widget"}}, Total: 1}, nil
	}
	cookie := f.login(t)
	page := f.request("GET", "/settings?repository=42", nil, cookie)
	form := url.Values{"reviewer_list_version": {"4"}, "csrf": {csrf(t, page)}, "revision": {"1"}, "repository": {"42"}, "automatic_followups": {"3"}, "reviewers_inherit": {"on"}, "_normalization_inherit": {"on"}, "_combination_inherit": {"on"}}

	logs := captureLogs(t)
	w := f.request("POST", "/settings", form, cookie)
	body := html.UnescapeString(w.Body.String())
	if w.Code != 400 || !strings.Contains(body, fmt.Sprintf("%d KiB settings storage limit", reviewsettings.MaxDocumentBytes/1024)) || !strings.Contains(body, "Remove unused repository overrides") {
		t.Fatalf("status %d:\n%s", w.Code, body)
	}
	r := logs.find("management_request_rejected", "settings_too_large")
	assertFields(t, r, map[string]any{"level": "INFO", "response_status": 400, "repository_id": 42, "actor_id": 10, "detail": reviewsettings.ErrTooLarge.Error()})
	logs.none("management_operation_failed")
	if table.puts != 0 {
		t.Fatal("an oversized document was written")
	}
}

func TestSettingsSaveValidationFailureIsARejectedClientOutcome(t *testing.T) {
	f := newFixture(t)
	f.h.Settings = &settingsMemory{doc: reviewsettings.Empty(), err: failure.Wrap("automatic follow-ups must be a non-negative whole number", errors.Join(reviewsettings.ErrInvalid, errors.New("validation")))}
	f.h.Readiness = func(context.Context) (InstallationStatus, error) {
		return InstallationStatus{Repositories: []Repository{{ID: 42, Name: "acme/widget"}}, Total: 1}, nil
	}
	cookie := f.login(t)
	page := f.request("GET", "/settings?repository=42", nil, cookie)
	form := url.Values{"reviewer_list_version": {"4"}, "csrf": {csrf(t, page)}, "revision": {"0"}, "repository": {"42"}, "automatic_followups": {"3"}, "reviewers_inherit": {"on"}, "_normalization_inherit": {"on"}, "_combination_inherit": {"on"}}

	logs := captureLogs(t)
	w := f.request("POST", "/settings", form, cookie)
	if w.Code != 400 || !strings.Contains(html.UnescapeString(w.Body.String()), "Settings were not saved: automatic follow-ups must be a non-negative whole number. Check the values below and save again.") {
		t.Fatalf("status %d:\n%s", w.Code, w.Body.String())
	}
	assertFields(t, logs.find("management_request_rejected", "settings_invalid"), map[string]any{"level": "INFO", "response_status": 400, "repository_id": 42, "field": "document", "detail": reviewsettings.ErrInvalid.Error()})
	logs.none("management_operation_failed")
}

// hasOption reports whether the select with id offers value.
func hasOption(page, id, value string) bool {
	start := strings.Index(page, `id="`+id+`"`)
	if start < 0 {
		return false
	}
	end := strings.Index(page[start:], "</select>")
	return end >= 0 && strings.Contains(page[start:start+end], `<option value="`+value+`"`)
}

// Requests the page cannot act on are refused with a logged reason, and the
// stored settings stay exactly as they were.
func TestSettingsRefusalsLeaveStoredSettingsUnchanged(t *testing.T) {
	unresolvable := reviewsettings.Empty()
	unresolvable.Repositories["42"] = reviewsettings.Override{Name: "acme/widget", NormalizationFields: &reviewsettings.AgentSelectionOverride{Agent: stringRef("claude")}}
	withOverride := reviewsettings.Empty()
	withOverride.Repositories["42"] = reviewsettings.Override{Name: "acme/widget", Instances: customReviewerBlock(map[string]reviewsettings.Reviewer{"codex": {Enabled: false, Selection: reviewsettings.Selection{Model: "repo-model", Reasoning: "high"}}})}
	invalidSave := failure.Wrap("automatic follow-ups must be a non-negative whole number", errors.Join(reviewsettings.ErrInvalid, errors.New("validation")))
	for _, tc := range []struct {
		name         string
		doc          reviewsettings.Document
		unconfigured bool
		loadErr      error
		saveErr      error
		method, path string
		// edit changes the default repository 42 form, which inherits every block.
		edit       func(url.Values)
		status     int
		message    string
		logMessage string
		reason     string
		level      string
		fields     map[string]any
	}{
		{name: "duplicate field", edit: func(f url.Values) { f.Add("revision", "0") },
			status: 400, message: "Settings form contains duplicate fields.", logMessage: "management_request_rejected", reason: "form_invalid", level: "DEBUG"},
		{name: "unversioned form", edit: func(f url.Values) { f.Del("reviewer_list_version") },
			status: 409, message: "Submit the settings form from this page.", logMessage: "management_request_rejected", reason: "settings_form_outdated", level: "INFO"},
		{name: "older form version", edit: func(f url.Values) { f.Set("reviewer_list_version", "3") },
			status: 409, message: "Submit the settings form from this page.", logMessage: "management_request_rejected", reason: "settings_form_outdated", level: "INFO"},
		{name: "remove all flag not a checkbox", doc: withOverride, edit: func(f url.Values) { f.Set("remove_all", "yes") },
			status: 400, message: "Invalid settings action.", logMessage: "management_request_rejected", reason: "form_invalid", level: "DEBUG"},
		{name: "reset list flag not a checkbox", doc: withOverride, edit: func(f url.Values) { f.Del("reviewers_inherit"); f.Set("reset_list", "1") },
			status: 400, message: "Invalid settings action.", logMessage: "management_request_rejected", reason: "form_invalid", level: "DEBUG"},
		{name: "remove all without repository", doc: withOverride, edit: func(f url.Values) { f.Del("repository"); f.Set("remove_all", "on") },
			status: 400, message: "Select a repository before removing its overrides.", logMessage: "management_request_rejected", reason: "repository_required", level: "INFO"},
		{name: "settings storage unconfigured", unconfigured: true, method: "GET", path: "/settings",
			status: 503, message: "Review settings are not configured for this installation.", logMessage: "management_operation_failed", reason: "settings_unconfigured", level: "ERROR"},
		{name: "settings load failure", loadErr: errors.New("raw settings storage failure"), method: "GET", path: "/settings",
			status: 503, message: "The operation could not be completed.", logMessage: "management_operation_failed", reason: "settings_load", level: "ERROR"},
		{name: "edit of an unresolvable repository", doc: unresolvable, edit: func(url.Values) {},
			status: 503, message: "The operation could not be completed.", logMessage: "management_operation_failed", reason: "settings_resolve", level: "ERROR", fields: map[string]any{"repository_id": 42}},
		{name: "edit from a stale revision", edit: func(f url.Values) {
			f.Set("revision", "9")
			f.Set("automatic_followups", "1")
			f.Del("followups_inherit")
		},
			status: 409, message: reviewsettings.ErrConflict.Error(), logMessage: "management_request_rejected", reason: "settings_revision_conflict", level: "INFO", fields: map[string]any{"repository_id": 42, "detail": reviewsettings.ErrConflict.Error()}},
		{name: "concurrent save conflict", saveErr: reviewsettings.ErrConflict, edit: func(f url.Values) { f.Set("automatic_followups", "1"); f.Del("followups_inherit") },
			status: 409, message: reviewsettings.ErrConflict.Error(), logMessage: "management_request_rejected", reason: "settings_revision_conflict", level: "INFO", fields: map[string]any{"repository_id": 42}},
		{name: "removal refused by validation", doc: withOverride, saveErr: invalidSave, edit: func(f url.Values) { f.Set("remove_all", "on") },
			status: 400, message: "Repository overrides were not removed: automatic follow-ups must be a non-negative whole number. No settings were changed. Fix this error in the identified saved scope.",
			logMessage: "management_request_rejected", reason: "settings_invalid", level: "INFO", fields: map[string]any{"repository_id": "42", "field": "document", "detail": reviewsettings.ErrInvalid.Error()}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			doc := tc.doc
			if doc.Repositories == nil {
				doc = reviewsettings.Empty()
			}
			store := &settingsMemory{doc: doc}
			f.h.Settings = store
			f.h.Readiness = func(context.Context) (InstallationStatus, error) {
				return InstallationStatus{Total: 1, Repositories: []Repository{{ID: 42, Name: "acme/widget"}}}, nil
			}
			cookie := f.login(t)
			form := blockSettingsForm(csrf(t, f.request("GET", "/settings", nil, cookie)), 0, doc.Defaults)
			before, _ := json.Marshal(store.doc)
			store.err, store.loadErr = tc.saveErr, tc.loadErr
			if tc.unconfigured {
				f.h.Settings = nil
			}
			method, path := "POST", "/settings"
			if tc.method != "" {
				method, path, form = tc.method, tc.path, nil
			} else {
				tc.edit(form)
			}

			logs := captureLogs(t)
			w := f.request(method, path, form, cookie)
			body := html.UnescapeString(w.Body.String())
			if w.Code != tc.status || !strings.Contains(body, tc.message) {
				t.Fatalf("status %d, want %d with %q:\n%s", w.Code, tc.status, tc.message, body)
			}
			assertFields(t, logs.find(tc.logMessage, tc.reason), map[string]any{"level": tc.level, "response_status": tc.status})
			assertFields(t, logs.find(tc.logMessage, tc.reason), tc.fields)
			logs.excludes("raw settings storage failure")
			if strings.Contains(body, "raw settings storage failure") {
				t.Fatal("page shows raw storage text")
			}
			// Only a refusal reported by storage itself attempts a Save.
			wantAttempts := 0
			if tc.saveErr != nil {
				wantAttempts = 1
			}
			after, _ := json.Marshal(store.doc)
			if store.attempts != wantAttempts || store.saves != 0 || string(after) != string(before) {
				t.Fatalf("refused request changed stored settings: attempts=%d saves=%d\n%s", store.attempts, store.saves, after)
			}
		})
	}
}

// Malformed blocks of the current settings form are re-rendered with their
// error and never saved.
func TestSettingsMalformedBlocksAreNotSaved(t *testing.T) {
	addReviewer := func(f url.Values, id, provider string) {
		f.Add("reviewer_order", id)
		f.Set(id+"_provider", provider)
		f.Set(id+"_label", "Extra")
		f.Set(id+"_model", "gpt-5.6-luna")
		f.Set(id+"_reasoning", "low")
	}
	for _, tc := range []struct {
		name    string
		edit    func(url.Values)
		message string
		field   string
	}{
		{name: "inheritance outside a block", edit: func(f url.Values) { f.Set("codex_inherit", "on") }, message: "Choose inheritance for a complete settings block.", field: "document"},
		{name: "checkbox with another value", edit: func(f url.Values) { f.Set("codex_enabled", "yes") }, message: "Settings form contains an invalid checkbox value.", field: "document"},
		{name: "reset of an unknown block", edit: func(f url.Values) { f.Set("reset_field", "reviewers") }, message: "Invalid settings block reset.", field: "document"},
		{name: "duplicate reviewer ID", edit: func(f url.Values) { f.Add("reviewer_order", "codex") }, message: "reviewer IDs must be unique lowercase identifiers", field: "document"},
		{name: "invalid reviewer ID", edit: func(f url.Values) { addReviewer(f, "Bad ID", "codex") }, message: "reviewer IDs must be unique lowercase identifiers", field: "document"},
		{name: "unknown provider", edit: func(f url.Values) { addReviewer(f, "extra", "unknown") }, message: "Reviewer provider does not match its saved identity or is unknown.", field: "document"},
		{name: "saved reviewer changes provider", edit: func(f url.Values) { f.Set("grok_provider", "codex") }, message: "Reviewer provider does not match its saved identity or is unknown.", field: "document"},
		{name: "Claude without review intensity", edit: func(f url.Values) { f.Del("claude_review_intensity") }, message: "Choose low, medium, or high review intensity.", field: "review_intensity"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			store := &settingsMemory{doc: reviewsettings.Empty()}
			f.h.Settings = store
			f.h.Readiness = func(context.Context) (InstallationStatus, error) { return InstallationStatus{}, nil }
			cookie := f.login(t)
			form := defaultSettingsForm(csrf(t, f.request("GET", "/settings", nil, cookie)), 0, store.doc.Defaults)
			tc.edit(form)

			logs := captureLogs(t)
			w := f.request("POST", "/settings", form, cookie)
			if w.Code != 400 || !strings.Contains(html.UnescapeString(w.Body.String()), tc.message) || store.saves != 0 {
				t.Fatalf("status %d saves %d, want 400 with %q:\n%s", w.Code, store.saves, tc.message, w.Body.String())
			}
			assertFields(t, logs.find("management_request_rejected", "settings_invalid"), map[string]any{"level": "INFO", "response_status": 400, "repository_id": 0, "field": tc.field})
		})
	}
}

// Refreshed providers offer their discovered models, retained while the
// catalog is unreadable; unrefreshed providers keep the packaged choices.
func TestSettingsModelChoicesFollowTheCatalog(t *testing.T) {
	packaged := reviewerOptionCatalog["codex"].Models[0]
	for _, tc := range []struct {
		name, provider  string
		images          error
		offered, absent []string
	}{
		{name: "refreshed catalog", offered: []string{"codex-discovered", "gpt-5.6-luna"}, absent: []string{packaged}},
		{name: "unreadable images", images: &smithy.GenericAPIError{Code: "ImagesUnavailable", Message: "private catalog dependency text"}, offered: []string{"codex-discovered", "gpt-5.6-luna"}, absent: []string{packaged}},
		{name: "unreadable provider", provider: "grok", offered: []string{"codex-discovered", "gpt-5.6-luna"}, absent: []string{packaged}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.h.Settings = &settingsMemory{doc: reviewsettings.Empty()}
			f.h.Readiness = func(context.Context) (InstallationStatus, error) { return InstallationStatus{}, nil }
			rows := map[string]modelcatalog.Catalog{"codex": {Updated: 1, Choices: modelcatalog.Choices{Models: []string{"codex-discovered"}, Efforts: []string{"low"}}}}
			f.h.Catalog = &ModelCatalog{Store: catalogWithUnreadableProvider{&catalogMemory{rows: rows}, tc.provider}, Now: func() time.Time { return f.now }, Images: func(context.Context) (map[string]string, error) {
				return map[string]string{}, tc.images
			}}
			cookie := f.login(t)

			logs := captureLogs(t)
			w := f.invoke(t, "GET", "/settings", nil, cookie)
			body := w.Body
			if w.StatusCode != 200 || !hasOption(body, "claude_model", "opus") {
				t.Fatalf("status %d or packaged Claude choices missing:\n%s", w.StatusCode, body)
			}
			for _, model := range tc.offered {
				if !hasOption(body, "codex_model", model) {
					t.Fatalf("codex model %q not offered", model)
				}
			}
			for _, model := range tc.absent {
				if hasOption(body, "codex_model", model) {
					t.Fatalf("codex model %q offered", model)
				}
			}
			switch {
			case tc.images != nil:
				record := logs.find("model_catalog_request_failed", "")
				assertFields(t, record, correlated())
				assertFields(t, record, map[string]any{"level": "WARN", "reason": "catalog_unavailable", "actor_id": 10, "error_code": "ImagesUnavailable"})
				if _, ok := record["provider"]; ok {
					t.Fatalf("deployment-wide failure named a provider: %v", record)
				}
				if got := fmt.Sprint(record["error_types"]); got != "[*smithy.GenericAPIError]" {
					t.Fatalf("images cause = %s", got)
				}
				if !strings.Contains(body, "Deployment model metadata could not be read. Previous choices are retained; retry shortly.") {
					t.Fatal("settings lost the deployment failure message")
				}
			case tc.provider != "":
				record := logs.find("model_catalog_request_failed", "")
				assertFields(t, record, correlated())
				assertFields(t, record, map[string]any{"level": "ERROR", "reason": "catalog_unavailable", "actor_id": 10, "provider": tc.provider, "error_code": "CatalogReadFailed"})
				if got := fmt.Sprint(record["error_types"]); got != "[*smithy.GenericAPIError]" {
					t.Fatalf("provider cause = %s", got)
				}
				if !strings.Contains(body, "Model choices could not be read or refreshed. Retry shortly.") {
					t.Fatal("settings lost the provider failure message")
				}
			default:
				logs.none("model_catalog_request_failed")
			}
			logs.none("model_catalog_settings_unavailable")
			logs.excludes("private catalog dependency text")
		})
	}
}

type catalogWithUnreadableProvider struct {
	*catalogMemory
	unreadable string
}

func (c catalogWithUnreadableProvider) Load(ctx context.Context, provider string) (modelcatalog.Catalog, error) {
	if provider == c.unreadable {
		return modelcatalog.Catalog{}, &smithy.GenericAPIError{Code: "CatalogReadFailed", Message: "private catalog dependency text"}
	}
	return c.catalogMemory.Load(ctx, provider)
}
