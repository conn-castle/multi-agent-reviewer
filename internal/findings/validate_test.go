package findings

import (
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

func TestRevalidateRequiresCanonicalBytes(t *testing.T) {
	raw := []byte(`{
  "overall_markdown": "Needs a small fix.",
  "event": "COMMENT",
  "inline_comments": [
    {"body": "Valid addition note.", "path": "file.go", "line": 2, "side": "RIGHT"}
  ]
}`)
	canonical, err := Canonicalize(raw)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Revalidate(canonical.Canonical)
	if err != nil {
		t.Fatal(err)
	}
	if got.Event != EventComment || len(got.InlineComments) != 1 {
		t.Fatalf("%+v", got)
	}
	tweaked := append([]byte{}, canonical.Canonical...)
	tweaked[len(tweaked)-2] = ' '
	if _, err := Revalidate(tweaked); reviewer.Classify(err) != reviewer.InvalidOutput {
		t.Fatalf("non-canonical bytes class=%s err=%v", reviewer.Classify(err), err)
	}
}

func TestCanonicalizeRejectsMarkerSentinel(t *testing.T) {
	raw := []byte(`{"overall_markdown":"Looks good. ` + MarkerSentinel + `","event":"COMMENT","inline_comments":[]}`)
	if _, err := Canonicalize(raw); reviewer.Classify(err) != reviewer.InvalidOutput {
		t.Fatalf("class=%s err=%v", reviewer.Classify(err), err)
	}
}

func TestCanonicalizePreservesCommentLocations(t *testing.T) {
	raw := []byte(`{"overall_markdown":"Overall unchanged.","event":"COMMENT","inline_comments":[{"body":"Check previous navigation.","path":"src/components/human/ReviewDetail.tsx","line":149,"side":"RIGHT"},{"body":"Check old implementation.","path":"old.go","line":99,"side":"LEFT"}]}`)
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
		`{"overall_markdown":"ok","event":"COMMENT","inline_comments":[],"extra":true}`,
		`{"overall_markdown":"ok","event":"COMMENT","inline_comments":[]}{"overall_markdown":"no","event":"COMMENT","inline_comments":[]}`,
		`{"overall_markdown":"","event":"COMMENT","inline_comments":[]}`,
		`{"overall_markdown":"ok","event":"LGTM","inline_comments":[]}`,
		`{"overall_markdown":"ok","event":"COMMENT","inline_comments":[{"body":"x","path":"file.go","line":0,"side":"RIGHT"}]}`,
		`{"overall_markdown":"ok","event":"COMMENT","inline_comments":[{"body":"x","path":"file.go","line":1,"side":"UP"}]}`,
		`{"overall_markdown":"bad\u001b[2J","event":"COMMENT","inline_comments":[]}`,
		`{"overall_markdown":"bad\u009b[2J","event":"COMMENT","inline_comments":[]}`,
		`{"overall_markdown":"ok","event":"COMMENT","inline_comments":[{"body":"bad\u0007","path":"file.go","line":1,"side":"RIGHT"}]}`,
		`{"overall_markdown":"ok","event":"COMMENT","inline_comments":[{"body":"bad\u009b","path":"file.go","line":1,"side":"RIGHT"}]}`,
		`{"overall_markdown":"ok","event":"COMMENT","inline_comments":[{"body":"x","path":"/etc/passwd","line":1,"side":"RIGHT"}]}`,
		`{"overall_markdown":"ok","event":"COMMENT","inline_comments":[{"body":"x","path":"../secret","line":1,"side":"RIGHT"}]}`,
		`{"overall_markdown":"ok","event":"COMMENT","inline_comments":[{"body":"x","path":"a/../b","line":1,"side":"RIGHT"}]}`,
		`{"overall_markdown":"ok","event":"COMMENT","inline_comments":[{"body":"x","path":".","line":1,"side":"RIGHT"}]}`,
		`{"overall_markdown":"ok","event":"COMMENT","inline_comments":[{"body":"x","path":"..","line":1,"side":"RIGHT"}]}`,
		`{"overall_markdown":"ok","event":"COMMENT","inline_comments":[{"body":"x","path":"","line":1,"side":"RIGHT"}]}`,
	}
	for _, raw := range cases {
		if _, err := Canonicalize([]byte(raw)); reviewer.Classify(err) != reviewer.InvalidOutput {
			t.Fatalf("raw=%s class=%s err=%v", raw, reviewer.Classify(err), err)
		}
	}
}

