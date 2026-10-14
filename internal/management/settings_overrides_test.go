package management

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"

	dynamodbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

func inheritedRepositoryForm(token string, revision int64, defaults reviewsettings.Settings) url.Values {
	form := url.Values{"csrf": {token}, "revision": {strconv.FormatInt(revision, 10)}, "repository": {"42"}, "reviewer_list_version": {"2"}, "reviewers_inherit": {"on"}, "followups_inherit": {"on"}, "synthesis_model_inherit": {"on"}, "synthesis_reasoning_inherit": {"on"}}
	for _, item := range defaults.ReviewerInstances() {
		form.Add("reviewer_order", item.ID)
		form.Set(item.ID+"_provider", item.Provider)
		for _, field := range []string{"label", "enabled", "model", "reasoning", "review_intensity"} {
			form.Set(item.ID+"_"+field+"_inherit", "on")
		}
	}
	return form
}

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

func TestSparseHTTPCheckboxDuplicatesAreRejected(t *testing.T) {
	f := newFixture(t)
	store := &settingsMemory{doc: reviewsettings.Empty()}
	f.h.Settings = store
	f.h.Readiness = func(context.Context) (InstallationStatus, error) {
		return InstallationStatus{Repositories: []Repository{{ID: 42, Name: "acme/widget"}}}, nil
	}
	cookie := f.login(t)
	page := f.request("GET", "/settings?repository=42", nil, cookie)
	for _, key := range []string{"codex_enabled", "codex_model_inherit", "reviewers_inherit"} {
		for _, values := range [][]string{{"on", "on"}, {"off", "off"}, {"on", "off"}} {
			form := inheritedRepositoryForm(csrf(t, page), 0, store.doc.Defaults)
			form[key] = values
			if w := f.request("POST", "/settings", form, cookie); w.Code != 400 || store.saves != 0 {
				t.Fatal("duplicate checkbox bypassed the HTTP boundary", key, values, w.Code, store.saves)
			}
		}
	}
}

