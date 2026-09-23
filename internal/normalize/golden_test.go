package normalize

import "testing"

func TestLocationCorrectionRequiresUniqueSameFileEvidence(t *testing.T) {
	diff := []byte("diff --git a/review.go b/review.go\n--- a/review.go\n+++ b/review.go\n@@ -46 +46 @@\n-old()\n+selection, err := runSelection(manifest, provider)\n")
	m, err := ParseMembership(diff)
	if err != nil {
		t.Fatal(err)
	}
	f := SourceFinding{Text: "`runSelection` moved below the failure path.", Comment: "### Selection runs too late\n\n`runSelection` moved below the failure path.", Path: "review.go", Line: 98, Side: SideRight, Quote: "runSelection"}
	resolveFinding(&f, diff, m)
	if f.Resolved == nil || f.Resolved.Line != 46 || f.Line != 98 {
		t.Fatal("source location was not preserved separately from verified correction")
	}
	f.Side = ""
	f.Resolved = nil
	resolveFinding(&f, diff, m)
	if f.Resolved == nil || f.Resolved.Side != SideRight || f.Side != "" {
		t.Fatal("missing native side was not preserved with independently verified anchor")
	}
	f.Quote = ""
	f.Resolved = nil
	resolveFinding(&f, diff, m)
	if f.Resolved != nil {
		t.Fatal("guessed a publication side without code evidence")
	}
	f.Path = "unrelated.go"
	f.Resolved = nil
	resolveFinding(&f, diff, m)
	if f.Resolved != nil {
		t.Fatal("borrowed another file's anchor")
	}
}

func TestHostedLocationsPreserveSourceMetadataAndMapOnlyKnownRoots(t *testing.T) {
	diff := []byte("diff --git a/file.go b/file.go\n--- a/file.go\n+++ b/file.go\n@@ -1 +1 @@\n-old()\n+new()\n")
	m, err := ParseMembership(diff)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/work/checkout/file.go", "/checkout/file.go", "/other/file.go", "/work/checkout/../secret", "file.go"} {
		text := "A complete original comment at " + path
		comment := "### Normalized comment\n\nAbout " + path
		f := SourceFinding{Text: text, Comment: comment, Path: path, Line: 1, Side: SideRight}
		resolveFinding(&f, diff, m)
		if f.Path != path || f.Text != text || f.Comment != comment {
			t.Fatal("source location, original text or comment was rewritten")
		}
		wantInline := path == "/work/checkout/file.go" || path == "/checkout/file.go" || path == "file.go"
		if (f.Resolved != nil) != wantInline {
			t.Fatalf("incorrect location mapping for %s", path)
		}
		if f.Resolved != nil && f.Resolved.Path != "file.go" {
			t.Fatal("non-repository publication path")
		}
	}
}
