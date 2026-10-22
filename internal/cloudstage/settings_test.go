package cloudstage

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
)

func TestConfiguredRunRetainsReviewerAndSeparateSynthesisSelection(t *testing.T) {
	ctx := context.Background()
	work := t.TempDir()
	for _, rel := range []string{"checkout.tar.gz", "diff.patch"} {
		body := []byte("content")
		if rel == "diff.patch" {
			body = []byte("diff --git a/README b/README\nindex 1111111..2222222 100644\n--- a/README\n+++ b/README\n@@ -1 +1 @@\n-old\n+new\n")
		}
		if err := os.WriteFile(filepath.Join(work, rel), body, 0600); err != nil {
			t.Fatal(err)
		}
	}
	const run = "abcdefghijklmnop"
	const attempt = "codexattempt0001"
	const norm = "normalattempt001"
	req := PrepareRequest{RunID: run, PullNumber: 1, Providers: []ProviderWork{{Provider: "codex", ProviderAttemptID: attempt}}}
	result, err := fixturePrepared(req, work, "acme", "widget", strings.Repeat("a", 40), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	d := reviewsettings.Empty()
	d.Revision = 7
	d.Defaults.Instances[providerIndex("codex")].Reviewer = reviewsettings.Reviewer{Enabled: true, Selection: reviewsettings.Selection{Model: "review-model", Reasoning: "high"}}
	d.Defaults.Normalization = &reviewsettings.AgentSelection{Agent: "codex", Selection: reviewsettings.Selection{Model: "synthesis-model", Reasoning: "medium"}}
	d.Defaults.Combination = &reviewsettings.AgentSelection{Agent: "codex", Selection: reviewsettings.Selection{Model: "synthesis-model", Reasoning: "medium"}}
	snapshot, err := d.Resolve(1)
	if err != nil {
		t.Fatal(err)
	}
	result.Manifest.Settings = &snapshot
	if err = prepare.ValidateStandaloneManifest(result.Manifest); err != nil {
		t.Fatal(err)
	}
	store := &memStore{objects: map[string][]byte{}}
	raw, _ := json.Marshal(result.Manifest)
	put(store, "runs/"+run+"/run-manifest.json", raw)
	for _, rel := range []string{"checkout.tar.gz", "diff.patch"} {
		body, err := os.ReadFile(filepath.Join(work, rel))
		if err != nil {
			t.Fatal(err)
		}
		put(store, "runs/"+run+"/"+rel, body)
	}
	// Change current configuration after admission; the run must not read it again.
	d.Defaults.Normalization.Model = "later-default"
	raw, _ = json.Marshal(ReviewRequest{RunID: run, Bucket: "mar-dev-bucket", Provider: "codex", ProviderAttemptID: attempt, Fixture: true})
	out, err := Review(ctx, raw, Host{Store: store})
	if err != nil || out.Status != StatusRecorded {
		t.Fatal(out, err)
	}
	var provider manifests.ProviderAttempt
	if err = json.Unmarshal(store.objects["runs/"+run+"/providers/codex/review/"+attempt+"/manifest.json"], &provider); err != nil {
		t.Fatal(err)
	}
	if provider.Model != "review-model" || provider.Reasoning != "high" {
		t.Fatal(provider)
	}
	raw, _ = json.Marshal(ExtractRequest{RunID: run, Bucket: "mar-dev-bucket", Provider: "codex", ProviderAttemptID: attempt, NormalizationAttemptID: norm, Fixture: true})
	if out, err = Extract(ctx, raw, Host{Store: store}); err != nil || out.Classification != "success" {
		t.Fatal(out, err)
	}
	raw, _ = json.Marshal(NormalizeRequest{RunID: run, Bucket: "mar-dev-bucket", NormalizationAttemptID: norm, Providers: req.Providers, Fixture: true})
	out, err = Normalize(ctx, raw, Host{Store: store, Schemas: func() (normalize.OperationSchemas, error) {
		return normalize.LoadOperationSchemas(filepath.Join("..", "..", "schemas"))
	}})
	if err != nil || out.Status != StatusRecorded || out.Classification != "success" {
		t.Fatal(out, err)
	}
	var normalized manifests.NormalizationAttempt
	if err = json.Unmarshal(store.objects["runs/"+run+"/normalization/"+norm+"/manifest.json"], &normalized); err != nil {
		t.Fatal(err)
	}
	if normalized.Model != "synthesis-model" || normalized.Reasoning != "medium" {
		t.Fatal(normalized)
	}
	loaded, err := stage.LoadRunManifest(ctx, store, "mar-dev-bucket", run)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = runSelection(loaded.Manifest, "grok"); err == nil {
		t.Fatal("unselected reviewer accepted")
	}
}

func TestHostedSelectionPreservesIndependentClaudeControls(t *testing.T) {
	d := reviewsettings.Empty()
	claude := d.Defaults.Instances[providerIndex("claude")].Reviewer
	claude.Model, claude.Reasoning, claude.ReviewIntensity = "opus", "high", "low"
	d.Defaults.Instances[providerIndex("claude")].Reviewer = claude
	snapshot, err := d.Resolve(42)
	if err != nil {
		t.Fatal(err)
	}
	manifest := prepare.Manifest{SelectedReviewers: []string{"claude"}, Settings: &snapshot}
	raw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	var retained prepare.Manifest
	if err := json.Unmarshal(raw, &retained); err != nil {
		t.Fatal(err)
	}
	selection, err := runSelection(retained, "claude")
	if err != nil || selection.Model != "opus" || selection.Reasoning != "high" || selection.ReviewIntensity != "low" {
		t.Fatalf("snapshot lost controls: %+v %v", selection, err)
	}
}
