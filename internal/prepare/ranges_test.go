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

func TestPreparationUsesPerProviderCoverageAndFullPostableDiff(t *testing.T) {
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
	a := reviewprogress.Admission{RunID: "abcdefghijklmnop", Ordinal: 2, Head: head, Base: base, Coverage: map[string]reviewprogress.Coverage{"codex": {Head: previous, Base: base, Fingerprint: reviewprogress.Fingerprint(nil, "codex")}}}
	req := Request{Owner: "acme", Name: "widget", PullNumber: 1, Providers: []string{"codex", "claude"}, RunID: a.RunID, WorkDir: work}
	result, err := Prepare(context.Background(), req, Deps{Run: githubStub(t, base, head), RemoteURL: func(string, string) string { return dir }, Admit: func(context.Context, int64, int, string, string) (reviewprogress.Admission, error) { return a, nil }})
	if err != nil {
		t.Fatal(err)
	}
	if result.Manifest.ReviewBase("codex") != previous || result.Manifest.ReviewBase("claude") != base {
		t.Fatalf("ranges %+v", result.Manifest.ReviewRanges)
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
	for _, mutate := range []func(*Manifest){
		func(m *Manifest) { r := m.ReviewRanges["codex"]; r.BaseCommit = base; m.ReviewRanges["codex"] = r },
		func(m *Manifest) {
			delete(m.ReviewRanges, "claude")
			m.ReviewRanges["grok"] = ReviewRange{Scope: "full", BaseCommit: base, Reason: "unselected"}
		},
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
	legacy.ReviewRanges = nil
	if err := ValidateStandaloneManifest(legacy); err != nil || legacy.ReviewBase("codex") != base {
		t.Fatalf("legacy full review rejected: %v", err)
	}
	// Admission wins over a later API head; checkout still materializes the frozen SHA.
	req.WorkDir = t.TempDir()
	a.Head = previous
	a.Coverage = nil
	frozen, err := Prepare(context.Background(), req, Deps{Run: githubStub(t, base, head), RemoteURL: func(string, string) string { return dir }, Admit: func(context.Context, int64, int, string, string) (reviewprogress.Admission, error) { return a, nil }})
	if err != nil || frozen.HeadCommit != previous {
		t.Fatalf("pinned preparation %s %v", frozen.HeadCommit, err)
	}
}

func TestClaudeDefaultIntensitySavePreservesHistoricalIncrementalCoverage(t *testing.T) {
	dir, base, previous := localRepo(t)
	if err := gitAt(dir, "commit", "--allow-empty", "-m", "followup"); err != nil {
		t.Fatal(err)
	}
	head, err := gitOutput(dir, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	// Frozen pre-field fingerprint of {"model":"opus","reasoning":"high"}.
	// Do not derive historical evidence with the function under test.
	const legacyFingerprint = "f1e3355c833c4f94330f9d70a199fe9671493f8308b9da9a6ad6ef22ff49205e"
	for _, tc := range []struct{ name, reasoning, intensity, scope string }{
		{"legacy omitted", "high", "", "incremental"},
		{"saved explicit default", "high", "medium", "incremental"},
		{"lower intensity", "high", "low", "full"},
		{"higher intensity", "high", "high", "full"},
		{"different reasoning", "low", "medium", "full"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			snapshot, err := reviewsettings.Empty().Resolve(1)
			if err != nil {
				t.Fatal(err)
			}
			claude := snapshot.Settings.Reviewers["claude"]
			claude.Model, claude.Reasoning, claude.ReviewIntensity = "opus", tc.reasoning, tc.intensity
			snapshot.Settings.Reviewers["claude"] = claude
			a := reviewprogress.Admission{RunID: "abcdefghijklmnop", Ordinal: 2, Head: head, Base: base, Coverage: map[string]reviewprogress.Coverage{"claude": {Head: previous, Base: base, Fingerprint: legacyFingerprint}}}
			req := Request{Owner: "acme", Name: "widget", PullNumber: 1, Providers: []string{"claude"}, RunID: a.RunID, WorkDir: t.TempDir(), Settings: &snapshot}
			result, err := Prepare(context.Background(), req, Deps{Run: githubStub(t, base, head), RemoteURL: func(string, string) string { return dir }, Admit: func(context.Context, int64, int, string, string) (reviewprogress.Admission, error) { return a, nil }})
			if err != nil {
				t.Fatal(err)
			}
			r := result.Manifest.ReviewRanges["claude"]
			wantBase := previous
			if tc.scope == "full" {
				wantBase = base
			}
			if r.Scope != tc.scope || r.BaseCommit != wantBase {
				t.Fatalf("unchanged controls lost coverage or changed controls reused it: %+v", r)
			}
			if err := ValidateStandaloneManifest(result.Manifest); err != nil {
				t.Fatal(err)
			}
			if snapshot.Settings.Reviewers["claude"].ReviewIntensity != tc.intensity {
				t.Fatal("fingerprinting mutated saved settings")
			}
		})
	}
}

func TestRangesFallBackForChangedHistoryAndSettings(t *testing.T) {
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
		c      reviewprogress.Coverage
		reason string
	}{
		{"ancestor", reviewprogress.Coverage{Head: base, Base: base, Fingerprint: reviewprogress.Fingerprint(nil, "codex")}, "changes since successful provider review"},
		{"same head", reviewprogress.Coverage{Head: head, Base: base, Fingerprint: reviewprogress.Fingerprint(nil, "codex")}, "same head already reviewed"},
		{"base changed", reviewprogress.Coverage{Head: base, Base: head, Fingerprint: reviewprogress.Fingerprint(nil, "codex")}, "PR base changed"},
		{"settings changed", reviewprogress.Coverage{Head: base, Base: base, Fingerprint: "old"}, "reviewer settings changed"},
		{"non ancestor", reviewprogress.Coverage{Head: divergent, Base: base, Fingerprint: reviewprogress.Fingerprint(nil, "codex")}, "prior reviewed commit is not an ancestor of this head"},
		{"missing", reviewprogress.Coverage{Head: strings.Repeat("a", 40), Base: base, Fingerprint: reviewprogress.Fingerprint(nil, "codex")}, "prior reviewed commit is absent from current history"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := Request{Providers: []string{"codex"}, Admission: &reviewprogress.Admission{Coverage: map[string]reviewprogress.Coverage{"codex": tc.c}}}
			ranges, err := reviewRanges(context.Background(), Deps{}.defaults(), req, resolvedPR{BaseCommit: base, HeadCommit: head}, dir)
			if err != nil {
				t.Fatal(err)
			}
			if ranges["codex"].Reason != tc.reason {
				t.Fatalf("range %+v", ranges["codex"])
			}
			if tc.name != "ancestor" && ranges["codex"].Scope != "full" {
				t.Fatal("unsafe incremental range")
			}
		})
	}
}
