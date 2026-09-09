package normalize

import (
	"os"
	"strings"
	"testing"
)

// These are the actual retained PR22 native outputs. This tests source
// accounting/rendering against independently known findings; live extraction
// quality is evaluated separately, not inferred from this host-only test.
func TestPR22NativeFindingInventoryKeepsOrphanOverrideAndGeneralAttribution(t *testing.T) {
	var all []SourceFinding
	for _, provider := range []string{"grok", "claude"} {
		body, err := os.ReadFile("testdata/pr22-" + provider + ".txt")
		if err != nil {
			t.Fatal(err)
		}
		var segments []SourceSegment
		if provider == "grok" {
			parts := strings.SplitAfter(string(body), "## Findings\n\n")
			if len(parts) != 2 {
				t.Fatal("golden source changed")
			}
			segments = append(segments, SourceSegment{Text: parts[0], Kind: "context", Reason: "Native introduction and findings heading."})
			sections := strings.Split(parts[1], "\n### ")
			for i, text := range sections {
				if i > 0 {
					text = "\n### " + text
				}
				segments = append(segments, SourceSegment{Text: text, Kind: "finding"})
			}
		} else {
			start := strings.Index(string(body), "- `internal/hosted/")
			end := strings.Index(string(body), "\n\n**Verified as correct")
			segments = append(segments, SourceSegment{Text: string(body[:start]), Kind: "context", Reason: "Scope summary and heading."})
			parts := strings.Split(string(body[start:end]), "\n- ")
			for i, text := range parts {
				if i > 0 {
					text = "\n- " + text
				}
				segments = append(segments, SourceSegment{Text: text, Kind: "finding"})
			}
			segments = append(segments, SourceSegment{Text: string(body[end:]), Kind: "context", Reason: "Explicitly verified-as-correct checks, not findings."})
		}
		findings, err := sourceFindings(ProviderSource{Provider: provider, Model: "requested-model", Attempt: "historical-pr22", Body: body}, segments)
		if err != nil {
			t.Fatal(err)
		}
		want := 3
		if provider == "claude" {
			want = 4
		}
		if len(findings) != want {
			t.Fatalf("%s expected %d findings; got %d", provider, want, len(findings))
		}
		for i := range findings {
			findings[i].Placement = "original source location requires verification"
		}
		all = append(all, findings...)
	}
	g := Grouping{Event: EventRequestChanges, OverallMarkdown: "Retained source findings."}
	for _, f := range all {
		g.Groups = append(g.Groups, FindingGroup{Members: []string{f.ID}, Representative: f.ID, Rationale: "Historical source kept distinct."})
	}
	r, err := renderGroups(all, g, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"Uninstalled-repo overrides are stuck", "Ready` still ANDs every provider", "runSelection", "Grok · requested-model (primary)", "Claude · requested-model (primary)"} {
		if !strings.Contains(r.OverallMarkdown, text) {
			t.Fatalf("historical finding lost: %s", text)
		}
	}
}

func TestLocationCorrectionRequiresUniqueSameFileEvidence(t *testing.T) {
	diff := []byte("diff --git a/review.go b/review.go\n--- a/review.go\n+++ b/review.go\n@@ -46 +46 @@\n-old()\n+selection, err := runSelection(manifest, provider)\n")
	m, err := ParseMembership(diff)
	if err != nil {
		t.Fatal(err)
	}
	f := SourceFinding{SourceSegment: SourceSegment{Text: "`runSelection` moved below the failure path.", Path: "review.go", Line: 98, Side: SideRight, Quote: "runSelection"}}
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
		fs, err := sourceFindings(ProviderSource{Provider: "codex", Body: []byte(text)}, []SourceSegment{{Text: text, Kind: "finding", Path: path, Line: 1, Side: SideRight}})
		if err != nil || len(fs) != 1 {
			t.Fatalf("location erased native finding: %v", err)
		}
		resolveFinding(&fs[0], diff, m)
		if fs[0].Path != path || fs[0].Text != text {
			t.Fatal("source location or comment was rewritten")
		}
		wantInline := path == "/work/checkout/file.go" || path == "/checkout/file.go" || path == "file.go"
		if (fs[0].Resolved != nil) != wantInline {
			t.Fatalf("incorrect location mapping for %s", path)
		}
		if fs[0].Resolved != nil && fs[0].Resolved.Path != "file.go" {
			t.Fatal("non-repository publication path")
		}
	}
}
