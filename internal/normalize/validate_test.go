package normalize

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

const sampleDiff = `diff --git a/file.go b/file.go
--- a/file.go
+++ b/file.go
@@ -1,3 +1,3 @@
 context
-deleted
+added
 context
`

func TestRevalidateRequiresCanonicalBytesAndValidLocations(t *testing.T) {
	raw := []byte(`{
  "overall_markdown": "Needs a small fix.",
  "event": "REQUEST_CHANGES",
  "inline_comments": [
    {"body": "Valid addition note.", "path": "file.go", "line": 2, "side": "RIGHT"}
  ]
}`)
	canonical, err := Canonicalize(raw, []byte(sampleDiff))
	if err != nil {
		t.Fatal(err)
	}
	got, err := Revalidate(canonical.Canonical, []byte(sampleDiff))
	if err != nil {
		t.Fatal(err)
	}
	if got.Event != EventRequestChanges || len(got.InlineComments) != 1 {
		t.Fatalf("%+v", got)
	}
	relocated, err := Canonicalize([]byte(`{"overall_markdown":"Needs a small fix.","event":"REQUEST_CHANGES","inline_comments":[{"body":"Valid addition note.","path":"file.go","line":2,"side":"RIGHT"},{"body":"bad","path":"file.go","line":99,"side":"RIGHT"}]}`), []byte(sampleDiff))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Revalidate(canonical.Canonical, []byte("not a diff")); err == nil {
		t.Fatal("invalid diff was accepted")
	}
	otherDiff := []byte(`diff --git a/other.go b/other.go
--- a/other.go
+++ b/other.go
@@ -1 +1 @@
-old
+new
`)
	if _, err := Revalidate(relocated.Canonical, otherDiff); err == nil || !strings.Contains(err.Error(), "not on the reviewed diff") {
		t.Fatalf("off-diff canonical location err=%v", err)
	}
	tweaked := append([]byte{}, canonical.Canonical...)
	tweaked[len(tweaked)-2] = ' '
	if _, err := Revalidate(tweaked, []byte(sampleDiff)); reviewer.Classify(err) != reviewer.InvalidOutput {
		t.Fatalf("non-canonical bytes class=%s err=%v", reviewer.Classify(err), err)
	}
}

func TestCanonicalizeRejectsMarkerSentinel(t *testing.T) {
	raw := []byte(`{"overall_markdown":"Looks good. ` + MarkerSentinel + `","event":"APPROVE","inline_comments":[]}`)
	if _, err := Canonicalize(raw, []byte(sampleDiff)); reviewer.Classify(err) != reviewer.InvalidOutput {
		t.Fatalf("class=%s err=%v", reviewer.Classify(err), err)
	}
}

func TestCanonicalizeRelocatesInvalidLocations(t *testing.T) {
	raw := []byte(`{
  "overall_markdown": "Needs a small fix.",
  "event": "REQUEST_CHANGES",
  "inline_comments": [
    {"body": "Valid addition note.", "path": "file.go", "line": 2, "side": "RIGHT"},
    {"body": "This line does not exist.", "path": "file.go", "line": 99, "side": "RIGHT"}
  ]
}`)
	result, err := Canonicalize(raw, []byte(sampleDiff))
	if err != nil {
		t.Fatal(err)
	}
	if result.AcceptedInlineCount != 1 || result.RelocatedInlineCount != 1 {
		t.Fatalf("accepted=%d relocated=%d", result.AcceptedInlineCount, result.RelocatedInlineCount)
	}
	if len(result.Review.InlineComments) != 1 || result.Review.InlineComments[0].Line != 2 {
		t.Fatalf("inline=%#v", result.Review.InlineComments)
	}
	if !strings.Contains(result.Review.OverallMarkdown, "file.go") || !strings.Contains(result.Review.OverallMarkdown, "99") || !strings.Contains(result.Review.OverallMarkdown, "RIGHT") {
		t.Fatalf("relocated section missing location: %s", result.Review.OverallMarkdown)
	}
	if !strings.Contains(result.Review.OverallMarkdown, "This line does not exist.") {
		t.Fatal("relocated comment body was dropped")
	}
	if strings.Contains(string(result.Canonical), `"line": 99`) {
		t.Fatal("invalid location remained in canonical inline list")
	}
}

