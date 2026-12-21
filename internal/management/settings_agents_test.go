package management

import (
	"context"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

func TestStageProviderSwitchRequiresExplicitCatalogModelChoiceThroughHTTP(t *testing.T) {
	for _, scope := range []string{"installation", "repository"} {
		for _, stage := range []string{"_normalization", "_combination"} {
			for _, tc := range []struct {
				name, previousAgent, previousModel, nextAgent, choice, custom string
				want                                                          int
			}{
				{"carried catalog model", "codex", "gpt-5.6-luna", "claude", "gpt-5.6-luna", "", 400},
				{"new catalog choice", "codex", "gpt-5.6-luna", "claude", "sonnet", "", 303},
				{"deliberate custom catalog ID", "codex", "gpt-5.6-luna", "claude", customChoice, "gpt-5.6-luna", 303},
				{"saved custom ID", "codex", "private-model", "claude", "private-model", "", 303},
				{"custom ID with catalog family name", "codex", "gpt-private", "claude", "gpt-private", "", 303},
				{"saved ID in new catalog", "codex", "sonnet", "claude", "sonnet", "", 303},
				{"unchanged saved tuple", "claude", "gpt-5.6-luna", "claude", "gpt-5.6-luna", "", 303},
				{"previous repository provider", "claude", "opus", "codex", "opus", "", 400},
			} {
				t.Run(scope+"/"+stage+"/"+tc.name, func(t *testing.T) {
					f := newFixture(t)
					store := &settingsMemory{doc: reviewsettings.Empty()}
					previous := reviewsettings.AgentSelection{Agent: tc.previousAgent, Selection: reviewsettings.Selection{Model: tc.previousModel, Reasoning: "low"}}
					if scope == "installation" {
						if stage == "_normalization" {
							store.doc.Defaults.Normalize = &previous
						} else {
							store.doc.Defaults.Consolidate = &previous
						}
					} else {
						fields := &reviewsettings.AgentSelectionOverride{Agent: &previous.Agent, Model: &previous.Model, Reasoning: &previous.Reasoning}
						override := reviewsettings.Override{Name: "acme/widget"}
						if stage == "_normalization" {
							override.NormalizeFields = fields
						} else {
							override.ConsolidateFields = fields
						}
						store.doc.Repositories["42"] = override
					}
					f.h.Settings = store
					f.h.Readiness = func(context.Context) (InstallationStatus, error) {
						return InstallationStatus{Repositories: []Repository{{ID: 42, Name: "acme/widget"}}}, nil
					}
					cookie := f.login(t)
					path := "/settings"
					id := int64(42)
					if scope == "repository" {
						path += "?repository=42"
					}
					before, err := store.doc.Resolve(id)
					if err != nil {
						t.Fatal(err)
					}
					page := f.request("GET", path, nil, cookie)
					if !hasSelectedOption(page.Body.String(), stage+"_model", tc.previousModel) {
						t.Fatal("initial render changed the saved model")
					}
					form := blockSettingsForm(csrf(t, page), 0, before.Settings)
					if scope == "installation" {
						form.Del("repository")
						for _, block := range []string{"reviewers", "followups", "_normalization", "_combination"} {
							form.Del(block + "_inherit")
						}
					}
					form.Del(stage + "_inherit")
					form.Set(stage+"_agent", tc.nextAgent)
					form.Set(stage+"_model", tc.choice)
					form.Set(stage+"_model_custom", tc.custom)
					response := f.request("POST", "/settings", form, cookie)
					if response.Code != tc.want {
						t.Fatalf("response=%d want=%d: %s", response.Code, tc.want, response.Body.String())
					}
					after, err := store.doc.Resolve(id)
					if err != nil {
						t.Fatal(err)
					}
					if tc.want == 400 {
						if store.doc.Revision != 0 || !reflect.DeepEqual(before.Settings, after.Settings) {
							t.Fatal("rejected provider switch changed saved settings")
						}
						if !hasSelectedOption(response.Body.String(), stage+"_model", "") || !hasSelectedOption(response.Body.String(), stage+"_agent", tc.nextAgent) || !strings.Contains(response.Body.String(), "Choose a model for the selected agent") {
							t.Fatal("rejected switch did not retain agent and require a fresh model choice")
						}
						return
					}
					wantModel := tc.choice
					if wantModel == customChoice {
						wantModel = tc.custom
					}
					selected, sibling, oldSibling := after.Settings.NormalizeSelection(), after.Settings.ConsolidateSelection(), before.Settings.ConsolidateSelection()
					if stage == "_combination" {
						selected, sibling, oldSibling = after.Settings.ConsolidateSelection(), after.Settings.NormalizeSelection(), before.Settings.NormalizeSelection()
					}
					if selected.Agent != tc.nextAgent || selected.Model != wantModel || selected.Reasoning != "low" || sibling != oldSibling || !reflect.DeepEqual(after.Settings.ReviewerInstances(), before.Settings.ReviewerInstances()) || after.Settings.FollowupLimit() != before.Settings.FollowupLimit() {
						t.Fatalf("selection or sibling blocks changed unexpectedly: %+v", after.Settings)
					}
				})
			}
		}
	}
}

func TestOverrideRemovalWithIndependentStageSettings(t *testing.T) {
	for _, accessible := range []bool{true, false} {
		t.Run(map[bool]string{true: "accessible", false: "inaccessible"}[accessible], func(t *testing.T) {
			f := newFixture(t)
			doc := reviewsettings.Empty()
			doc.Defaults.Normalize = &reviewsettings.AgentSelection{Agent: "claude", Selection: reviewsettings.Selection{Model: "sonnet", Reasoning: "high"}}
			agent, model, reasoning := "codex", "repository-model", "high"
			doc.Repositories["42"] = reviewsettings.Override{Name: "acme/widget", ConsolidateFields: &reviewsettings.AgentSelectionOverride{Agent: &agent, Model: &model, Reasoning: &reasoning}}
			if err := doc.Validate(); err != nil {
				t.Fatal(err)
			}
			store := &settingsMemory{doc: doc}
			f.h.Settings = store
			f.h.Readiness = func(context.Context) (InstallationStatus, error) {
				status := InstallationStatus{}
				if accessible {
					status.Repositories = []Repository{{ID: 42, Name: "acme/widget"}}
				}
				return status, nil
			}
			cookie := f.login(t)
			path := "/settings"
			if accessible {
				path += "?repository=42"
			}
			page := f.request("GET", path, nil, cookie)
			form := url.Values{"reviewer_list_version": {"4"}, "csrf": {csrf(t, page)}, "revision": {"0"}}
			if accessible {
				form.Set("repository", "42")
				form.Set("remove_all", "on")
			} else {
				form.Set("remove_inaccessible", "42")
			}
			response := f.request("POST", "/settings", form, cookie)
			if response.Code != 303 {
				t.Fatalf("removal rejected: %d %s", response.Code, response.Body.String())
			}
			if _, exists := store.doc.Repositories["42"]; exists || store.doc.Revision != 1 {
				t.Fatalf("override was not removed: %+v", store.doc)
			}
			if store.doc.Defaults.NormalizeSelection().Agent != "claude" {
				t.Fatal("removal changed installation stage defaults")
			}
		})
	}
}

func TestAntigravityStageHTTPRejectsIgnoredEffortAndDerivesVariantTier(t *testing.T) {
	for _, tc := range []struct {
		model, reasoning, wantEffort string
		want                         int
	}{
		{"claude-opus-5-5", "high", "", 400},
		{"claude-opus-5-5-high", "low", "", 400},
		{"claude-opus-5-5-high", "high", "high", 303},
		{"claude-opus-5-5-high", "", "high", 303},
		{"gemini-4-hydrogen-xhigh", "", "xhigh", 303},
	} {
		t.Run(tc.model+"/"+tc.reasoning, func(t *testing.T) {
			f := newFixture(t)
			store := &settingsMemory{doc: reviewsettings.Empty()}
			f.h.Settings = store
			f.h.Readiness = func(context.Context) (InstallationStatus, error) {
				return InstallationStatus{Repositories: []Repository{{ID: 42, Name: "acme/widget"}}}, nil
			}
			cookie := f.login(t)
			page := f.request("GET", "/settings?repository=42", nil, cookie)
			form := blockSettingsForm(csrf(t, page), 0, store.doc.Defaults)
			form.Set("reviewer_list_version", "4")
			form.Del("_normalization_inherit")
			form.Del("_normalization_reasoning")
			form.Set("_normalization_agent", "antigravity")
			form.Set("_normalization_model", tc.model)
			if tc.reasoning != "" {
				form.Set("_normalization_reasoning", tc.reasoning)
			}

			response := f.request("POST", "/settings", form, cookie)
			if response.Code != tc.want {
				t.Fatalf("stage settings response=%d, want=%d: %s", response.Code, tc.want, response.Body.String())
			}
			if tc.want == 400 {
				if store.doc.Revision != 0 {
					t.Fatal("unsupported effort selection changed saved settings")
				}
				return
			}
			resolved, err := store.doc.Resolve(42)
			if err != nil {
				t.Fatal(err)
			}
			selected := resolved.Settings.NormalizeSelection()
			if selected.Agent != "antigravity" || selected.Model != tc.model || selected.Reasoning != tc.wantEffort || resolved.Settings.ConsolidateSelection().Agent != "codex" {
				t.Fatalf("saved variant changed or affected Consolidate: %+v", resolved.Settings)
			}
		})
	}
}

func TestSeparateStageSettingsSaveAndReloadThroughHTTP(t *testing.T) {
	f := newFixture(t)
	store := &settingsMemory{doc: reviewsettings.Empty()}
	items := store.doc.Defaults.ReviewerInstances()
	items[0].ID, items[1].ID = "normalization", "combination"
	store.doc.Defaults.Instances = items
	f.h.Settings = store
	f.h.Readiness = func(context.Context) (InstallationStatus, error) {
		return InstallationStatus{Repositories: []Repository{{ID: 42, Name: "acme/widget"}}}, nil
	}
	cookie := f.login(t)
	page := f.request("GET", "/settings", nil, cookie)
	form := url.Values{"csrf": {csrf(t, page)}, "revision": {"0"}, "reviewer_list_version": {"4"}, "automatic_followups": {"2"}, "_normalization_agent": {"claude"}, "_normalization_model": {"claude-haiku-5-5"}, "_normalization_reasoning": {"medium"}, "_combination_agent": {"codex"}, "_combination_model": {"gpt-6-luna"}, "_combination_reasoning": {"high"}}
	for _, item := range store.doc.Defaults.ReviewerInstances() {
		form.Add("reviewer_order", item.ID)
		form.Set(item.ID+"_provider", item.Provider)
		form.Set(item.ID+"_label", item.Label)
		form.Set(item.ID+"_model", item.Model)
		form.Set(item.ID+"_reasoning", item.Reasoning)
		if item.Enabled {
			form.Set(item.ID+"_enabled", "on")
		}
		if item.Provider == "claude" {
			form.Set(item.ID+"_review_intensity", item.EffectiveReviewIntensity())
		}
	}
	response := f.request("POST", "/settings", form, cookie)
	if response.Code != 303 {
		t.Fatalf("separate settings not saved: %d %s", response.Code, response.Body.String())
	}
	n, c := store.doc.Defaults.NormalizeSelection(), store.doc.Defaults.ConsolidateSelection()
	if n.Agent != "claude" || n.Model != "claude-haiku-5-5" || n.Reasoning != "medium" || c.Agent != "codex" || c.Model != "gpt-6-luna" || c.Reasoning != "high" {
		t.Fatalf("saved selections differ: %+v %+v", n, c)
	}
	page = f.request("GET", "/settings", nil, cookie)
	for id, value := range map[string]string{"_normalization_agent": "claude", "_normalization_model": "claude-haiku-5-5", "_normalization_reasoning": "medium", "_combination_agent": "codex", "_combination_model": "gpt-6-luna", "_combination_reasoning": "high"} {
		if !hasSelectedOption(page.Body.String(), id, value) {
			t.Fatalf("saved stage control missing: %s=%s", id, value)
		}
	}
	if strings.Contains(page.Body.String(), `id="_normalization_review_intensity"`) || strings.Contains(page.Body.String(), `id="_combination_review_intensity"`) {
		t.Fatal("native /review intensity leaked into controlled stages")
	}
	page = f.request("GET", "/settings?repository=42", nil, cookie)
	form = blockSettingsForm(csrf(t, page), store.doc.Revision, store.doc.Defaults)
	form.Set("reviewer_list_version", "4")
	form.Del("_combination_inherit")
	form.Set("_combination_agent", c.Agent)
	form.Set("_combination_model", c.Model)
	form.Set("_combination_reasoning", "xhigh")
	response = f.request("POST", "/settings", form, cookie)
	if response.Code != 303 {
		t.Fatalf("stage reasoning override not saved: %d %s", response.Code, response.Body.String())
	}
	snapshot, err := store.doc.Resolve(42)
	if err != nil || snapshot.Settings.NormalizeSelection() != n || snapshot.Settings.ConsolidateSelection().Reasoning != "xhigh" || store.doc.Defaults.ConsolidateSelection() != c {
		t.Fatalf("stage override changed the wrong scope: %+v %v", snapshot, err)
	}

}