func TestCanonicalizeReportsControlCharactersAndInvalidPathErrors(t *testing.T) {

	_, err := Canonicalize([]byte(`{"overall_markdown":"bad\u001b[2J","event":"COMMENT","inline_comments":[]}`))
	if err == nil || !strings.Contains(err.Error(), "overall markdown contains control characters") {
		t.Fatalf("expected control character error, got: %v", err)
	}

	_, err = Canonicalize([]byte(`{"overall_markdown":"bad\u009b[2J","event":"COMMENT","inline_comments":[]}`))
	if err == nil || !strings.Contains(err.Error(), "overall markdown contains control characters") {
		t.Fatalf("expected C1 control character error for U+009B, got: %v", err)
	}

	_, err = Canonicalize([]byte(`{"overall_markdown":"ok","event":"COMMENT","inline_comments":[{"body":"bad\u0007","path":"file.go","line":1,"side":"RIGHT"}]}`))
	if err == nil || !strings.Contains(err.Error(), "inline comment body contains control characters") {
		t.Fatalf("expected control character error, got: %v", err)
	}

	_, err = Canonicalize([]byte(`{"overall_markdown":"ok","event":"COMMENT","inline_comments":[{"body":"bad\u009b","path":"file.go","line":1,"side":"RIGHT"}]}`))
	if err == nil || !strings.Contains(err.Error(), "inline comment body contains control characters") {
		t.Fatalf("expected C1 control character error for U+009B in inline body, got: %v", err)
	}

	for _, badPath := range []string{"/absolute", "../traversal", "a/../b", ".", "..", ""} {
		raw := `{"overall_markdown":"ok","event":"COMMENT","inline_comments":[{"body":"ok","path":"` + badPath + `","line":1,"side":"RIGHT"}]}`
		_, err = Canonicalize([]byte(raw))
		if reviewer.Classify(err) != reviewer.InvalidOutput || !strings.Contains(err.Error(), "inline comment path is invalid") {
			t.Fatalf("badPath=%q class=%s err=%v", badPath, reviewer.Classify(err), err)
		}
	}
}

func TestCanonicalizeAcceptsAllowedWhitespaceAndUnicodeAboveC1(t *testing.T) {
	raw := []byte("{\n  \"overall_markdown\": \"Line 1\\twith tab\\r\\nand newline.\\nUnicode: caf\\u00e9 \\u00a0 non-breaking space \\ud83d\\udc4d\",\n  \"event\": \"COMMENT\",\n  \"inline_comments\": [\n    {\"body\": \"Valid \\t \\r\\n caf\\u00e9 \\ud83d\\udc4d\", \"path\": \"file.go\", \"line\": 2, \"side\": \"RIGHT\"}\n  ]\n}")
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

func TestInspectRawFileRejectsEscapedJSONCredentialsIncludingKeys(t *testing.T) {
	escaped := `\u0073k-ant-api03-` + strings.Repeat("A", 24)
	for _, name := range []string{"value", "key"} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "normalized-output")
			var raw []byte
			if name == "value" {
				raw = []byte(`{"unexpected":"` + escaped + `"}`)
			} else {
				raw = []byte(`{"` + escaped + `":"ok"}`)
			}
			if err := os.WriteFile(path, raw, 0o600); err != nil {
				t.Fatal(err)
			}
			inspected, err := InspectRawFile(path)
			if err == nil || !inspected.CredentialDetected || inspected.Body != nil || inspected.SHA256 == "" {
				t.Fatalf("inspected=%+v err=%v", inspected, err)
			}
			if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
				t.Fatal("credential body remained on disk")
			}
		})
	}
}

