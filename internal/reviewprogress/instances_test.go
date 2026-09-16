package reviewprogress

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
	"testing"
)

func TestRepresentationChangePreservesReleasedCoverageFingerprints(t *testing.T) {
	d := reviewsettings.Empty()
	historical := map[string]string{}
	for provider, item := range d.Defaults.Reviewers {
		selection := item.Selection
		if provider == "claude" {
			selection.ReviewIntensity = ""
		}
		raw, _ := json.Marshal(selection)
		historical[provider] = fmt.Sprintf("%x", sha256.Sum256(raw))
	}
	if err := d.SetReviewerInstances(d.Defaults.ReviewerInstances()); err != nil {
		t.Fatal(err)
	}
	snapshot, err := d.Resolve(42)
	if err != nil {
		t.Fatal(err)
	}
	for provider, want := range historical {
		if got := Fingerprint(&snapshot, provider); got != want {
			t.Fatalf("%s checkpoint changed: %s != %s", provider, got, want)
		}
	}
	for i := range snapshot.Settings.Instances {
		if snapshot.Settings.Instances[i].Provider == "claude" {
			snapshot.Settings.Instances[i].ReviewIntensity = "low"
		}
	}
	if Fingerprint(&snapshot, "claude") == historical["claude"] {
		t.Fatal("real configuration change reused coverage")
	}
}
