package normalize

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

func TestRevalidateRequiresCanonicalBytes(t *testing.T) {
	raw := []byte(`{
  "overall_markdown": "Needs a small fix.",
  "event": "REQUEST_CHANGES",
  "inline_comments": [
    {"body": "Valid addition note.", "path": "file.go", "line": 2, "side": "RIGHT"}
  ],
  "file_comments": []
}`)
	canonical, err := Canonicalize(raw)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Revalidate(canonical.Canonical)
	if err != nil {
		t.Fatal(err)
	}
	if got.Event != EventRequestChanges || len(got.InlineComments) != 1 {
		t.Fatalf("%+v", got)
	}
	tweaked := append([]byte{}, canonical.Canonical...)
	tweaked[len(tweaked)-2] = ' '
	if _, err := Revalidate(tweaked); reviewer.Classify(err) != reviewer.InvalidOutput {
		t.Fatalf("non-canonical bytes class=%s err=%v", reviewer.Classify(err), err)
	}
}

func TestCanonicalizeRejectsMarkerSentinel(t *testing.T) {
	raw := []byte(`{"overall_markdown":"Looks good. ` + MarkerSentinel + `","event":"APPROVE","inline_comments":[],"file_comments":[]}`)
	if _, err := Canonicalize(raw); reviewer.Classify(err) != reviewer.InvalidOutput {
		t.Fatalf("class=%s err=%v", reviewer.Classify(err), err)
	}
}

func TestCanonicalizePreservesCommentLocations(t *testing.T) {
	raw := []byte(`{"overall_markdown":"Overall unchanged.","event":"REQUEST_CHANGES","inline_comments":[{"body":"Check previous navigation.","path":"src/components/human/ReviewDetail.tsx","line":149,"side":"RIGHT"},{"body":"Check old implementation.","path":"old.go","line":99,"side":"LEFT"}],"file_comments":[{"body":"Check file-level finding.","path":"src/components/human/ReviewDetail.tsx","line":149,"side":"RIGHT"}]}`)
	result, err := Canonicalize(raw)
	if err != nil {
		t.Fatal(err)
	}
	if result.Review.OverallMarkdown != "Overall unchanged." {
		t.Fatalf("overall rewritten: %s", result.Review.OverallMarkdown)
	}
	want := []InlineComment{
		{Body: "Check previous navigation.", Path: "src/components/human/ReviewDetail.tsx", Line: 149, Side: SideRight},
		{Body: "Check old implementation.", Path: "old.go", Line: 99, Side: SideLeft},
	}
	if !reflect.DeepEqual(result.Review.InlineComments, want) {
		t.Fatalf("comments changed: %+v", result.Review.InlineComments)
	}
	wantFile := []FileComment{{Body: "Check file-level finding.", Path: "src/components/human/ReviewDetail.tsx", Line: 149, Side: SideRight}}
	if !reflect.DeepEqual(result.Review.FileComments, wantFile) {
		t.Fatalf("file comments changed: %+v", result.Review.FileComments)
	}
	stored, err := Revalidate(result.Canonical)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(stored, result.Review) {
		t.Fatalf("stored review changed: %+v", stored)
	}
}

func TestCanonicalizeRejectsUnknownFieldsTrailingJSONAndBadValues(t *testing.T) {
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
		`{"overall_markdown":"ok","event":"APPROVE","inline_comments":[],"file_comments":[{"body":"x","path":"file.go","line":0,"side":"RIGHT"}]}`,
		`{"overall_markdown":"ok","event":"APPROVE","inline_comments":[],"file_comments":[{"body":"x","path":"file.go","line":1,"side":"UP"}]}`,
		`{"overall_markdown":"ok","event":"APPROVE","inline_comments":[],"file_comments":[{"body":"bad\u0007","path":"file.go","line":1,"side":"RIGHT"}]}`,
		`{"overall_markdown":"ok","event":"APPROVE","inline_comments":[],"file_comments":[{"body":"x","path":"../secret","line":1,"side":"RIGHT"}]}`,
	}
	for _, raw := range cases {
		if _, err := Canonicalize([]byte(raw)); reviewer.Classify(err) != reviewer.InvalidOutput {
			t.Fatalf("raw=%s class=%s err=%v", raw, reviewer.Classify(err), err)
		}
	}
}

