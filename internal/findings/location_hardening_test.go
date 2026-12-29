package findings

import (
	"strings"
	"testing"
)

func TestLocationCorrectsPostableAnchorOnlyWithExactCode(t *testing.T) {
	diff := []byte("diff --git a/b/file.go b/b/file.go\n--- a/b/file.go\n+++ b/b/file.go\n@@ -1,2 +1,2 @@\n-old\n-old2\n+first()\n+second()\n")
	m, err := ParseMembership(diff)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		quote string
		want  int
	}{{"second()", 2}, {"second", 1}} {
		f := SourceFinding{Path: "./b/file.go", Line: 1, Side: SideRight, Quote: tc.quote, Text: "Inspect " + tc.quote}
		resolveFinding(&f, diff, m)
		if f.Resolved == nil || f.Resolved.Path != "b/file.go" || f.Resolved.Line != tc.want {
			t.Fatalf("%q resolved to %+v", tc.quote, f.Resolved)
		}
		if f.Path != "./b/file.go" || f.Line != 1 {
			t.Fatal("native location was overwritten")
		}
		if strings.Contains(f.Placement, "checkout root") || !strings.Contains(f.Placement, "leading ./") {
			t.Fatal("incorrect prefix provenance")
		}
	}
}

func TestWeakCommentAndGenericSymbolsDoNotInventAnchors(t *testing.T) {
	for _, tc := range []struct{ line, quote string }{{"// processWidget()", "processWidget"}, {"# processWidget()", "processWidget"}, {"-- processWidget()", "processWidget"}, {"* processWidget()", "processWidget"}, {"/* processWidget() */", "processWidget"}, {"return New()", "New"}, {"return err.Error()", "Error"}, {"object.processWidget()", "processWidget()"}} {
		if quoteMatches(tc.line, tc.quote, symbolCallPattern(tc.quote), true) {
			t.Fatalf("weak quote %q matched %q", tc.quote, tc.line)
		}
	}
}

func TestSymbolQuotesMatchCodeThatStartsWithStarOrDecrement(t *testing.T) {
	for _, tc := range []struct{ line, quote string }{{"*out = processWidget()", "processWidget"}, {"--counter; processWidget()", "processWidget"}} {
		if !quoteMatches(tc.line, tc.quote, symbolCallPattern(tc.quote), true) {
			t.Fatalf("code quote %q missed %q", tc.quote, tc.line)
		}
	}
}

func TestSymbolQuotesMatchPreprocessorDirectives(t *testing.T) {
	for _, tc := range []struct{ line, quote string }{{"#define processWidget(", "processWidget"}, {"#include processWidget()", "processWidget"}} {
		if !quoteMatches(tc.line, tc.quote, symbolCallPattern(tc.quote), true) {
			t.Fatalf("preprocessor quote %q missed %q", tc.quote, tc.line)
		}
	}
	if quoteMatches("# processWidget()", "processWidget", symbolCallPattern("processWidget"), true) {
		t.Fatal("hash comment was treated as code")
	}
	if quoteMatches("# error handling around processWidget() is wrong", "processWidget", symbolCallPattern("processWidget"), true) {
		t.Fatal("hash comment starting with a directive word was treated as code")
	}
}
