package management

import (
	"context"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

func TestAntigravityStageHTTPRejectsIgnoredEffortAndDerivesVariantTier(t *testing.T) {
	for _, tc := range []struct {
		model, reasoning string
		want             int
	}{
		{"claude-opus-5-5", "high", 400},
		{"claude-opus-5-5-high", "low", 400},
		{"claude-opus-5-5-high", "high", 303},
		{"claude-opus-5-5-high", "", 303},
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
			form := inheritedRepositoryForm(csrf(t, page), 0, store.doc.Defaults)
			form.Set("reviewer_list_version", "3")
			form.Set("_normalization_agent", "antigravity")
			form.Set("_normalization_model", tc.model)
			if tc.reasoning != "" {
				form.Set("_normalization_reasoning", tc.reasoning)
			}
			for _, field := range []string{"agent", "model", "reasoning"} {
				form.Set("_combination_"+field+"_inherit", "on")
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
			selected := resolved.Settings.NormalizationSelection()
			if selected.Agent != "antigravity" || selected.Model != tc.model || selected.Reasoning != "high" || resolved.Settings.CombinationSelection().Agent != "codex" {
				t.Fatalf("saved variant changed or affected combination: %+v", resolved.Settings)
			}
		})
	}
}

func TestSeparateStageSettingsSaveAndReloadThroughHTTP(t *testing.T) {
	f := newFixture(t)
	store := &settingsMemory{doc: reviewsettings.Empty()}
	items := store.doc.Defaults.ReviewerInstances()
	items[0].ID, items[1].ID = "normalization", "combination"
	store.doc.Defaults.Instances, store.doc.Defaults.Reviewers = items, nil
	f.h.Settings = store
	f.h.Readiness = func(context.Context) (InstallationStatus, error) {
		return InstallationStatus{Repositories: []Repository{{ID: 42, Name: "acme/widget"}}}, nil
	}
	cookie := f.login(t)
	page := f.request("GET", "/settings", nil, cookie)
	form := url.Values{"csrf": {csrf(t, page)}, "revision": {"0"}, "reviewer_list_version": {"3"}, "automatic_followups": {"2"}, "_normalization_agent": {"claude"}, "_normalization_model": {"claude-haiku-5-5"}, "_normalization_reasoning": {"medium"}, "_combination_agent": {"codex"}, "_combination_model": {"gpt-6-luna"}, "_combination_reasoning": {"high"}}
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
	n, c := store.doc.Defaults.NormalizationSelection(), store.doc.Defaults.CombinationSelection()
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
	form = inheritedRepositoryForm(csrf(t, page), store.doc.Revision, store.doc.Defaults)
	form.Set("reviewer_list_version", "3")
	form.Del("synthesis_model_inherit")
	form.Del("synthesis_reasoning_inherit")
	for _, stage := range []string{"_normalization", "_combination"} {
		for _, field := range []string{"agent", "model", "reasoning"} {
			form.Set(stage+"_"+field+"_inherit", "on")
		}
	}
	form.Del("_combination_reasoning_inherit")
	form.Set("_combination_reasoning", "xhigh")
	response = f.request("POST", "/settings", form, cookie)
	if response.Code != 303 {
		t.Fatalf("stage reasoning override not saved: %d %s", response.Code, response.Body.String())
	}
	snapshot, err := store.doc.Resolve(42)
	if err != nil || snapshot.Settings.NormalizationSelection() != n || snapshot.Settings.CombinationSelection().Reasoning != "xhigh" || store.doc.Defaults.CombinationSelection() != c {
		t.Fatalf("stage override changed the wrong scope: %+v %v", snapshot, err)
	}
	// Stale shared forms must not report success while leaving separate choices untouched.
	form.Set("reviewer_list_version", "2")
	form.Set("revision", "2")
	if response = f.request("POST", "/settings", form, cookie); response.Code != 409 {
		t.Fatalf("stale shared form accepted after separate choices: %d", response.Code)
	}
}

func TestLegacySparseStageOverrideSurvivesIndependentUISave(t *testing.T) {
	f := newFixture(t)
	doc := reviewsettings.Empty()
	doc.Defaults.Normalization = &reviewsettings.AgentSelection{Agent: "claude", Selection: reviewsettings.Selection{Model: "haiku", Reasoning: "medium"}}
	doc.Defaults.Combination = &reviewsettings.AgentSelection{Agent: "codex", Selection: reviewsettings.Selection{Model: "new-luna", Reasoning: "high"}}
	xhigh := "xhigh"
	doc.Repositories["42"] = reviewsettings.Override{Name: "acme/widget", SynthesisFields: &reviewsettings.SelectionOverride{Reasoning: &xhigh}}
	before, err := doc.Resolve(42)
	if err != nil {
		t.Fatal(err)
	}
	store := &settingsMemory{doc: doc}
	f.h.Settings = store
	f.h.Readiness = func(context.Context) (InstallationStatus, error) {
		return InstallationStatus{Repositories: []Repository{{ID: 42, Name: "acme/widget"}}}, nil
	}
	cookie := f.login(t)
	page := f.request("GET", "/settings?repository=42", nil, cookie)
	for _, id := range []string{"_normalization", "_combination"} {
		control := regexp.MustCompile(`<input[^>]*name="` + id + `_model_inherit"[^>]*>`).FindString(page.Body.String())
		if control == "" || strings.Contains(control, "checked") || !hasSelectedOption(page.Body.String(), id+"_model", doc.Defaults.Synthesis.Model) {
			t.Fatal("legacy model not shown as an explicit preserved selection")
		}
	}
	form := inheritedRepositoryForm(csrf(t, page), doc.Revision, doc.Defaults)
	form.Set("reviewer_list_version", "3")
	form.Del("synthesis_model_inherit")
	form.Del("synthesis_reasoning_inherit")
	for _, id := range []string{"_normalization", "_combination"} {
		form.Set(id+"_agent", "codex")
		form.Set(id+"_model", doc.Defaults.Synthesis.Model)
		form.Set(id+"_reasoning", xhigh)
	}
	if result := f.request("POST", "/settings", form, cookie); result.Code != 303 {
		t.Fatalf("legacy conversion not saved: %d %s", result.Code, result.Body.String())
	}
	after, err := store.doc.Resolve(42)
	if err != nil || before.Settings.NormalizationSelection() != after.Settings.NormalizationSelection() || before.Settings.CombinationSelection() != after.Settings.CombinationSelection() {
		t.Fatalf("UI save changed historical stages: before=%+v after=%+v error=%v", before.Settings, after.Settings, err)
	}
}
