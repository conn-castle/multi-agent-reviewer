package cloudstage

import (
	"bytes"
	"context"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
)

func TestFixtureCanonicalReviewUsesCurrentSchema(t *testing.T) {
	got, err := fixtureCanonicalReview()
	if err != nil {
		t.Fatal(err)
	}
	revalidated, err := normalize.Revalidate(got.Canonical)
	if err != nil {
		t.Fatal(err)
	}
	if revalidated.FileComments == nil {
		t.Fatal("canonical fixture omitted file_comments")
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