func TestCanonicalizeReportsControlCharactersAndInvalidPathErrors(t *testing.T) {

	_, err := Canonicalize([]byte(`{"overall_markdown":"bad\u001b[2J","event":"APPROVE","inline_comments":[]}`))
	if err == nil || !strings.Contains(err.Error(), "overall markdown contains control characters") {
		t.Fatalf("expected control character error, got: %v", err)
	}

	_, err = Canonicalize([]byte(`{"overall_markdown":"bad\u009b[2J","event":"APPROVE","inline_comments":[]}`))
	if err == nil || !strings.Contains(err.Error(), "overall markdown contains control characters") {
		t.Fatalf("expected C1 control character error for U+009B, got: %v", err)
	}

	_, err = Canonicalize([]byte(`{"overall_markdown":"ok","event":"APPROVE","inline_comments":[{"body":"bad\u0007","path":"file.go","line":1,"side":"RIGHT"}]}`))
	if err == nil || !strings.Contains(err.Error(), "inline comment body contains control characters") {
		t.Fatalf("expected control character error, got: %v", err)
	}

	_, err = Canonicalize([]byte(`{"overall_markdown":"ok","event":"APPROVE","inline_comments":[{"body":"bad\u009b","path":"file.go","line":1,"side":"RIGHT"}]}`))
	if err == nil || !strings.Contains(err.Error(), "inline comment body contains control characters") {
		t.Fatalf("expected C1 control character error for U+009B in inline body, got: %v", err)
	}

	for _, badPath := range []string{"/absolute", "../traversal", "a/../b", ".", "..", ""} {
		raw := `{"overall_markdown":"ok","event":"APPROVE","inline_comments":[{"body":"ok","path":"` + badPath + `","line":1,"side":"RIGHT"}]}`
		_, err = Canonicalize([]byte(raw))
		if reviewer.Classify(err) != reviewer.InvalidOutput || !strings.Contains(err.Error(), "inline comment path is invalid") {
			t.Fatalf("badPath=%q class=%s err=%v", badPath, reviewer.Classify(err), err)
		}
	}
}

func TestCanonicalizeAcceptsAllowedWhitespaceAndUnicodeAboveC1(t *testing.T) {
	raw := []byte("{\n  \"overall_markdown\": \"Line 1\\twith tab\\r\\nand newline.\\nUnicode: caf\\u00e9 \\u00a0 non-breaking space \\ud83d\\udc4d\",\n  \"event\": \"APPROVE\",\n  \"inline_comments\": [\n    {\"body\": \"Valid \\t \\r\\n caf\\u00e9 \\ud83d\\udc4d\", \"path\": \"file.go\", \"line\": 2, \"side\": \"RIGHT\"}\n  ],\n  \"file_comments\": []\n}")
	result, err := Canonicalize(raw)
	if err != nil {
		t.Fatalf("unexpected error for valid Unicode and allowed whitespace: %v", err)
	}
	if len(result.Review.InlineComments) != 1 {
		t.Fatalf("expected 1 accepted inline comment, got %d", len(result.Review.InlineComments))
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

func TestCanonicalizeRejectsOmittedAndNullFileComments(t *testing.T) {
	omitted := []byte(`{"overall_markdown":"Looks good.","event":"APPROVE","inline_comments":[]}`)
	_, err := Canonicalize(omitted)
	if reviewer.Classify(err) != reviewer.InvalidOutput || err == nil || !strings.Contains(err.Error(), "file comments are required") {
		t.Fatalf("omitted class=%s err=%v", reviewer.Classify(err), err)
	}
	null := []byte(`{"overall_markdown":"Looks good.","event":"APPROVE","inline_comments":[],"file_comments":null}`)
	_, err = Canonicalize(null)
	if reviewer.Classify(err) != reviewer.InvalidOutput || err == nil || !strings.Contains(err.Error(), "file comments are required") {
		t.Fatalf("null class=%s err=%v", reviewer.Classify(err), err)
	}
	empty := []byte(`{"overall_markdown":"Looks good.","event":"APPROVE","inline_comments":[],"file_comments":[]}`)
	if _, err := Canonicalize(empty); err != nil {
		t.Fatalf("empty slice err=%v", err)
	}
}

func TestCanonicalizeRejectsFileCommentMarkerAndCredential(t *testing.T) {
	marker := []byte(`{"overall_markdown":"Looks good.","event":"APPROVE","inline_comments":[],"file_comments":[{"body":"x ` + MarkerSentinel + `","path":"file.go","line":1,"side":"RIGHT"}]}`)
	if _, err := Canonicalize(marker); reviewer.Classify(err) != reviewer.InvalidOutput {
		t.Fatalf("class=%s err=%v", reviewer.Classify(err), err)
	}
	secret := []byte(`{"overall_markdown":"Looks good.","event":"APPROVE","inline_comments":[],"file_comments":[{"body":"token sk-ant-api03-AAAAAAAAAAAAAAAAAAAAAAAA","path":"file.go","line":1,"side":"RIGHT"}]}`)
	if _, err := Canonicalize(secret); reviewer.Classify(err) != reviewer.CredentialDetected {
		t.Fatalf("class=%s err=%v", reviewer.Classify(err), err)
	}
}

func TestCanonicalizeRescansCanonicalOutput(t *testing.T) {
	raw := []byte(`{
  "overall_markdown": "Looks fine.",
  "event": "APPROVE",
  "inline_comments": [
    {"body": "token sk-ant-api03-AAAAAAAAAAAAAAAAAAAAAAAA", "path": "missing.go", "line": 1, "side": "RIGHT"}
  ],
  "file_comments": []
}`)
	_, err := Canonicalize(raw)
	if reviewer.Classify(err) != reviewer.CredentialDetected {
		t.Fatalf("class=%s err=%v", reviewer.Classify(err), err)
	}
}