func TestCanonicalizeRejectsUnknownFieldsTrailingJSONAndBadValues(t *testing.T) {
	diff := []byte(sampleDiff)
	cases := []string{
		`{"overall_markdown":"ok","event":"APPROVE","inline_comments":[],"extra":true}`,
		`{"overall_markdown":"ok","event":"APPROVE","inline_comments":[]}{"overall_markdown":"no","event":"APPROVE","inline_comments":[]}`,
		`{"overall_markdown":"","event":"APPROVE","inline_comments":[]}`,
		`{"overall_markdown":"ok","event":"LGTM","inline_comments":[]}`,
		`{"overall_markdown":"ok","event":"APPROVE","inline_comments":[{"body":"x","path":"file.go","line":0,"side":"RIGHT"}]}`,
		`{"overall_markdown":"ok","event":"APPROVE","inline_comments":[{"body":"x","path":"file.go","line":1,"side":"UP"}]}`,
		`{"overall_markdown":"bad\u001b[2J","event":"APPROVE","inline_comments":[]}`,
		`{"overall_markdown":"bad\u009b[2J","event":"APPROVE","inline_comments":[]}`,
		`{"overall_markdown":"ok","event":"APPROVE","inline_comments":[{"body":"bad\u0007","path":"file.go","line":1,"side":"RIGHT"}]}`,
		`{"overall_markdown":"ok","event":"APPROVE","inline_comments":[{"body":"bad\u009b","path":"file.go","line":1,"side":"RIGHT"}]}`,
		`{"overall_markdown":"ok","event":"APPROVE","inline_comments":[{"body":"x","path":"/etc/passwd","line":1,"side":"RIGHT"}]}`,
		`{"overall_markdown":"ok","event":"APPROVE","inline_comments":[{"body":"x","path":"../secret","line":1,"side":"RIGHT"}]}`,
		`{"overall_markdown":"ok","event":"APPROVE","inline_comments":[{"body":"x","path":"a/../b","line":1,"side":"RIGHT"}]}`,
		`{"overall_markdown":"ok","event":"APPROVE","inline_comments":[{"body":"x","path":".","line":1,"side":"RIGHT"}]}`,
		`{"overall_markdown":"ok","event":"APPROVE","inline_comments":[{"body":"x","path":"..","line":1,"side":"RIGHT"}]}`,
		`{"overall_markdown":"ok","event":"APPROVE","inline_comments":[{"body":"x","path":"","line":1,"side":"RIGHT"}]}`,
	}
	for _, raw := range cases {
		if _, err := Canonicalize([]byte(raw), diff); reviewer.Classify(err) != reviewer.InvalidOutput {
			t.Fatalf("raw=%s class=%s err=%v", raw, reviewer.Classify(err), err)
		}
	}
}

func TestCanonicalizeReportsControlCharactersAndInvalidPathErrors(t *testing.T) {
	diff := []byte(sampleDiff)

	_, err := Canonicalize([]byte(`{"overall_markdown":"bad\u001b[2J","event":"APPROVE","inline_comments":[]}`), diff)
	if err == nil || !strings.Contains(err.Error(), "overall markdown contains control characters") {
		t.Fatalf("expected control character error, got: %v", err)
	}

	_, err = Canonicalize([]byte(`{"overall_markdown":"bad\u009b[2J","event":"APPROVE","inline_comments":[]}`), diff)
	if err == nil || !strings.Contains(err.Error(), "overall markdown contains control characters") {
		t.Fatalf("expected C1 control character error for U+009B, got: %v", err)
	}

	_, err = Canonicalize([]byte(`{"overall_markdown":"ok","event":"APPROVE","inline_comments":[{"body":"bad\u0007","path":"file.go","line":1,"side":"RIGHT"}]}`), diff)
	if err == nil || !strings.Contains(err.Error(), "inline comment body contains control characters") {
		t.Fatalf("expected control character error, got: %v", err)
	}

	_, err = Canonicalize([]byte(`{"overall_markdown":"ok","event":"APPROVE","inline_comments":[{"body":"bad\u009b","path":"file.go","line":1,"side":"RIGHT"}]}`), diff)
	if err == nil || !strings.Contains(err.Error(), "inline comment body contains control characters") {
		t.Fatalf("expected C1 control character error for U+009B in inline body, got: %v", err)
	}

	for _, badPath := range []string{"/absolute", "../traversal", "a/../b", ".", "..", ""} {
		raw := `{"overall_markdown":"ok","event":"APPROVE","inline_comments":[{"body":"ok","path":"` + badPath + `","line":1,"side":"RIGHT"}]}`
		_, err = Canonicalize([]byte(raw), diff)
		if reviewer.Classify(err) != reviewer.InvalidOutput || !strings.Contains(err.Error(), "inline comment path is invalid") {
			t.Fatalf("badPath=%q class=%s err=%v", badPath, reviewer.Classify(err), err)
		}
	}
}

