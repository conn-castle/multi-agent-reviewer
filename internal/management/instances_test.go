package management

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"testing"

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
	form := url.Values{"csrf": {csrf(t, page)}, "revision": {"0"}, "reviewer_list_version": {"1"}, "synthesis_model": {"gpt-5.6-luna"}, "synthesis_reasoning": {"low"}}
	for i := 0; i < 20; i++ {
		id := fmt.Sprintf("opus-%02d", i)
		form.Add("reviewer_order", id)
		form.Set(id+"_provider", "claude")
		form.Set(id+"_label", fmt.Sprintf("Opus comparison %d with independent high reasoning and medium native review intensity", i))
		form.Set(id+"_enabled", "on")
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
	if len(items) != 20 || !items[19].Enabled || items[1].Reasoning != "high" || items[1].ReviewIntensity != "low" || items[0].ReviewIntensity != "medium" {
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

func TestChangingDefaultListPreservesLegacyRepositoryCustomization(t *testing.T) {
	d := reviewsettings.Empty()
	custom := d.Defaults.Reviewers["claude"]
	custom.Model = "opus"
	d.Repositories["42"] = reviewsettings.Override{Name: "acme/widget", Reviewers: map[string]reviewsettings.Reviewer{"claude": custom}}
	if err := d.SetReviewerInstances([]reviewsettings.Instance{}); err != nil {
		t.Fatal(err)
	}
	snapshot, err := d.Resolve(42)
	if err != nil {
		t.Fatal(err)
	}
	item, ok := snapshot.Settings.FindInstance("claude")
	if !ok || item.Model != "opus" || len(snapshot.Settings.ReviewerInstances()) != 4 {
		t.Fatal("repository override changed", snapshot)
	}
	inherited, err := d.Resolve(43)
	if err != nil || len(inherited.Settings.ReviewerInstances()) != 0 {
		t.Fatal("fully inherited repository did not track defaults", err)
	}
}
