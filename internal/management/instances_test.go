package management

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"net/url"
	"strconv"
	"strings"
	"testing"

	dynamodbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

func TestReviewerListFormRetainsTwentyInstancesAndIndependentControls(t *testing.T) {
	f := newFixture(t)
	store := &settingsMemory{doc: reviewsettings.Empty()}
	f.h.Settings = store
	f.h.Readiness = func(context.Context) (InstallationStatus, error) {
		return InstallationStatus{Total: 1, Repositories: []Repository{{ID: 42, Name: "acme/widget"}}}, nil
	}
	cookie := f.login(t)
	page := f.request("GET", "/settings", nil, cookie)
	form := url.Values{"csrf": {csrf(t, page)}, "revision": {"0"}, "reviewer_list_version": {"4"}, "automatic_followups": {"2"}, "_normalization_agent": {"codex"}, "_normalization_model": {"gpt-5.6-luna"}, "_normalization_reasoning": {"low"}, "_combination_agent": {"codex"}, "_combination_model": {"gpt-5.6-luna"}, "_combination_reasoning": {"low"}}
	for i := 0; i < 20; i++ {
		id := fmt.Sprintf("opus-%02d", i)
		form.Add("reviewer_order", id)
		form.Set(id+"_provider", "claude")
		form.Set(id+"_label", fmt.Sprintf("Opus comparison %d with independent high reasoning and medium native review intensity", i))
		if i < reviewsettings.MaxEnabledReviewers {
			form.Set(id+"_enabled", "on")
		}
		form.Set(id+"_model", "opus")
		form.Set(id+"_reasoning", "high")
		form.Set(id+"_review_intensity", "medium")
	}
	form.Set("opus-01_review_intensity", "low")
	if len(form.Encode()) <= 4096 {
		t.Fatal("fixture must exceed former body limit")
	}
	save := func(want int) {
		t.Helper()
		response := f.request("POST", "/settings", form, cookie)
		if response.Code != want {
			t.Fatalf("save=%d want=%d: %s", response.Code, want, response.Body.String())
		}
	}
	save(303)
	items := store.doc.Defaults.Instances
	if len(items) != 20 || !items[reviewsettings.MaxEnabledReviewers-1].Enabled || items[reviewsettings.MaxEnabledReviewers].Enabled || items[19].Enabled || items[1].Reasoning != "high" || items[1].ReviewIntensity != "low" || items[0].ReviewIntensity != "medium" {
		t.Fatalf("lost configuration: %+v", items)
	}
	page = f.request("GET", "/settings", nil, cookie)
	if strings.Count(page.Body.String(), `data-reviewer-id=`) != 20 || !strings.Contains(page.Body.String(), `value="Opus comparison 19 with independent`) {
		t.Fatal("reload lost instances")
	}
	// Reordering preserves IDs and a stale tab cannot overwrite the saved list.
	form["reviewer_order"][0], form["reviewer_order"][19] = form["reviewer_order"][19], form["reviewer_order"][0]
	save(409)
	form.Set("revision", strconv.FormatInt(store.doc.Revision, 10))
	save(303)
	if store.doc.Defaults.Instances[0].ID != "opus-19" {
		t.Fatal("order not retained")
	}
	// No entries is an intentional empty list, not restoration of defaults.
	form.Del("reviewer_order")
	form.Set("revision", strconv.FormatInt(store.doc.Revision, 10))
	save(303)
	if store.doc.Defaults.Instances == nil || len(store.doc.Defaults.Enabled()) != 0 {
		t.Fatal("empty list did not disable new reviews")
	}
}