func TestCanonicalizeAcceptsAllowedWhitespaceAndUnicodeAboveC1(t *testing.T) {
	diff := []byte(sampleDiff)
	raw := []byte("{\n  \"overall_markdown\": \"Line 1\\twith tab\\r\\nand newline.\\nUnicode: caf\\u00e9 \\u00a0 non-breaking space \\ud83d\\udc4d\",\n  \"event\": \"APPROVE\",\n  \"inline_comments\": [\n    {\"body\": \"Valid \\t \\r\\n caf\\u00e9 \\ud83d\\udc4d\", \"path\": \"file.go\", \"line\": 2, \"side\": \"RIGHT\"}\n  ]\n}")
	result, err := Canonicalize(raw, diff)
	if err != nil {
		t.Fatalf("unexpected error for valid Unicode and allowed whitespace: %v", err)
	}
	if result.AcceptedInlineCount != 1 {
		t.Fatalf("expected 1 accepted inline comment, got %d", result.AcceptedInlineCount)
	}
}

func TestCanonicalizeRelocatesUnsafePathWithoutRenderingMarkdown(t *testing.T) {
	raw := []byte(`{"overall_markdown":"ok","event":"APPROVE","inline_comments":[{"body":"keep this","path":"bad` + "`" + `\npath","line":1,"side":"RIGHT"}]}`)
	result, err := Canonicalize(raw, []byte(sampleDiff))
	if err != nil {
		t.Fatal(err)
	}
	if result.RelocatedInlineCount != 1 || len(result.Review.InlineComments) != 0 {
		t.Fatalf("result=%+v", result)
	}
	if !strings.Contains(result.Review.OverallMarkdown, `"bad`+"`"+`\npath"`) || !strings.Contains(result.Review.OverallMarkdown, "keep this") {
		t.Fatalf("unsafe path was not safely relocated: %s", result.Review.OverallMarkdown)
	}
}

func TestInspectRawFileRejectsCredentialsAndLeavesNoBody(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "normalized-output")
	secret := "token sk-ant-api03-" + strings.Repeat("A", 24)
	if err := os.WriteFile(path, []byte(secret), 0o600); err != nil {
		t.Fatal(err)
	}
	inspected, err := InspectRawFile(path)
	if err == nil || !inspected.CredentialDetected || inspected.Body != nil || inspected.SHA256 == "" {
		t.Fatalf("inspected=%+v err=%v", inspected, err)
	}
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Fatal("credential body remained")
	}
	if strings.Contains(err.Error(), "sk-ant-") {
		t.Fatalf("leaked credential: %v", err)
	}
}

func TestCanonicalizeRescansCanonicalOutput(t *testing.T) {
	raw := []byte(`{
  "overall_markdown": "Looks fine.",
  "event": "APPROVE",
  "inline_comments": [
    {"body": "token sk-ant-api03-AAAAAAAAAAAAAAAAAAAAAAAA", "path": "missing.go", "line": 1, "side": "RIGHT"}
  ]
}`)
	_, err := Canonicalize(raw, []byte(sampleDiff))
	if reviewer.Classify(err) != reviewer.CredentialDetected {
		t.Fatalf("class=%s err=%v", reviewer.Classify(err), err)
	}
}
