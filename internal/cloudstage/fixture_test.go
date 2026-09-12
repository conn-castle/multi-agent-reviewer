package cloudstage

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

func TestFixtureReviewRejectsLaunchFailedProductOutcome(t *testing.T) {
	out, err := Review(context.Background(), []byte(`{"run_id":"abcdefghijklmnop","bucket":"mar-dev-bucket","provider":"codex","provider_attempt_id":"codexattempt0001","fixture":true,"product_outcome":"launch_failed"}`), Host{})
	if err == nil || out.Classification == string(reviewer.Success) {
		t.Fatalf("launch_failed fixture was treated as container success: %+v %v", out, err)
	}
	if !strings.Contains(err.Error(), "must not reach the review container") {
		t.Fatalf("wrong rejection: %v", err)
	}
}

func TestFixtureCanonicalReviewUsesCurrentSchema(t *testing.T) {
	got, err := fixtureCanonicalReview()
	if err != nil {
		t.Fatal(err)
	}
	revalidated, err := normalize.Revalidate(got.Canonical)
	if err != nil {
		t.Fatal(err)
	}
	if revalidated.InlineComments == nil {
		t.Fatal("canonical fixture omitted inline_comments")
	}
	if !bytes.HasSuffix(got.Canonical, []byte("\n")) || !bytes.Contains(got.Canonical, []byte("\n  ")) {
		t.Fatalf("canonical encoding missing: %s", got.Canonical)
	}
	if revalidated.OverallMarkdown != "fixture review" || revalidated.Event != normalize.EventComment {
		t.Fatalf("%+v", revalidated)
	}
}

func TestInitFixtureRepoHonorsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := initFixtureRepo(ctx, t.TempDir()); err == nil {
		t.Fatal("canceled context started git")
	}
}

func TestFixturePreparedUsesExportedRunManifestSchema(t *testing.T) {
	workDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(workDir, "context"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"checkout.tar.gz", "diff.patch", "context/README.md"} {
		if err := os.WriteFile(filepath.Join(workDir, filepath.FromSlash(rel)), []byte("content"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	head := strings.Repeat("a", 40)
	runID, err := artifacts.NewID()
	if err != nil {
		t.Fatal(err)
	}
	attemptID, err := artifacts.NewID()
	if err != nil {
		t.Fatal(err)
	}
	req := PrepareRequest{
		RunID:      runID,
		PullNumber: 1,
		Providers: []ProviderWork{
			{Provider: "codex", ProviderAttemptID: attemptID},
		},
	}
	res, err := fixturePrepared(req, workDir, "acme", "widget", head, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if res.Manifest.SchemaVersion != prepare.RunManifestSchema {
		t.Fatalf("SchemaVersion=%q want %q", res.Manifest.SchemaVersion, prepare.RunManifestSchema)
	}
	if err := prepare.ValidateStandaloneManifest(res.Manifest); err != nil {
		t.Fatalf("ValidateStandaloneManifest=%v", err)
	}
}