func TestInspectRawFileRejectsEscapedCredentialInLaterJSONValue(t *testing.T) {
	escaped := `\u0073k-ant-api03-` + strings.Repeat("A", 24)
	path := filepath.Join(t.TempDir(), "normalized-output")
	raw := []byte(`{"overall_markdown":"Looks good.","event":"COMMENT","inline_comments":[]}{"secret":"` + escaped + `"}`)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	inspected, err := InspectRawFile(path)
	if err == nil || !inspected.CredentialDetected || inspected.Body != nil {
		t.Fatalf("inspected=%+v err=%v", inspected, err)
	}
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Fatal("credential body remained on disk")
	}
}

func TestInspectRawFileRejectsEscapedCredentialInMalformedJSON(t *testing.T) {
	quoted := `"\u0073k-ant-api03-` + strings.Repeat("A", 24) + `"`
	for _, raw := range []string{
		`{"secret":` + quoted,
		`invalid-prefix {"secret":` + quoted + `}`,
		`{"safe":true} trailing {"secret":` + quoted + `}`,
	} {
		path := filepath.Join(t.TempDir(), "normalized-output")
		if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		inspected, err := InspectRawFile(path)
		if err == nil || !inspected.CredentialDetected || inspected.Body != nil {
			t.Fatalf("credential retained: classification=%s err=%v", inspected.Classification, err)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatal("credential body remained on disk")
		}
	}
}

func TestCredentialInModelJSONFailsClosedPastDepthBound(t *testing.T) {
	// Past the bound the input is unverifiable, so inspection fails closed
	// however benign the bytes look.
	if !credentialInModelJSONDepth([]byte(`"anything"`), modelJSONMaxDepth+1) {
		t.Fatal("inspection past the depth bound must fail closed")
	}
	if credentialInModelJSONDepth([]byte(`"anything"`), 0) {
		t.Fatal("benign input must not report a credential")
	}
}

func TestCredentialInModelJSONDetectsShallowNesting(t *testing.T) {
	secret := `sk-ant-api03-` + strings.Repeat("C", 24)
	nested := strconv.Quote(`{"secret":"` + secret + `"}`)
	nested = strconv.Quote(`{"outer":` + nested + `}`)
	if !credentialInModelJSON([]byte(`{"value":` + nested + `}`)) {
		t.Fatal("credential in shallowly nested JSON must still be detected")
	}
}

func TestCanonicalizeRescansCanonicalOutput(t *testing.T) {
	raw := []byte(`{
  "overall_markdown": "Looks fine.",
  "event": "COMMENT",
  "inline_comments": [
    {"body": "token sk-ant-api03-AAAAAAAAAAAAAAAAAAAAAAAA", "path": "missing.go", "line": 1, "side": "RIGHT"}
  ]
}`)
	_, err := Canonicalize(raw)
	if reviewer.Classify(err) != reviewer.CredentialDetected {
		t.Fatalf("class=%s err=%v", reviewer.Classify(err), err)
	}
}

func TestRevalidateUsesTheOverallBodyLimit(t *testing.T) {
	// The limit is written out so a changed production limit fails here:
	// 65535 GitHub body bytes minus the 2048-byte publication reserve.
	const limit = 63487
	if _, err := Revalidate(storedOutput(t, strings.Repeat("x", limit), "Body.")); err != nil {
		t.Fatalf("stored review at the limit was rejected: %v", err)
	}
	_, err := Revalidate(storedOutput(t, strings.Repeat("x", limit+1), "Body."))
	if reviewer.Classify(err) != reviewer.InvalidOutput {
		t.Fatalf("stored review over the limit: err=%v, want %s", err, reviewer.InvalidOutput)
	}
}
