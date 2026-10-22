package management

import (
	"context"
	"errors"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

// Current form submits complete values for custom blocks. Inherited values are
// display-only and the HTTP boundary always obtains them from the installation.
func blockSettingsForm(token string, revision int64, defaults reviewsettings.Settings) url.Values {
	f := url.Values{"csrf": {token}, "revision": {strconv.FormatInt(revision, 10)}, "repository": {"42"}, "reviewer_list_version": {"4"}, "reviewers_inherit": {"on"}, "followups_inherit": {"on"}, "_normalization_inherit": {"on"}, "_combination_inherit": {"on"}, "automatic_followups": {strconv.Itoa(defaults.FollowupLimit())}}
	for _, item := range defaults.ReviewerInstances() {
		f.Add("reviewer_order", item.ID)
		f.Set(item.ID+"_provider", item.Provider)
		f.Set(item.ID+"_label", item.Label)
		f.Set(item.ID+"_model", item.Model)
		f.Set(item.ID+"_reasoning", item.Reasoning)
		if item.Enabled {
			f.Set(item.ID+"_enabled", "on")
		}
		if item.Provider == "claude" {
			f.Set(item.ID+"_review_intensity", item.EffectiveReviewIntensity())
		}
	}
	for id, selection := range map[string]reviewsettings.AgentSelection{"_normalization": defaults.NormalizationSelection(), "_combination": defaults.CombinationSelection()} {
		f.Set(id+"_agent", selection.Agent)
		f.Set(id+"_model", selection.Model)
		f.Set(id+"_reasoning", selection.Reasoning)
	}
	return f
}

func assertRemovalFailureGuidance(t *testing.T, body, reloadURL string) {
	t.Helper()
	if !strings.Contains(body, `href="`+reloadURL+`">Reload saved settings</a> to load the current revision before retrying`) || strings.Contains(body, "Your entries are still shown below") || strings.Contains(body, "to discard them") || strings.Contains(body, "save these again") || strings.Contains(body, "not the ones shown below") || strings.Contains(body, `data-unsaved="true"`) {
		t.Fatal("removal error uses editor guidance", body)
	}
}

func TestRemovalFailuresUseReloadGuidance(t *testing.T) {
	for _, inaccessible := range []bool{false, true} {
		for _, saveErr := range []error{reviewsettings.ErrConflict, errors.New("fixture storage failure"), reviewsettings.ErrTooLarge} {
			t.Run(strconv.FormatBool(inaccessible)+"/"+saveErr.Error(), func(t *testing.T) {
				f := newFixture(t)
				d := reviewsettings.Empty()
				d.Repositories["42"] = reviewsettings.Override{Name: "acme/widget", Instances: customReviewerBlock(map[string]reviewsettings.Reviewer{"codex": d.Defaults.Instances[0].Reviewer})}
				f.h.Settings = &settingsMemory{doc: d, err: saveErr}
				f.h.Readiness = func(context.Context) (InstallationStatus, error) {
					if inaccessible {
						return InstallationStatus{}, nil
					}
					return InstallationStatus{Repositories: []Repository{{ID: 42, Name: "acme/widget"}}}, nil
				}
				settingsURL := "/settings?repository=42"
				if inaccessible {
					settingsURL = "/settings"
				}
				cookie := f.login(t)
				page := f.request("GET", settingsURL, nil, cookie)
				form := removalForm(csrf(t, page), inaccessible)
				w := f.request("POST", "/settings", form, cookie)
				want := 503
				if errors.Is(saveErr, reviewsettings.ErrConflict) {
					want = 409
				} else if errors.Is(saveErr, reviewsettings.ErrTooLarge) {
					want = 400
				}
				if w.Code != want {
					t.Fatal("removal returned wrong outcome", w.Code, w.Body.String())
				}
				assertRemovalFailureGuidance(t, w.Body.String(), settingsURL)
			})
		}
	}
}

func removalForm(token string, inaccessible bool) url.Values {
	form := url.Values{"reviewer_list_version": {"4"}, "csrf": {token}, "revision": {"0"}}
	if inaccessible {
		form.Set("remove_inaccessible", "42")
	} else {
		form.Set("repository", "42")
		form.Set("remove_all", "on")
	}
	return form
}

func TestRepositoryHTTPBlocksCustomizeAndResetIndependently(t *testing.T) {
	for _, block := range []string{"reviewers", "_normalization", "_combination", "followups"} {
		t.Run(block, func(t *testing.T) {
			f := newFixture(t)
			store := reviewsettings.DynamoStore{API: &settingsTable{}, Table: "settings"}
			f.h.Settings = store
			f.h.Readiness = func(context.Context) (InstallationStatus, error) {
				return InstallationStatus{Repositories: []Repository{{ID: 42, Name: "acme/widget"}}}, nil
			}
			cookie := f.login(t)
			page := f.request("GET", "/settings?repository=42", nil, cookie)
			token := csrf(t, page)
			form := blockSettingsForm(token, 0, reviewsettings.Defaults())
			form.Set("codex_model", "forged-model")
			form.Set("_normalization_agent", "unknown")
			if w := f.request("POST", "/settings", form, cookie); w.Code != 303 {
				t.Fatal("inherited posted fields must be ignored", w.Code, w.Body.String())
			}
			d, err := store.Load(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if len(d.Repositories) != 0 {
				t.Fatal("inherited save pinned blocks")
			}
			form = blockSettingsForm(token, 1, d.Defaults)
			form.Del(block + "_inherit")
			switch block {
			case "reviewers":
				form.Set("codex_label", "Private Codex")
				form.Set("codex_model", "private-model")
				form.Set("codex_reasoning", "xhigh")
				form.Del("codex_enabled")
				form.Set("claude_review_intensity", "low")
			case "followups":
				form.Set("automatic_followups", "0")
			default:
				form.Set(block+"_agent", "grok")
				form.Set(block+"_model", "private-stage-model")
				form.Set(block+"_reasoning", "private-effort")
			}
			if w := f.request("POST", "/settings", form, cookie); w.Code != 303 {
				t.Fatal(w.Code, w.Body.String())
			}
			d, err = store.Load(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			before, err := d.Resolve(42)
			if err != nil {
				t.Fatal(err)
			}
			o := d.Repositories["42"]
			if o.ReviewersCustomized() != (block == "reviewers") || (o.NormalizationFields != nil) != (block == "_normalization") || (o.CombinationFields != nil) != (block == "_combination") || (o.AutomaticFollowups != nil) != (block == "followups") {
				t.Fatal("customizing one block changed another", o)
			}
			// Change every installation block, replacing all reviewer identities.
			defaults := blockSettingsForm(token, 2, d.Defaults)
			defaults.Del("repository")
			for key := range defaults {
				if strings.HasSuffix(key, "_inherit") {
					defaults.Del(key)
				}
			}
			defaults["reviewer_order"] = []string{"replacement"}
			defaults.Set("replacement_provider", "claude")
			defaults.Set("replacement_label", "New installation reviewer")
			defaults.Set("replacement_enabled", "on")
			defaults.Set("replacement_model", "new-reviewer-model")
			defaults.Set("replacement_reasoning", "high")
			defaults.Set("replacement_review_intensity", "high")
			defaults.Set("automatic_followups", "5")
			defaults.Set("_normalization_agent", "claude")
			defaults.Set("_normalization_model", "new-normalizer")
			defaults.Set("_normalization_reasoning", "high")
			defaults.Set("_combination_agent", "muse")
			defaults.Set("_combination_model", "new-combiner")
			defaults.Set("_combination_reasoning", "high")
			if w := f.request("POST", "/settings", defaults, cookie); w.Code != 303 {
				t.Fatal("default edits blocked by complete repository values", w.Code, w.Body.String())
			}
			d, err = store.Load(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			after, err := d.Resolve(42)
			if err != nil {
				t.Fatal(err)
			}
			wantList := d.Defaults.ReviewerInstances()
			if block == "reviewers" {
				wantList = before.Settings.ReviewerInstances()
			}
			wantN, wantC, wantF := d.Defaults.NormalizationSelection(), d.Defaults.CombinationSelection(), d.Defaults.FollowupLimit()
			if block == "_normalization" {
				wantN = before.Settings.NormalizationSelection()
			}
			if block == "_combination" {
				wantC = before.Settings.CombinationSelection()
			}
			if block == "followups" {
				wantF = before.Settings.FollowupLimit()
			}
			if !reflect.DeepEqual(after.Settings.ReviewerInstances(), wantList) || after.Settings.NormalizationSelection() != wantN || after.Settings.CombinationSelection() != wantC || after.Settings.FollowupLimit() != wantF {
				t.Fatal("installation edit broke custom or inherited blocks", after)
			}
			page = f.request("GET", "/settings?repository=42", nil, cookie)
			if page.Code != 200 || strings.Contains(page.Body.String(), `name="codex_model_inherit"`) || !strings.Contains(page.Body.String(), "Repository override") {
				t.Fatal("block source/read-only display missing", page.Code)
			}
			reset := blockSettingsForm(token, 3, d.Defaults)
			if block == "reviewers" {
				reset.Set("reset_list", "on")
			} else {
				reset.Set("reset_field", block)
			}
			if w := f.request("POST", "/settings", reset, cookie); w.Code != 303 {
				t.Fatal("block reset failed", w.Code, w.Body.String())
			}
			d, err = store.Load(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			inherited, err := d.Resolve(42)
			if err != nil || len(d.Repositories) != 0 || !reflect.DeepEqual(inherited.Settings.ReviewerInstances(), d.Defaults.ReviewerInstances()) || inherited.Settings.NormalizationSelection() != d.Defaults.NormalizationSelection() || inherited.Settings.CombinationSelection() != d.Defaults.CombinationSelection() || inherited.Settings.FollowupLimit() != 5 {
				t.Fatal("reset did not resume complete inheritance", inherited, err)
			}
			remove := url.Values{"reviewer_list_version": {"4"}, "csrf": {token}, "revision": {"3"}, "repository": {"42"}, "remove_all": {"on"}}
			if w := f.request("POST", "/settings", remove, cookie); w.Code != 409 {
				t.Fatal("stale removal accepted", w.Code)
			}
			remove.Set("revision", "4")
			remove.Set("repository", "99")
			if w := f.request("POST", "/settings", remove, cookie); w.Code != 403 {
				t.Fatal("unauthorized removal accepted", w.Code)
			}
			remove.Set("repository", "42")
			remove.Set("csrf", "wrong")
			if w := f.request("POST", "/settings", remove, cookie); w.Code != 403 {
				t.Fatal("CSRF removal accepted", w.Code)
			}
			remove.Set("csrf", token)
			if w := f.request("POST", "/settings", remove, cookie); w.Code != 303 {
				t.Fatal("authorized removal failed", w.Code)
			}
		})
	}
}

func TestRepositoryHTTPCompleteListsRetainIdentityAndEmptyIntent(t *testing.T) {
	for _, empty := range []bool{false, true} {
		t.Run(strconv.FormatBool(empty), func(t *testing.T) {
			f := newFixture(t)
			store := reviewsettings.DynamoStore{API: &settingsTable{}, Table: "settings"}
			f.h.Settings = store
			f.h.Readiness = func(context.Context) (InstallationStatus, error) {
				return InstallationStatus{Repositories: []Repository{{ID: 42, Name: "acme/widget"}}}, nil
			}
			cookie := f.login(t)
			page := f.request("GET", "/settings?repository=42", nil, cookie)
			token := csrf(t, page)
			form := blockSettingsForm(token, 0, reviewsettings.Defaults())
			form.Del("reviewers_inherit")
			form.Del("reviewer_order")
			if !empty {
				form["reviewer_order"] = []string{"local-b", "local-a"}
				for _, id := range form["reviewer_order"] {
					form.Set(id+"_provider", "claude")
					form.Set(id+"_label", id)
					form.Set(id+"_enabled", "on")
					form.Set(id+"_model", "private-"+id)
					form.Set(id+"_reasoning", "max")
					form.Set(id+"_review_intensity", "low")
				}
			}
			if w := f.request("POST", "/settings", form, cookie); w.Code != 303 {
				t.Fatal(w.Code, w.Body.String())
			}
			d, err := store.Load(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			before, err := d.Resolve(42)
			if err != nil {
				t.Fatal(err)
			}
			if d.Repositories["42"].Instances == nil {
				t.Fatal("empty customized block lost explicit intent")
			}
			if !empty && (len(before.Settings.Instances) != 2 || before.Settings.Instances[0].ID != "local-b" || before.Settings.Instances[1].ID != "local-a") {
				t.Fatal("local identity/order lost", before)
			}
			defaults := blockSettingsForm(token, 1, d.Defaults)
			defaults.Del("repository")
			for key := range defaults {
				if strings.HasSuffix(key, "_inherit") {
					defaults.Del(key)
				}
			}
			defaults["reviewer_order"] = []string{"local-a"}
			defaults.Set("local-a_provider", "grok")
			defaults.Set("local-a_label", "Different installation identity")
			defaults.Set("local-a_model", "default-model")
			defaults.Set("local-a_reasoning", "low")
			if w := f.request("POST", "/settings", defaults, cookie); w.Code != 303 {
				t.Fatal(w.Code, w.Body.String())
			}
			d, err = store.Load(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			after, err := d.Resolve(42)
			if err != nil || !reflect.DeepEqual(before.Settings.ReviewerInstances(), after.Settings.ReviewerInstances()) {
				t.Fatal("new/remapped default identities changed custom list", after, err)
			}
			again := blockSettingsForm(token, 2, after.Settings)
			again.Del("reviewers_inherit")
			if w := f.request("POST", "/settings", again, cookie); w.Code != 303 {
				t.Fatal("complete local identity cannot be resaved", w.Code, w.Body.String())
			}
			d, err = store.Load(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			o := d.Repositories["42"]
			if o.NormalizationFields != nil || o.CombinationFields != nil || o.AutomaticFollowups != nil {
				t.Fatal("list edit changed other blocks or saved sparse fields", o)
			}
			reset := blockSettingsForm(token, 3, d.Defaults)
			if w := f.request("POST", "/settings", reset, cookie); w.Code != 303 {
				t.Fatal(w.Code, w.Body.String())
			}
			d, err = store.Load(context.Background())
			if err != nil || !d.Repositories["42"].Empty() {
				t.Fatal("list reset failed", d, err)
			}
		})
	}
}

func TestRepositoryHTTPStageBlockRequiresCompleteExplicitSelection(t *testing.T) {
	for _, stage := range []string{"_normalization", "_combination"} {
		for _, missing := range []string{"agent", "model", "reasoning"} {
			t.Run(stage+"/"+missing, func(t *testing.T) {
				f := newFixture(t)
				store := &settingsMemory{doc: reviewsettings.Empty()}
				f.h.Settings = store
				f.h.Readiness = func(context.Context) (InstallationStatus, error) {
					return InstallationStatus{Repositories: []Repository{{ID: 42, Name: "acme/widget"}}}, nil
				}
				cookie := f.login(t)
				page := f.request("GET", "/settings?repository=42", nil, cookie)
				form := blockSettingsForm(csrf(t, page), 0, store.doc.Defaults)
				form.Del(stage + "_inherit")
				form.Del(stage + "_" + missing)
				if w := f.request("POST", "/settings", form, cookie); w.Code != 400 || store.saves != 0 {
					t.Fatal("incomplete stage block accepted", w.Code, store.saves)
				}
			})
		}
	}
}
