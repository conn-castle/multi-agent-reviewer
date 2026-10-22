package prepare

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

func TestPreparationUsesCommonCheckpointAndFullPostableDiff(t *testing.T) {
	dir, base, previous := localRepo(t)
	if err := os.WriteFile(filepath.Join(dir, "new.txt"), []byte("delta\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := gitAt(dir, "add", "new.txt"); err != nil {
		t.Fatal(err)
	}
	if err := gitAt(dir, "commit", "-m", "followup"); err != nil {
		t.Fatal(err)
	}
	head, err := gitOutput(dir, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	a := reviewprogress.Admission{RunID: "abcdefghijklmnop", Ordinal: 2, Head: head, Base: base, Checkpoint: &reviewprogress.Checkpoint{Head: previous, Base: base}}
	req := Request{Owner: "acme", Name: "widget", PullNumber: 1, ReviewerIDs: []string{"codex", "claude"}, RunID: a.RunID, Admission: &a, WorkDir: work}
	result, err := Prepare(context.Background(), req, Deps{Run: githubStub(t, base, head), RemoteURL: func(string, string) string { return dir }})
	if err != nil {
		t.Fatal(err)
	}
	if result.Manifest.ReviewBase() != previous {
		t.Fatalf("ranges %+v", result.Manifest.ReviewRange)
	}
	diff, err := os.ReadFile(filepath.Join(work, "diff.patch"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(diff), "README") || !strings.Contains(string(diff), "new.txt") {
		t.Fatalf("publication diff lost full PR: %s", diff)
	}
	if err := ValidateStandaloneManifest(result.Manifest); err != nil {
		t.Fatal(err)
	}
	rawManifest, err := json.Marshal(result.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawManifest), "selected_providers") || strings.Contains(string(rawManifest), "review_ranges") || strings.Contains(string(rawManifest), "fingerprint") || strings.Contains(string(rawManifest), "coverage") {
		t.Fatalf("new manifest repeats obsolete per-provider state: %s", rawManifest)
	}
	var wire struct {
		Schema    string                    `json:"schema_version"`
		Reviewers []string                  `json:"selected_reviewers"`
		Range     *ReviewRange              `json:"review_range"`
		Admission *reviewprogress.Admission `json:"admission"`
	}
	if err := json.Unmarshal(rawManifest, &wire); err != nil {
		t.Fatal(err)
	}
	if wire.Schema != "run-manifest.v2" || strings.Join(wire.Reviewers, ",") != "codex,claude" || wire.Range == nil || wire.Range.BaseCommit != previous || wire.Admission == nil || wire.Admission.Checkpoint == nil || wire.Admission.Checkpoint.Head != previous {
		t.Fatalf("new manifest omitted shared selection or checkpoint: %s", rawManifest)
	}
	oldVersion := result.Manifest
	oldVersion.SchemaVersion = "run-manifest.v1"
	if err := ValidateStandaloneManifest(oldVersion); err == nil {
		t.Fatal("incompatible v1 manifest silently accepted as v2")
	}
	for _, mutate := range []func(*Manifest){
		func(m *Manifest) { m.ReviewRange.BaseCommit = base },
		func(m *Manifest) { m.ReviewRange = nil },
		func(m *Manifest) { m.Admission.Head = base },
	} {
		var changed Manifest
		raw, _ := json.Marshal(result.Manifest)
		if err := json.Unmarshal(raw, &changed); err != nil {
			t.Fatal(err)
		}
		mutate(&changed)
		if err := ValidateStandaloneManifest(changed); err == nil {
			t.Fatal("tampered coverage manifest accepted")
		}
	}
	legacy := result.Manifest
	legacy.Admission = nil
	legacy.ReviewRange = nil
	if err := ValidateStandaloneManifest(legacy); err != nil || legacy.ReviewBase() != base {
		t.Fatalf("legacy full review rejected: %v", err)
	}
	// Admission wins over a later API head; checkout still materializes the frozen SHA.
	req.WorkDir = t.TempDir()
	a.Head = previous
	a.Checkpoint = nil
	frozen, err := Prepare(context.Background(), req, Deps{Run: githubStub(t, base, head), RemoteURL: func(string, string) string { return dir }})
	if err != nil || frozen.HeadCommit != previous {
		t.Fatalf("pinned preparation %s %v", frozen.HeadCommit, err)
	}
	if frozen.Manifest.ReviewRange.Reason != "no shared review checkpoint for this PR" {
		t.Fatalf("initial scope must describe prior history, not current reviewer results: %+v", frozen.Manifest.ReviewRange)
	}
}

func TestSettingsChangesAndNewReviewerKeepCommonCheckpoint(t *testing.T) {
	dir, base, previous := localRepo(t)
	if err := gitAt(dir, "commit", "--allow-empty", "-m", "followup"); err != nil {
		t.Fatal(err)
	}
	head, err := gitOutput(dir, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, reasoning, intensity, scope string }{
		{"legacy omitted", "high", "", "incremental"},
		{"saved explicit default", "high", "medium", "incremental"},
		{"lower intensity", "high", "low", "incremental"},
		{"higher intensity", "high", "high", "incremental"},
		{"different reasoning", "low", "medium", "incremental"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snapshot, err := reviewsettings.Empty().Resolve(1)
			if err != nil {
				t.Fatal(err)
			}
			claude := snapshot.Settings.Instances[providerIndex("claude")].Reviewer
			claude.Model, claude.Reasoning, claude.ReviewIntensity = "opus", tc.reasoning, tc.intensity
			snapshot.Settings.Instances[providerIndex("claude")].Reviewer = claude
			snapshot.Settings.Instances = []reviewsettings.Instance{{ID: "new-reviewer", Label: "New reviewer", Provider: "claude", Reviewer: claude}}

			a := reviewprogress.Admission{RunID: "abcdefghijklmnop", Ordinal: 2, Head: head, Base: base, Checkpoint: &reviewprogress.Checkpoint{Head: previous, Base: base}}
			req := Request{Owner: "acme", Name: "widget", PullNumber: 1, ReviewerIDs: []string{"new-reviewer"}, RunID: a.RunID, Admission: &a, WorkDir: t.TempDir(), Settings: &snapshot}
			result, err := Prepare(context.Background(), req, Deps{Run: githubStub(t, base, head), RemoteURL: func(string, string) string { return dir }})
			if err != nil {
				t.Fatal(err)
			}
			r := result.Manifest.ReviewRange
			wantBase := previous
			if tc.scope == "full" {
				wantBase = base
			}
			if r.Scope != tc.scope || r.BaseCommit != wantBase {
				t.Fatalf("settings or new reviewer lost shared baseline: %+v", r)
			}
			if err := ValidateStandaloneManifest(result.Manifest); err != nil {
				t.Fatal(err)
			}
			if snapshot.Settings.Instances[0].ReviewIntensity != tc.intensity {
				t.Fatal("preparation mutated saved settings")
			}
		})
	}
}

func TestRangesFallBackForChangedHistory(t *testing.T) {
	dir, base, head := localRepo(t)
	// Create a divergent head whose old sibling remains locally available.
	if err := gitAt(dir, "checkout", "--detach", base); err != nil {
		t.Fatal(err)
	}
	if err := gitAt(dir, "commit", "--allow-empty", "-m", "diverged"); err != nil {
		t.Fatal(err)
	}
	divergent, err := gitOutput(dir, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		c      reviewprogress.Checkpoint
		reason string
	}{
		{"ancestor", reviewprogress.Checkpoint{Head: base, Base: base}, "changes since the shared review checkpoint"},
		{"same head", reviewprogress.Checkpoint{Head: head, Base: base}, "same head already reviewed"},
		{"base changed", reviewprogress.Checkpoint{Head: base, Base: head}, "PR base changed"},
		{"non ancestor", reviewprogress.Checkpoint{Head: divergent, Base: base}, "prior reviewed commit is not an ancestor of this head"},
		{"missing", reviewprogress.Checkpoint{Head: strings.Repeat("a", 40), Base: base}, "prior reviewed commit is absent from current history"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := Request{ReviewerIDs: []string{"codex"}, Admission: &reviewprogress.Admission{Checkpoint: &tc.c}}
			ranges, err := reviewRange(context.Background(), Deps{}.defaults(), req, resolvedPR{BaseCommit: base, HeadCommit: head}, dir)
			if err != nil {
				t.Fatal(err)
			}
			if ranges.Reason != tc.reason {
				t.Fatalf("range %+v", ranges)
			}
			if tc.name != "ancestor" && ranges.Scope != "full" {
				t.Fatal("unsafe incremental range")
			}
		})
	}
}