// More enabled reviewers than the roster limit is an invalid setting: the save
// is a 400 client outcome that names the limit and writes nothing, for both
// the installation defaults and a repository override.
func TestReviewerListOverRosterLimitIsRejectedWithTheLimit(t *testing.T) {
	for _, repository := range []string{"", "42"} {
		t.Run("repository="+repository, func(t *testing.T) {
			f := newFixture(t)
			table := &settingsTable{}
			f.h.Settings = reviewsettings.DynamoStore{API: table, Table: "settings"}
			f.h.Readiness = func(context.Context) (InstallationStatus, error) {
				return InstallationStatus{Total: 1, Repositories: []Repository{{ID: 42, Name: "acme/widget"}}}, nil
			}
			cookie := f.login(t)
			page := f.request("GET", "/settings?repository="+repository, nil, cookie)
			if !strings.Contains(page.Body.String(), fmt.Sprintf("At most %d reviewers can be enabled per repository", reviewsettings.MaxEnabledReviewers)) {
				t.Fatal("settings form does not state the reviewer limit")
			}
			form := url.Values{"csrf": {csrf(t, page)}, "revision": {"0"}, "reviewer_list_version": {"4"}, "repository": {repository}, "automatic_followups": {"3"}, "_normalization_agent": {"codex"}, "_normalization_model": {"gpt-5.6-luna"}, "_normalization_reasoning": {"low"}, "_combination_agent": {"codex"}, "_combination_model": {"gpt-5.6-luna"}, "_combination_reasoning": {"low"}}
			for i := 0; i <= reviewsettings.MaxEnabledReviewers; i++ {
				id := fmt.Sprintf("codex-%02d", i)
				form.Add("reviewer_order", id)
				form.Set(id+"_provider", "codex")
				form.Set(id+"_label", fmt.Sprintf("Codex %d", i))
				form.Set(id+"_enabled", "on")
				form.Set(id+"_model", "gpt-5.6-luna")
				form.Set(id+"_reasoning", "low")
			}
			logs := captureLogs(t)
			w := f.request("POST", "/settings", form, cookie)
			body := html.UnescapeString(w.Body.String())
			if w.Code != 400 || !strings.Contains(body, "Settings were not saved: ") || !strings.Contains(body, reviewsettings.ErrTooManyReviewers.Error()) || !strings.Contains(body, "Check the values below") || !strings.Contains(body, `value="Codex 10"`) {
				t.Fatalf("status %d:\n%s", w.Code, body)
			}
			// A roster refusal is told apart from other invalid settings, as
			// the webhook and hosted start log it.
			r := logs.find("management_request_rejected", "too_many_reviewers")
			assertFields(t, r, map[string]any{"level": "INFO", "response_status": 400, "max_enabled_reviewers": reviewsettings.MaxEnabledReviewers, "detail": reviewsettings.ErrTooManyReviewers.Error()})
			logs.none("management_operation_failed")
			if table.puts != 0 {
				t.Fatal("a roster over the limit was written")
			}
		})
	}
}

// A repository saved over the roster limit before the limit existed blocks
// saves elsewhere. The page names the limit but does not point at the values
// being edited, which are not the cause.
func TestRosterRefusalFromAnotherScopeDoesNotBlameTheEditedValues(t *testing.T) {
	f := newFixture(t)
	d := reviewsettings.Empty()
	d.Revision = 1
	var instances []reviewsettings.Instance
	for i := 0; i <= reviewsettings.MaxEnabledReviewers; i++ {
		instances = append(instances, reviewsettings.Instance{ID: fmt.Sprintf("codex-%02d", i), Provider: "codex", Label: fmt.Sprintf("Codex %d", i), Reviewer: reviewsettings.Reviewer{Enabled: true, Selection: reviewsettings.Selection{Model: "gpt-5.6-luna", Reasoning: "low"}}})
	}
	d.Repositories["42"] = reviewsettings.Override{Name: "acme/crowded", Instances: instances}
	raw, _ := json.Marshal(d)
	table := &settingsTable{item: map[string]dynamodbtypes.AttributeValue{"pk": &dynamodbtypes.AttributeValueMemberS{Value: reviewsettings.Key}, "data": &dynamodbtypes.AttributeValueMemberS{Value: string(raw)}, "revision": &dynamodbtypes.AttributeValueMemberN{Value: "1"}}}
	f.h.Settings = reviewsettings.DynamoStore{API: table, Table: "settings"}
	f.h.Readiness = func(context.Context) (InstallationStatus, error) {
		return InstallationStatus{Total: 2, Repositories: []Repository{{ID: 42, Name: "acme/crowded"}, {ID: 43, Name: "acme/widget"}}}, nil
	}
	cookie := f.login(t)
	page := f.request("GET", "/settings?repository=43", nil, cookie)
	form := url.Values{"reviewer_list_version": {"4"}, "csrf": {csrf(t, page)}, "revision": {"1"}, "repository": {"43"}, "automatic_followups": {"3"}, "reviewers_inherit": {"on"}, "_normalization_inherit": {"on"}, "_combination_inherit": {"on"}}

	logs := captureLogs(t)
	w := f.request("POST", "/settings", form, cookie)
	body := html.UnescapeString(w.Body.String())
	if w.Code != 400 || !strings.Contains(body, reviewsettings.ErrTooManyReviewers.Error()) || strings.Contains(body, "Check the values below") || !strings.Contains(body, "Those settings are not the ones shown below") {
		t.Fatalf("status %d:\n%s", w.Code, body)
	}
	if !strings.Contains(body, "Your entries are still shown below") || !strings.Contains(body, "load the current revision before retrying") || strings.Contains(body, "to discard them") {
		t.Fatal("outside-scope refusal has misleading reload guidance", body)
	}
	assertFields(t, logs.find("management_request_rejected", "too_many_reviewers"), map[string]any{"repository_id": 43, "max_enabled_reviewers": reviewsettings.MaxEnabledReviewers})
	if table.puts != 0 {
		t.Fatal("settings were written")
	}
}

