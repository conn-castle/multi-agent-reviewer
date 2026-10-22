package management

import (
	"context"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

func TestFollowupFormSavesZeroAndRestoresInheritance(t *testing.T) {
	f := newFixture(t)
	store := &settingsMemory{doc: reviewsettings.Empty()}
	f.h.Settings = store
	f.h.Readiness = func(context.Context) (InstallationStatus, error) {
		return InstallationStatus{Repositories: []Repository{{ID: 42, Name: "acme/widget"}}, Total: 1}, nil
	}
	cookie := f.login(t)
	page := f.request("GET", "/settings?repository=42", nil, cookie)
	if page.Code != 200 || !strings.Contains(page.Body.String(), "2 follow-ups: 3 automatic reviews") {
		t.Fatal("default follow-up wording missing", page.Code)
	}
	form := blockSettingsForm(csrf(t, page), 0, store.doc.Defaults)
	form.Del("followups_inherit")
	form.Set("automatic_followups", "0")

	response := f.request("POST", "/settings", form, cookie)
	if response.Code != 303 {
		t.Fatal(response.Code, response.Body.String())
	}
	snapshot, err := store.doc.Resolve(42)
	if err != nil || snapshot.Settings.FollowupLimit() != 0 {
		t.Fatalf("zero not saved: %+v %v", snapshot, err)
	}
	form.Set("revision", "1")
	form.Set("automatic_followups", "-1")
	response = f.request("POST", "/settings", form, cookie)
	if response.Code != 400 || store.saves != 1 || !strings.Contains(response.Body.String(), `value="-1"`) {
		t.Fatal("invalid limit not rejected with draft preserved", response.Code, store.saves)
	}
	form.Set("followups_inherit", "on")
	form.Del("automatic_followups") // browser disables inherited fields
	response = f.request("POST", "/settings", form, cookie)
	if response.Code != 303 {
		t.Fatal(response.Code, response.Body.String())
	}
	if _, ok := store.doc.Repositories["42"]; ok {
		t.Fatal("empty override retained")
	}
	snapshot, err = store.doc.Resolve(42)
	if err != nil || snapshot.Settings.FollowupLimit() != 2 {
		t.Fatalf("inheritance not restored: %+v %v", snapshot, err)
	}
}