func TestSparseHTTPEmptyReviewerListsSaveAndRemainCustomized(t *testing.T) {
	for _, format := range []string{"new", "historical", "sparse"} {
		t.Run(format, func(t *testing.T) {
			f := newFixture(t)
			store := reviewsettings.DynamoStore{API: &settingsTable{}, Table: "settings"}
			f.h.Settings = store
			f.h.Readiness = func(context.Context) (InstallationStatus, error) {
				return InstallationStatus{Repositories: []Repository{{ID: 42, Name: "acme/widget"}}}, nil
			}
			d := reviewsettings.Empty()
			if format == "historical" {
				d.Repositories["42"] = reviewsettings.Override{Name: "acme/widget", Instances: []reviewsettings.Instance{}}
			} else if format == "sparse" {
				order := []string{}
				d.Repositories["42"] = reviewsettings.Override{Name: "acme/widget", ReviewerOrder: &order}
			}
			if err := store.Save(context.Background(), d, 0); err != nil {
				t.Fatal(err)
			}
			cookie := f.login(t)
			page := f.request("GET", "/settings?repository=42", nil, cookie)
			form := blockSettingsForm(csrf(t, page), 1, d.Defaults)
			form.Del("reviewers_inherit")
			form.Del("reviewer_order")
			for key := range form {
				for _, item := range d.Defaults.ReviewerInstances() {
					if strings.HasPrefix(key, item.ID+"_") {
						form.Del(key)
					}
				}
			}
			for revision := 1; revision <= 2; revision++ {
				form.Set("revision", strconv.Itoa(revision))
				form.Del("followups_inherit")
				form.Set("automatic_followups", strconv.Itoa(revision))
				form.Del("_normalization_inherit")
				form.Set("_normalization_model", "empty-list-synthesis")
				if w := f.request("POST", "/settings", form, cookie); w.Code != 303 {
					t.Fatal(w.Code, w.Body.String())
				}
				loaded, err := store.Load(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				o := loaded.Repositories["42"]
				s, err := loaded.Resolve(42)
				if err != nil || o.Instances == nil || len(o.Instances) != 0 || len(s.Settings.ReviewerInstances()) != 0 || s.Settings.FollowupLimit() != revision || s.Settings.NormalizationSelection().Model != "empty-list-synthesis" {
					t.Fatal("empty customized list or other edits lost", o, s, err)
				}
			}
		})
	}
}

func TestSparseHTTPReviewerLabelIsPlainText(t *testing.T) {
	f := newFixture(t)
	store := &settingsMemory{doc: reviewsettings.Empty()}
	f.h.Settings = store
	f.h.Readiness = func(context.Context) (InstallationStatus, error) {
		return InstallationStatus{Repositories: []Repository{{ID: 42, Name: "acme/widget"}}}, nil
	}
	cookie := f.login(t)
	page := f.request("GET", "/settings?repository=42", nil, cookie)
	form := inheritedRepositoryForm(csrf(t, page), 0, store.doc.Defaults)
	form.Del("codex_label_inherit")
	form.Set("codex_label", "  __custom__  ")
	form.Set("codex_label_custom", "forged label")
	form.Del("codex_model_inherit")
	form.Set("codex_model", customChoice)
	form.Set("codex_model_custom", "custom-model")
	if w := f.request("POST", "/settings", form, cookie); w.Code != 303 {
		t.Fatal(w.Code, w.Body.String())
	}
	fields := store.doc.Repositories["42"].ExplicitFields("codex")
	if fields.Label == nil || *fields.Label != "__custom__" || fields.Model == nil || *fields.Model != "custom-model" {
		t.Fatal("text label interpreted as a custom choice", fields)
	}
}

func TestUnresolvedRepositoryOverridesHaveAccessibleRecovery(t *testing.T) {
	for _, sparse := range []bool{false, true} {
		t.Run(strconv.FormatBool(sparse), func(t *testing.T) {
			f := newFixture(t)
			d := reviewsettings.Empty()
			codex := d.Defaults.Reviewers["codex"]
			d.Defaults.Instances = d.Defaults.ReviewerInstances()[1:]
			d.Defaults.Reviewers = nil
			o := reviewsettings.Override{Name: "acme/widget", Reviewers: map[string]reviewsettings.Reviewer{"codex": codex}}
			if sparse {
				enabled := false
				o.Reviewers = nil
				o.ReviewerFields = map[string]reviewsettings.InstanceOverride{"codex": {Provider: "codex", Enabled: &enabled}}
			}
			d.Repositories["42"] = o
			store := &settingsMemory{doc: d}
			f.h.Settings = store
			f.h.Readiness = func(context.Context) (InstallationStatus, error) {
				return InstallationStatus{Repositories: []Repository{{ID: 42, Name: "acme/widget"}}}, nil
			}
			cookie := f.login(t)
			logs := captureLogs(t)
			page := f.request("GET", "/settings?repository=42&saved=1", nil, cookie)
			if page.Code != 503 || !strings.Contains(page.Body.String(), `id="remove-overrides-form"`) || !strings.Contains(page.Body.String(), "could not be resolved") || strings.Contains(page.Body.String(), `id="review-settings-form"`) || strings.Contains(page.Body.String(), "Settings saved.") {
				t.Fatal("unresolved override has no safe recovery page", page.Code, page.Body.String())
			}
			assertFields(t, logs.find("management_operation_failed", "settings_resolve"), map[string]any{"level": "ERROR", "response_status": 503})
			form := url.Values{"csrf": {csrf(t, page)}, "repository": {"42"}, "revision": {"0"}, "remove_all": {"on"}}
			for _, tc := range []struct {
				key, value string
				status     int
			}{{"csrf", "wrong", 403}, {"revision", "1", 409}, {"repository", "99", 403}} {
				bad := url.Values{}
				for key, values := range form {
					bad[key] = append([]string{}, values...)
				}
				bad.Set(tc.key, tc.value)
				logs.buf.Reset()
				if w := f.request("POST", "/settings", bad, cookie); w.Code != tc.status || store.saves != 0 {
					t.Fatal("recovery bypassed authorization or revision", tc, w.Code, store.saves)
				} else if tc.status == 409 && !strings.Contains(w.Body.String(), `href="/settings?repository=42">Reload saved settings</a>`) {
					t.Fatal("conflicted recovery has no GET reload link", w.Body.String())
				}
				logs.none("management_operation_failed")
			}
			for _, err := range []error{reviewsettings.ErrConflict, errors.New("fixture storage failure")} {
				store.err = err
				logs.buf.Reset()
				w := f.request("POST", "/settings", form, cookie)
				want := 503
				if errors.Is(err, reviewsettings.ErrConflict) {
					want = 409
					logs.none("management_operation_failed")
				} else {
					assertFields(t, logs.find("management_operation_failed", ""), map[string]any{"level": "ERROR", "reason": "settings_save", "response_status": 503})
				}
				if w.Code != want || !strings.Contains(w.Body.String(), `href="/settings?repository=42">Reload saved settings</a>`) || strings.Contains(w.Body.String(), "edits are preserved below") {
					t.Fatal("failed recovery misreports its outcome or lacks reload", w.Code, w.Body.String())
				}
				assertRemovalFailureGuidance(t, w.Body.String(), "/settings?repository=42")
			}
			store.err = nil
			logs.buf.Reset()
			if w := f.request("POST", "/settings", form, cookie); w.Code != 303 || len(store.doc.Repositories) != 0 || store.saves != 1 {
				t.Fatal("recovery failed", w.Code, w.Body.String())
			}
			logs.none("management_operation_failed")
			logs.find("review_settings_repository_overrides_removed", "")
			if page := f.request("GET", "/settings?repository=42", nil, cookie); page.Code != 200 || !strings.Contains(page.Body.String(), `id="review-settings-form"`) {
				t.Fatal("recovered repository remains uneditable", page.Code)
			}
		})
	}
}

func TestRecoveryRefusalForMultipleInvalidOverridesCanRestoreDefaults(t *testing.T) {
	f := newFixture(t)
	d := reviewsettings.Empty()
	d.Revision = 1
	original := d.Defaults
	d.Defaults.Instances = d.Defaults.ReviewerInstances()[1:]
	d.Defaults.Reviewers = nil
	enabled := false
	for id, name := range map[string]string{"42": "acme/widget", "43": "acme/other"} {
		d.Repositories[id] = reviewsettings.Override{Name: name, ReviewerFields: map[string]reviewsettings.InstanceOverride{"codex": {Provider: "codex", Enabled: &enabled}}}
	}
	// Supported saves refuse this state. Seed storage directly to exercise
	// recovery and refusal messaging for an externally inconsistent document.
	raw, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	table := &settingsTable{item: map[string]dynamodbtypes.AttributeValue{"data": &dynamodbtypes.AttributeValueMemberS{Value: string(raw)}, "revision": &dynamodbtypes.AttributeValueMemberN{Value: "1"}}}
	store := reviewsettings.DynamoStore{API: table, Table: "settings"}
	f.h.Settings = store
	f.h.Readiness = func(context.Context) (InstallationStatus, error) {
		return InstallationStatus{Repositories: []Repository{{ID: 42, Name: "acme/widget"}, {ID: 43, Name: "acme/other"}}}, nil
	}
	cookie := f.login(t)
	page := f.request("GET", "/settings?repository=42", nil, cookie)
	token := csrf(t, page)
	remove := url.Values{"csrf": {token}, "repository": {"42"}, "revision": {"1"}, "remove_all": {"on"}}
	logs := captureLogs(t)
	w := f.request("POST", "/settings", remove, cookie)
	if w.Code != 400 || table.puts != 0 || !strings.Contains(w.Body.String(), "acme/other") || !strings.Contains(w.Body.String(), "No settings were changed") || strings.Contains(w.Body.String(), "Check the values below") || !strings.Contains(w.Body.String(), `href="/settings?repository=42">Reload saved settings</a>`) {
		t.Fatal("invalid removal weakened validation or misdirected recovery", w.Code, w.Body.String())
	}
	assertRemovalFailureGuidance(t, w.Body.String(), "/settings?repository=42")
	if !strings.Contains(w.Body.String(), "restore the matching installation reviewer ID and provider") || strings.Contains(w.Body.String(), "named above") {
		t.Fatal("unresolved reviewer refusal has no concrete repair guidance", w.Body.String())
	}
	logs.none("management_operation_failed")
	assertFields(t, logs.find("management_request_rejected", "settings_invalid"), map[string]any{"response_status": 400})
	f.h.Readiness = func(context.Context) (InstallationStatus, error) {
		return InstallationStatus{Repositories: []Repository{{ID: 43, Name: "acme/other"}}}, nil
	}
	page = f.request("GET", "/settings", nil, cookie)
	inaccessible := removalForm(csrf(t, page), true)
	inaccessible.Set("revision", "1")
	logs.buf.Reset()
	w = f.request("POST", "/settings", inaccessible, cookie)
	if w.Code != 400 || table.puts != 0 || !strings.Contains(w.Body.String(), "repository acme/other (ID 43)") || !strings.Contains(w.Body.String(), "restore the matching installation reviewer ID and provider") {
		t.Fatal("inaccessible removal refusal lacks its scope or repair guidance", w.Code, w.Body.String())
	}
	assertRemovalFailureGuidance(t, w.Body.String(), "/settings")
	logs.none("management_operation_failed")
	loaded, err := store.Load(context.Background())
	if err != nil || len(loaded.Repositories) != 2 {
		t.Fatal("refused removal altered the stored document", loaded, err)
	}
	// Both references can be repaired together through an installation save;
	// no invalid intermediate document or implicit bulk deletion is needed.
	form := url.Values{"csrf": {token}, "revision": {"1"}, "reviewer_list_version": {"2"}, "automatic_followups": {"2"}, "synthesis_model": {original.Synthesis.Model}, "synthesis_reasoning": {original.Synthesis.Reasoning}}
	for _, item := range original.ReviewerInstances() {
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
	if w := f.request("POST", "/settings", form, cookie); w.Code != 303 || table.puts != 1 {
		t.Fatal("installation repair could not restore all references", w.Code, w.Body.String())
	}
	loaded, err = store.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{42, 43} {
		if _, err := loaded.Resolve(id); err != nil {
			t.Fatal("repaired override still unresolved", id, err)
		}
	}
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
				d.Repositories["42"] = reviewsettings.Override{Name: "acme/widget", Reviewers: map[string]reviewsettings.Reviewer{"codex": d.Defaults.Reviewers["codex"]}}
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
	form := url.Values{"csrf": {token}, "revision": {"0"}}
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
			remove := url.Values{"csrf": {token}, "revision": {"3"}, "repository": {"42"}, "remove_all": {"on"}}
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

func TestSparseHTTPListCustomizationAndMalformedForms(t *testing.T) {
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
	form["reviewer_order"] = []string{"claude", "extra", "codex"}
	form.Set("extra_provider", "antigravity")
	form.Set("extra_label", "Custom Gemini")
	form.Set("extra_model", "gemini-3.8-flash-high")

	form.Set("claude_label", "Primary Claude")
	if w := f.request("POST", "/settings", form, cookie); w.Code != 303 {
		t.Fatal(w.Code, w.Body.String())
	}
	d, _ := store.Load(context.Background())
	s, err := d.Resolve(42)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Settings.Instances) != 3 || s.Settings.Instances[0].Label != "Primary Claude" || s.Settings.Instances[1].Reasoning != "high" || d.Repositories["42"].Instances == nil {
		t.Fatal("list customized unrelated fields", s)
	}
	for _, edit := range []func(url.Values){
		func(v url.Values) { v.Add("reviewer_order", "claude") },
		func(v url.Values) { v.Add("extra_model", "duplicate") },
		func(v url.Values) { v.Set("extra_provider", "unknown") },
		func(v url.Values) { v.Set("extra_label", "") },
		func(v url.Values) { v.Set("extra_reasoning", "low") },
		func(v url.Values) { v.Set("extra_label_inherit", "on") },
		func(v url.Values) { v.Set("codex_enabled_inherit", "false") },
	} {
		bad := url.Values{}
		for k, v := range form {
			bad[k] = append([]string{}, v...)
		}
		bad.Set("revision", "1")
		edit(bad)
		if w := f.request("POST", "/settings", bad, cookie); w.Code != 400 {
			t.Fatal("malformed override accepted", w.Code, w.Body.String())
		}
	}
	form.Set("revision", "1")
	form.Set("reset_list", "on")
	if w := f.request("POST", "/settings", form, cookie); w.Code != 303 {
		t.Fatal(w.Code, w.Body.String())
	}
	d, _ = store.Load(context.Background())
	o := d.Repositories["42"]
	if !o.Empty() {
		t.Fatal("list reset retained custom values", o)
	}
	reset := blockSettingsForm(token, 2, d.Defaults)
	if w := f.request("POST", "/settings", reset, cookie); w.Code != 303 {
		t.Fatal(w.Code, w.Body.String())
	}
	d, _ = store.Load(context.Background())
	if len(d.Repositories) != 0 {
		t.Fatal("block resets left empty record")
	}
}

func TestRepositoryHTTPListResetRestoresMissingStoredFields(t *testing.T) {
	for _, format := range []string{"sparse", "historical-list", "historical-map", "different-provider"} {
		for _, action := range []string{"reset_list", "reviewers_inherit"} {
			t.Run(format+"/"+action, func(t *testing.T) {
				f := newFixture(t)
				d := reviewsettings.Empty()
				codex, _ := d.Defaults.FindInstance("codex")
				codex.Label = "Stored Codex label"
				codex.Enabled = false
				codex.Model = "stored-codex-model"
				fields := reviewsettings.InstanceOverride{Provider: "codex", Label: &codex.Label, Enabled: &codex.Enabled,
					SelectionOverride: reviewsettings.SelectionOverride{Model: &codex.Model, Reasoning: &codex.Reasoning}}
				o := reviewsettings.Override{Name: "acme/widget", ReviewerFields: map[string]reviewsettings.InstanceOverride{"codex": fields}}
				switch format {
				case "historical-list", "different-provider":
					o.ReviewerFields = nil
					if format == "different-provider" {
						codex.Provider = "grok"
					}
					o.Instances = []reviewsettings.Instance{codex}
				case "historical-map":
					o.ReviewerFields = nil
					o.Reviewers = map[string]reviewsettings.Reviewer{"codex": codex.Reviewer}
					fields.Label = nil
				}
				d.Repositories["42"] = o
				store := &settingsMemory{doc: d}
				f.h.Settings = store
				f.h.Readiness = func(context.Context) (InstallationStatus, error) {
					return InstallationStatus{Repositories: []Repository{{ID: 42, Name: "acme/widget"}}}, nil
				}
				cookie := f.login(t)
				page := f.request("GET", "/settings?repository=42", nil, cookie)
				form := blockSettingsForm(csrf(t, page), 0, d.Defaults)
				form.Del("reviewers_inherit")
				form.Set(action, "on")
				// A removed row submits neither its identity nor its fields.
				form["reviewer_order"] = []string{"claude", "extra"}
				for key := range form {
					if strings.HasPrefix(key, "codex_") {
						form.Del(key)
					}
				}
				form.Set("extra_provider", "grok")
				form.Set("extra_label", "Repository-only")
				form.Set("extra_model", "local-grok")
				form.Set("extra_reasoning", "medium")

				form.Set("claude_label", "Submitted Claude label")
				if w := f.request("POST", "/settings", form, cookie); w.Code != 303 {
					t.Fatal(w.Code, w.Body.String())
				}
				got := store.doc.Repositories["42"]
				snapshot, err := store.doc.Resolve(42)
				if !got.Empty() || err != nil || !reflect.DeepEqual(snapshot.Settings.ReviewerInstances(), d.Defaults.ReviewerInstances()) {
					t.Fatal("whole reset retained custom fields or local rows", got, snapshot, err)
				}
				// An ordinary saved removal deletes the fields; later reset cannot
				// resurrect them from history that the settings document does not keep.
				form.Del(action)
				form.Set("revision", "1")
				if w := f.request("POST", "/settings", form, cookie); w.Code != 303 {
					t.Fatal(w.Code, w.Body.String())
				}
				form.Set(action, "on")
				form.Set("revision", "2")
				if w := f.request("POST", "/settings", form, cookie); w.Code != 303 {
					t.Fatal(w.Code, w.Body.String())
				}
				if !store.doc.Repositories["42"].Empty() {
					t.Fatal("reset resurrected a previously deleted override")
				}
			})
		}
	}
}

func TestSparseHTTPSaveFailuresRetainIntentAndSelections(t *testing.T) {
	f := newFixture(t)
	store := &settingsMemory{doc: reviewsettings.Empty()}
	f.h.Settings = store
	f.h.Readiness = func(context.Context) (InstallationStatus, error) {
		return InstallationStatus{Repositories: []Repository{{ID: 42, Name: "acme/widget"}}}, nil
	}
	cookie := f.login(t)
	page := f.request("GET", "/settings?repository=42", nil, cookie)
	form := inheritedRepositoryForm(csrf(t, page), 0, store.doc.Defaults)
	form.Del("codex_model_inherit")
	form.Set("codex_model", customChoice)
	form.Set("codex_model_custom", "custom-codex")
	for _, err := range []error{reviewsettings.ErrConflict, errors.New("offline storage failure")} {
		store.err = err
		w := f.request("POST", "/settings", form, cookie)
		want := 503
		if err == reviewsettings.ErrConflict {
			want = 409
		}
		body := strings.Split(w.Body.String(), `<template id="installation-reviewer-rows">`)[0]
		if w.Code != want || !strings.Contains(body, `value="custom-codex"`) || strings.Contains(body, `id="reviewers_inherit" name="reviewers_inherit" checked`) || !strings.Contains(body, `id="reviewer-list-source">Repository override`) || store.saves != 0 {
			t.Fatal("failed save lost edit intent", w.Code, w.Body.String())
		}
	}
	store.err = nil
	form.Set("codex_model_custom", "bad model")
	w := f.request("POST", "/settings", form, cookie)
	if w.Code != 400 || !strings.Contains(w.Body.String(), `value="bad model"`) || !hasSelectedOption(w.Body.String(), "codex_model", customChoice) {
		t.Fatal("invalid custom override lost", w.Code, w.Body.String())
	}
}

func TestSparseHTTPLegacyOverridesRemainExplicitOnSave(t *testing.T) {
	for _, wholeList := range []bool{false, true} {
		t.Run(strconv.FormatBool(wholeList), func(t *testing.T) {
			f := newFixture(t)
			d := reviewsettings.Empty()
			o := reviewsettings.Override{Name: "acme/widget", Synthesis: &d.Defaults.Synthesis}
			if wholeList {
				o.Instances = d.Defaults.ReviewerInstances()
			} else {
				o.Reviewers = map[string]reviewsettings.Reviewer{"claude": d.Defaults.Reviewers["claude"]}
			}
			d.Repositories["42"] = o
			store := &settingsMemory{doc: d}
			f.h.Settings = store
			f.h.Readiness = func(context.Context) (InstallationStatus, error) {
				return InstallationStatus{Repositories: []Repository{{ID: 42, Name: "acme/widget"}}}, nil
			}
			cookie := f.login(t)
			page := f.request("GET", "/settings?repository=42", nil, cookie)
			form := inheritedRepositoryForm(csrf(t, page), 0, d.Defaults)
			for _, item := range d.Defaults.ReviewerInstances() {
				fields := o.ExplicitFields(item.ID)
				if fields.Label != nil {
					form.Del(item.ID + "_label_inherit")
					form.Set(item.ID+"_label", *fields.Label)
				}
				if fields.Enabled != nil {
					form.Del(item.ID + "_enabled_inherit")
					if *fields.Enabled {
						form.Set(item.ID+"_enabled", "on")
					}
				}
				if fields.Model != nil {
					form.Del(item.ID + "_model_inherit")
					form.Set(item.ID+"_model", *fields.Model)
				}
				if fields.Reasoning != nil {
					form.Del(item.ID + "_reasoning_inherit")
					form.Set(item.ID+"_reasoning", *fields.Reasoning)
				}
				if fields.ReviewIntensity != nil {
					form.Del(item.ID + "_review_intensity_inherit")
					form.Set(item.ID+"_review_intensity", *fields.ReviewIntensity)
				}
			}
			if wholeList {
				form.Del("reviewers_inherit")
			}
			form.Del("synthesis_model_inherit")
			form.Del("synthesis_reasoning_inherit")
			form.Set("synthesis_model", d.Defaults.Synthesis.Model)
			form.Set("synthesis_reasoning", d.Defaults.Synthesis.Reasoning)
			if w := f.request("POST", "/settings", form, cookie); w.Code != 303 {
				t.Fatal(w.Code, w.Body.String())
			}
			got := store.doc.Repositories["42"]
			if got.Instances == nil || got.ReviewerOrder != nil || got.ReviewerFields != nil || got.NormalizationFields == nil || got.CombinationFields == nil || got.ExplicitFields("claude").Model == nil || got.ExplicitFields("claude").Enabled == nil {
				t.Fatal("legacy explicit intent erased", got)
			}
		})
	}
}

func TestSparseHTTPPreservesHistoricalCompleteLocalProviderIdentity(t *testing.T) {
	f := newFixture(t)
	d := reviewsettings.Empty()
	items := d.Defaults.ReviewerInstances()
	items[0].Provider = "grok"
	items[0].Model = "grok-future"
	items[0].Reasoning = "medium"
	d.Repositories["42"] = reviewsettings.Override{Name: "acme/widget", Instances: items}
	store := &settingsMemory{doc: d}
	f.h.Settings = store
	f.h.Readiness = func(context.Context) (InstallationStatus, error) {
		return InstallationStatus{Repositories: []Repository{{ID: 42, Name: "acme/widget"}}}, nil
	}
	cookie := f.login(t)
	page := f.request("GET", "/settings?repository=42", nil, cookie)
	before := strings.Split(page.Body.String(), `<template id="installation-reviewer-rows">`)[0]
	if strings.Contains(before, `name="codex_model_inherit"`) {
		t.Fatal("local provider identity offered installation inheritance")
	}
	form := inheritedRepositoryForm(csrf(t, page), 0, d.Defaults)
	form.Del("reviewers_inherit")
	for _, item := range items {
		form.Set(item.ID+"_provider", item.Provider)
		for _, field := range []string{"label", "enabled", "model", "reasoning", "review_intensity"} {
			form.Del(item.ID + "_" + field + "_inherit")
		}
		form.Set(item.ID+"_label", item.Label)
		if item.Enabled {
			form.Set(item.ID+"_enabled", "on")
		}
		form.Set(item.ID+"_model", item.Model)
		form.Set(item.ID+"_reasoning", item.Reasoning)
		if item.Provider == "claude" {
			form.Set(item.ID+"_review_intensity", item.EffectiveReviewIntensity())
		}
	}
	if w := f.request("POST", "/settings", form, cookie); w.Code != 303 {
		t.Fatal(w.Code, w.Body.String())
	}
	snapshot, err := store.doc.Resolve(42)
	if err != nil {
		t.Fatal(err)
	}
	row, _ := snapshot.Settings.FindInstance("codex")
	if row.Provider != "grok" || row.Model != "grok-future" || row.Reasoning != "medium" {
		t.Fatal("historical selection lost", row)
	}
	form.Set("revision", "1")
	form.Set("reset_list", "on")
	if w := f.request("POST", "/settings", form, cookie); w.Code != 303 {
		t.Fatal("local identity list reset failed", w.Code, w.Body.String())
	}
	snapshot, err = store.doc.Resolve(42)
	if err != nil {
		t.Fatal(err)
	}
	row, _ = snapshot.Settings.FindInstance("codex")
	if row.Provider != "codex" || row.Model != d.Defaults.Reviewers["codex"].Model || store.doc.Repositories["42"].ReviewerFields["codex"].Model != nil {
		t.Fatal("list reset kept a different local identity", row)
	}

}

func TestLegacyHTTPDefaultsEditsPreserveSavedCompleteList(t *testing.T) {
	f := newFixture(t)
	table := &settingsTable{}
	store := reviewsettings.DynamoStore{API: table, Table: "settings"}
	f.h.Settings = store
	d := reviewsettings.Empty()
	claude := d.Defaults.Reviewers["claude"]
	claude.Model = "pinned-claude"
	d.Repositories["42"] = reviewsettings.Override{Name: "acme/widget", Reviewers: map[string]reviewsettings.Reviewer{"claude": claude}}
	if err := store.Save(context.Background(), d, 0); err != nil {
		t.Fatal(err)
	}
	f.h.Readiness = func(context.Context) (InstallationStatus, error) {
		return InstallationStatus{Repositories: []Repository{{ID: 42, Name: "acme/widget"}}}, nil
	}
	cookie := f.login(t)
	page := f.request("GET", "/settings", nil, cookie)
	form := url.Values{"csrf": {csrf(t, page)}, "revision": {"1"}, "reviewer_list_version": {"2"}, "automatic_followups": {"2"}, "synthesis_model": {d.Defaults.Synthesis.Model}, "synthesis_reasoning": {d.Defaults.Synthesis.Reasoning}}
	for _, item := range d.Defaults.ReviewerInstances() {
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
	form.Set("codex_model", "new-default")
	form.Set("claude_model", "new-claude-default")
	if w := f.request("POST", "/settings", form, cookie); w.Code != 303 {
		t.Fatal(w.Code, w.Body.String())
	}
	loaded, err := store.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := loaded.Resolve(42)
	if err != nil {
		t.Fatal(err)
	}
	codex, _ := snapshot.Settings.FindInstance("codex")
	effectiveClaude, _ := snapshot.Settings.FindInstance("claude")
	if codex.Model != d.Defaults.Reviewers["codex"].Model || effectiveClaude.Model != "pinned-claude" || loaded.Repositories["42"].Instances == nil {
		t.Fatal("legacy fields acquired implicit overrides", snapshot)
	}
	form.Set("revision", "2")
	form["reviewer_order"] = []string{"codex", "antigravity", "grok", "muse"}
	if w := f.request("POST", "/settings", form, cookie); w.Code != 303 {
		t.Fatal("complete repository list blocked installation removal", w.Code, w.Body.String())
	}
	loaded, err = store.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	after, err := loaded.Resolve(42)
	if err != nil || !reflect.DeepEqual(snapshot.Settings.ReviewerInstances(), after.Settings.ReviewerInstances()) {
		t.Fatal("default removal changed complete list", after, err)
	}
	if table.puts != 3 {
		t.Fatal("default writes missing", table.puts)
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
			if o.NormalizationFields != nil || o.CombinationFields != nil || o.AutomaticFollowups != nil || o.ReviewerFields != nil || o.ReviewerOrder != nil {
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

func TestLegacyHTTPFailedDraftRendersCurrentIndependentBlockControls(t *testing.T) {
	f := newFixture(t)
	store := &settingsMemory{doc: reviewsettings.Empty(), err: errors.New("storage offline")}
	f.h.Settings = store
	f.h.Readiness = func(context.Context) (InstallationStatus, error) {
		return InstallationStatus{Repositories: []Repository{{ID: 42, Name: "acme/widget"}}}, nil
	}
	cookie := f.login(t)
	page := f.request("GET", "/settings?repository=42", nil, cookie)
	form := inheritedRepositoryForm(csrf(t, page), 0, store.doc.Defaults)
	form.Del("synthesis_model_inherit")
	form.Set("synthesis_model", "retained-model")
	w := f.request("POST", "/settings", form, cookie)
	body := w.Body.String()
	if w.Code != 503 || !strings.Contains(body, `name="reviewer_list_version" value="4"`) || !hasSelectedOption(body, "_normalization_model", "retained-model") || !hasSelectedOption(body, "_combination_model", "retained-model") || strings.Contains(body, `name="synthesis_model"`) || !strings.Contains(body, `name="_normalization_inherit"`) || !strings.Contains(body, `name="_combination_inherit"`) {
		t.Fatal("legacy failed draft cannot use whole independent controls", w.Code, body)
	}
	store.err = nil
	retry := blockSettingsForm(csrf(t, page), 0, store.doc.Defaults)
	retry.Del("_normalization_inherit")
	retry.Set("_normalization_model", "retained-model")
	if w := f.request("POST", "/settings", retry, cookie); w.Code != 303 {
		t.Fatal("current draft retry failed", w.Code, w.Body.String())
	}
	snapshot, err := store.doc.Resolve(42)
	if err != nil || snapshot.Settings.NormalizationSelection().Model != "retained-model" || snapshot.Settings.CombinationSelection() != store.doc.Defaults.CombinationSelection() || store.doc.Repositories["42"].ReviewersCustomized() {
		t.Fatal("draft retry/reset crossed block boundaries", snapshot, err)
	}
}

func TestEmptySynthesisFieldsRenderInheritedStageBlocksAndSurviveOtherRepositorySave(t *testing.T) {
	f := newFixture(t)
	d := reviewsettings.Empty()
	d.Defaults.Normalization = &reviewsettings.AgentSelection{Agent: "claude", Selection: reviewsettings.Selection{Model: "sonnet", Reasoning: "high"}}
	d.Defaults.Combination = &reviewsettings.AgentSelection{Agent: "muse", Selection: reviewsettings.Selection{Model: "muse-spark-1.3", Reasoning: "high"}}
	d.Repositories["42"] = reviewsettings.Override{Name: "acme/widget", SynthesisFields: &reviewsettings.SelectionOverride{}}
	store := &settingsMemory{doc: d}
	f.h.Settings = store
	f.h.Readiness = func(context.Context) (InstallationStatus, error) {
		return InstallationStatus{Repositories: []Repository{{ID: 42, Name: "acme/widget"}, {ID: 43, Name: "acme/other"}}}, nil
	}
	cookie := f.login(t)
	page := f.request("GET", "/settings?repository=42", nil, cookie)
	for _, stage := range []string{"_normalization", "_combination"} {
		control := regexp.MustCompile(`<input[^>]*name="` + stage + `_inherit"[^>]*>`).FindString(page.Body.String())
		if !strings.Contains(control, "checked") || !strings.Contains(page.Body.String(), `id="`+stage+`_source">Inherited from installation`) {
			t.Fatal("empty shared override appears customized", page.Body.String())
		}
	}
	form := blockSettingsForm(csrf(t, page), 0, d.Defaults)
	form.Set("repository", "43")
	form.Del("followups_inherit")
	form.Set("automatic_followups", "0")
	if response := f.request("POST", "/settings", form, cookie); response.Code != 303 {
		t.Fatal("unrelated settings save failed", response.Code, response.Body.String())
	}
	if override := store.doc.Repositories["42"]; override.NormalizationFields != nil || override.CombinationFields != nil {
		t.Fatal("unrelated save froze the empty shared override", override)
	}
}

func TestLegacyInstallationFailedDraftUsesSavedStageDefaults(t *testing.T) {
	for _, invalid := range []bool{false, true} {
		t.Run(strconv.FormatBool(invalid), func(t *testing.T) {
			f := newFixture(t)
			store := &settingsMemory{doc: reviewsettings.Empty()}
			f.h.Settings = store
			cookie := f.login(t)
			page := f.request("GET", "/settings", nil, cookie)
			form := blockSettingsForm(csrf(t, page), 0, store.doc.Defaults)
			form.Set("reviewer_list_version", "2")
			form.Del("repository")
			for _, key := range []string{"reviewers_inherit", "followups_inherit", "_normalization_inherit", "_combination_inherit"} {
				form.Del(key)
			}
			model := "retained-draft"
			want := 503
			if invalid {
				model, want = "bad model", 400
			} else {
				store.err = errors.New("storage offline")
			}
			form.Set("synthesis_model", model)
			form.Set("synthesis_reasoning", "high")
			response := f.request("POST", "/settings", form, cookie)
			if response.Code != want {
				t.Fatal("unexpected failed draft response", response.Code, response.Body.String())
			}
			for _, stage := range []string{"_normalization", "_combination"} {
				selectTag := regexp.MustCompile(`<select[^>]*id="` + stage + `_model"[^>]*>`).FindString(response.Body.String())
				if !strings.Contains(selectTag, `data-default="gpt-5.6-luna"`) || !strings.Contains(response.Body.String(), `name="`+stage+`_model_custom" class="custom-choice" value="`+model+`" data-default="gpt-5.6-luna"`) {
					t.Fatal("draft replaced saved stage-default metadata", response.Body.String())
				}
			}
			if store.doc.Revision != 0 || store.doc.Defaults.Synthesis.Model != "gpt-5.6-luna" {
				t.Fatal("failed draft changed saved defaults")
			}
		})
	}
}