func TestRosterRefusalDuringRemovalUsesRemovalGuidance(t *testing.T) {
	for _, mode := range []string{"resolved", "unresolved", "inaccessible"} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t)
			d := reviewsettings.Empty()
			d.Revision = 1
			var instances []reviewsettings.Instance
			for i := 0; i <= reviewsettings.MaxEnabledReviewers; i++ {
				instances = append(instances, reviewsettings.Instance{ID: fmt.Sprintf("codex-%02d", i), Provider: "codex", Label: fmt.Sprintf("Codex %d", i), Reviewer: reviewsettings.Reviewer{Enabled: true, Selection: reviewsettings.Selection{Model: "gpt-5.6-luna", Reasoning: "low"}}})
			}
			d.Repositories["43"] = reviewsettings.Override{Name: "acme/crowded", Instances: instances}
			d.Repositories["42"] = reviewsettings.Override{Name: "acme/widget", Instances: customReviewerBlock(map[string]reviewsettings.Reviewer{"codex": d.Defaults.Instances[0].Reviewer})}
			if mode == "unresolved" {
				d.Defaults.Instances = d.Defaults.ReviewerInstances()[1:]

			}
			raw, err := json.Marshal(d)
			if err != nil {
				t.Fatal(err)
			}
			table := &settingsTable{item: map[string]dynamodbtypes.AttributeValue{"data": &dynamodbtypes.AttributeValueMemberS{Value: string(raw)}, "revision": &dynamodbtypes.AttributeValueMemberN{Value: "1"}}}
			f.h.Settings = reviewsettings.DynamoStore{API: table, Table: "settings"}
			f.h.Readiness = func(context.Context) (InstallationStatus, error) {
				repos := []Repository{{ID: 43, Name: "acme/crowded"}}
				if mode != "inaccessible" {
					repos = append(repos, Repository{ID: 42, Name: "acme/widget"})
				}
				return InstallationStatus{Repositories: repos}, nil
			}
			settingsURL := "/settings?repository=42"
			if mode == "inaccessible" {
				settingsURL = "/settings"
			}
			cookie := f.login(t)
			page := f.request("GET", settingsURL, nil, cookie)
			form := removalForm(csrf(t, page), mode == "inaccessible")
			form.Set("revision", "1")
			w := f.request("POST", "/settings", form, cookie)
			body := html.UnescapeString(w.Body.String())
			if w.Code != 400 || table.puts != 0 || !strings.Contains(body, "repository acme/crowded (ID 43)") || !strings.Contains(body, "No settings were changed") || !strings.Contains(body, "reduce their enabled reviewers") || !strings.Contains(body, "retry the removal") {
				t.Fatal("removal roster refusal lacks its scope or recovery action", w.Code, body)
			}
			assertRemovalFailureGuidance(t, body, settingsURL)
		})
	}
}

func TestChangingDefaultListPreservesSavedRepositoryBlock(t *testing.T) {
	d := reviewsettings.Empty()
	custom := d.Defaults.Instances[1].Reviewer
	custom.Model = "opus"
	d.Repositories["42"] = reviewsettings.Override{Name: "acme/widget", Instances: customReviewerBlock(map[string]reviewsettings.Reviewer{"claude": custom})}
	store := reviewsettings.DynamoStore{API: &settingsTable{}, Table: "settings"}
	if err := store.Save(context.Background(), d, 0); err != nil {
		t.Fatal(err)
	}
	loaded, err := store.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := loaded.SetReviewerInstances([]reviewsettings.Instance{}); err != nil {
		t.Fatal(err)
	}
	if err := store.Save(context.Background(), loaded, loaded.Revision); err != nil {
		t.Fatal(err)
	}
	loaded, err = store.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := loaded.Resolve(42)
	if err != nil {
		t.Fatal(err)
	}
	claude, _ := snapshot.Settings.FindInstance("claude")
	codex, _ := snapshot.Settings.FindInstance("codex")
	if claude.Model != "opus" || codex.Model != d.Defaults.Instances[0].Reviewer.Model || len(snapshot.Settings.ReviewerInstances()) != 5 {
		t.Fatal("installation removal changed custom list", snapshot)
	}
	inherited, err := loaded.Resolve(43)
	if err != nil || len(inherited.Settings.ReviewerInstances()) != 0 {
		t.Fatal("other repository did not inherit", inherited, err)
	}
}
