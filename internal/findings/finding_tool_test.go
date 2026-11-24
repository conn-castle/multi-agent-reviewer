package findings

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

func toolEnv(source, state string) func(string) string {
	return func(key string) string {
		if key == "MAR_FINDINGS_SOURCE" {
			return source
		}
		if key == "MAR_FINDINGS_STATE" {
			return state
		}
		return ""
	}
}

// toolSession drives the CLI exactly as an agent does: one process-like call
// per command, sharing only the MAR-provided source and state files.
type toolSession struct {
	t             *testing.T
	body          string
	source, state string
}

func newToolSession(t *testing.T, body string) *toolSession {
	dir := t.TempDir()
	return &toolSession{t: t, body: body, source: writeFile(t, dir, "source.md", body), state: filepath.Join(dir, "findings.json")}
}

func (s *toolSession) run(stdin string, args ...string) (int, map[string]any) {
	s.t.Helper()
	var out bytes.Buffer
	code := RunFindingTool(args, strings.NewReader(stdin), &out, io.Discard, toolEnv(s.source, s.state))
	var response map[string]any
	if err := json.Unmarshal(out.Bytes(), &response); err != nil {
		s.t.Fatalf("%v: output is not one JSON object: %q", args, out.String())
	}
	return code, response
}

func (s *toolSession) ok(stdin string, args ...string) map[string]any {
	s.t.Helper()
	code, response := s.run(stdin, args...)
	if code != 0 || response["ok"] != true {
		s.t.Fatalf("%v %s: %v", args, stdin, response)
	}
	return response
}

// fail requires a structured rejection that leaves saved state untouched.
func (s *toolSession) fail(constraint, stdin string, args ...string) map[string]any {
	s.t.Helper()
	before, _ := os.ReadFile(s.state)
	code, response := s.run(stdin, args...)
	if code == 0 || response["ok"] != false || response["constraint"] != constraint || response["error"] == "" {
		s.t.Fatalf("%v %q: want %s rejection, got code %d %v", args, stdin, constraint, code, response)
	}
	if after, _ := os.ReadFile(s.state); !bytes.Equal(before, after) {
		s.t.Fatalf("%v %q: rejected submission changed saved state", args, stdin)
	}
	return response
}

func (s *toolSession) add(entry map[string]any) string {
	s.t.Helper()
	return s.ok(entryJSON(s.t, entry), "add")["id"].(string)
}

func (s *toolSession) result(source ProviderSource) ([]SourceFinding, error) {
	s.t.Helper()
	raw, err := os.ReadFile(s.state)
	if err != nil {
		s.t.Fatal(err)
	}
	source.Body = []byte(s.body)
	return ValidateNormalization(source, raw)
}

// span returns the byte range of text within body, failing if it is absent.
func (s *toolSession) span(text string) (int, int) {
	s.t.Helper()
	at := strings.Index(s.body, text)
	if at < 0 {
		s.t.Fatalf("test source lacks %q", text)
	}
	return at, at + len(text)
}

func (s *toolSession) finding(text, comment string) map[string]any {
	start, end := s.span(text)
	entry := map[string]any{"kind": "finding", "start_index": start, "end_index": end, "body": text, "comment": comment}
	if refs := fixtureCodeSources(s.body, start, end, comment); len(refs) > 0 {
		entry["code_sources"] = refs
	}
	return entry
}

// Existing test fixtures predate code provenance. Link code they already copy
// from their selected passage; fidelity regressions use explicit ranges.
func fixtureCodeSources(source string, start, end int, comment string) []CodeSource {
	var refs []CodeSource
	nodes := nativeCodeNodes([]byte(source))
	for _, code := range markdownCode([]byte(comment)) {
		found := CodeSource{}
		for _, node := range nodes {
			if node.start >= start && node.end <= end && bytes.Equal(node.value, code) && bytes.Equal([]byte(source[node.start:node.end]), code) {
				found = CodeSource{Start: node.start, End: node.end}
				break
			}
		}
		if found.End == 0 {
			for offset := start; offset < end; {
				at := strings.Index(source[offset:end], string(code))
				if at < 0 {
					break
				}
				candidate := CodeSource{Start: offset + at, End: offset + at + len(code)}
				insideCode := false
				for _, node := range nodes {
					if node.start >= 0 && candidate.Start < node.end && candidate.End > node.start {
						insideCode = true
						break
					}
				}
				if !insideCode {
					found = candidate
					break
				}
				offset = candidate.Start + 1
			}
		}
		if found.End == 0 {
			return nil
		}
		refs = append(refs, found)
	}
	return refs
}

func (s *toolSession) context(text, reason string) map[string]any {
	start, end := s.span(text)
	return map[string]any{"kind": "context", "start_index": start, "end_index": end, "body": text, "reason": reason}
}

func entryJSON(t *testing.T, entry map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(entry)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw) + "\n"
}

func with(entry map[string]any, key string, value any) map[string]any {
	out := map[string]any{}
	for k, v := range entry {
		out[k] = v
	}
	if value == nil {
		delete(out, key)
	} else {
		out[key] = value
	}
	return out
}

func TestFindingHelpIsCompleteWithoutSession(t *testing.T) {
	for _, args := range [][]string{{"--help"}, {"-h"}, {"help"}, {"add", "--help"}, {"list", "--help"}, {"remove", "--help"}, {"finish", "--help"}} {
		var output bytes.Buffer
		getenv := func(string) string { t.Fatal("help accessed session"); return "" }
		if code := RunFindingTool(args, nil, &output, io.Discard, getenv); code != 0 {
			t.Fatalf("%v: %s", args, output.String())
		}
		for _, term := range []string{"add", "list", "remove --id", "finish", `"kind"`, `"start_index"`, `"end_index"`, `"body"`, `"comment"`, `"reason"`, `"path"`, `"line"`, `"side"`, `"quote"`, "code_sources", "UTF-8 byte", "exclusive", "overlap", "context", "proposed fix"} {
			if !strings.Contains(output.String(), term) {
				t.Fatalf("%v: help omits %s", args, term)
			}
		}
	}
}

// The help examples are the agent's only schema reference, so they must be
// accepted verbatim when pasted as the documented heredoc.
func TestFindingHelpExamplesAreAccepted(t *testing.T) {
	var examples []string
	for _, part := range strings.Split(findingToolHelp, "reviewer findings add <<'JSON'\n")[1:] {
		example, _, found := strings.Cut(part, "\nJSON\n")
		if !found {
			t.Fatal("help example lacks an unindented heredoc terminator")
		}
		examples = append(examples, example+"\n")
	}
	if len(examples) != 2 {
		t.Fatalf("help examples: %d", len(examples))
	}
	type example struct {
		Start   int    `json:"start_index"`
		End     int    `json:"end_index"`
		Body    string `json:"body"`
		Comment string `json:"comment"`
	}
	var decoded []example
	for _, raw := range examples {
		var v example
		if err := json.Unmarshal([]byte(raw), &v); err != nil {
			t.Fatal(err)
		}
		decoded = append(decoded, v)
	}
	source := []byte(strings.Repeat(" ", decoded[0].End))
	for _, v := range decoded {
		for len(source) < v.End {
			source = append(source, ' ')
		}
		copy(source[v.Start:v.End], v.Body)
	}
	s := newToolSession(t, string(source))
	for _, example := range examples {
		s.ok(example, "add")
	}
	s.ok("", "finish")
	findings, err := s.result(ProviderSource{Provider: "codex"})
	if err != nil || len(findings) != 1 || findings[0].Text != decoded[0].Body || findings[0].Comment != decoded[0].Comment {
		t.Fatalf("%+v %v", findings, err)
	}
}

func TestFindingToolUsesExactUTF8ByteRanges(t *testing.T) {
	intro := "Résumé ✓ looks fine."
	issue := "Échec: `x()`\tpanics — fix it.\r\n"
	s := newToolSession(t, intro+"\r\n\r\n"+issue+"\r\n")
	start, end := s.span(issue)
	runeStart := utf8.RuneCountInString(s.body[:start])
	// Character offsets are not byte offsets once non-ASCII text precedes.
	s.fail("body", entryJSON(t, map[string]any{"kind": "finding", "start_index": runeStart, "end_index": runeStart + len(issue), "body": issue, "comment": "### Panic\n\nIt panics."}), "add")
	// No trimming: the CRLF is part of the requested range.
	s.fail("body", entryJSON(t, map[string]any{"kind": "finding", "start_index": start, "end_index": end, "body": strings.TrimSuffix(issue, "\r\n"), "comment": "### Panic\n\nIt panics."}), "add")
	// A range may not begin inside the two-byte "É".
	s.fail("range", entryJSON(t, map[string]any{"kind": "finding", "start_index": start + 1, "end_index": end, "body": issue[1:], "comment": "### Panic\n\nIt panics."}), "add")
	s.fail("range", entryJSON(t, map[string]any{"kind": "finding", "start_index": start, "end_index": start + 1, "body": issue[:1], "comment": "### Panic\n\nIt panics."}), "add")
	id := s.add(s.finding(issue, "### `x()` panics\n\n`x()` panics; fix it."))
	s.add(s.context(intro, "Positive check."))
	s.ok("", "finish")
	findings, err := s.result(ProviderSource{Provider: "claude", ReviewerID: "claude-low", Model: "opus", Attempt: "attempt-1"})
	if err != nil || len(findings) != 1 {
		t.Fatalf("%+v %v", findings, err)
	}
	f := findings[0]
	if f.Text != issue || f.Start != start || f.End != end || f.Comment != "### `x()` panics\n\n`x()` panics; fix it." || f.ID != "claude-low-"+id {
		t.Fatalf("original bytes, range, comment or identity lost: %+v", f)
	}
	if f.ReviewerID != "claude-low" || f.Provider != "claude" || f.Model != "opus" || f.Attempt != "attempt-1" || f.SourceSHA256 != sha256Hex([]byte(s.body)) {
		t.Fatalf("host provenance lost: %+v", f)
	}
}

func TestFindingToolDistinctFindingsShareNestAndOverlapRanges(t *testing.T) {
	compound := "The cache is never invalidated and the lock is held across I/O."
	s := newToolSession(t, "Intro.\n\n"+compound+"\nSee `load()` for both.\n\nTrailing note that matters.\n")
	cache := s.add(s.finding(compound, "### Invalidate the cache\n\nStale entries are served forever."))
	second := s.ok(entryJSON(t, s.finding(compound, "### Release the lock before I/O\n\nHolding it blocks other callers.")), "add")
	lock := second["id"].(string)
	if lock == cache || second["unchanged"] != nil || !equalIDs(second["same_range"], cache) {
		t.Fatalf("same-range distinct finding not separately identified: %v", second)
	}
	before, _ := os.ReadFile(s.state)
	repeat := s.ok(entryJSON(t, s.finding(compound, "### Release the lock before I/O\n\nHolding it blocks other callers.")), "add")
	if after, _ := os.ReadFile(s.state); repeat["id"] != lock || repeat["unchanged"] != true || !bytes.Equal(before, after) {
		t.Fatalf("exact repeat was not idempotent: %v", repeat)
	}
	located := s.add(with(s.finding(compound, "### Release the lock before I/O\n\nHolding it blocks other callers."), "path", "cache.go"))
	nested := s.add(s.finding("the lock is held", "### Lock scope\n\nThe lock is held too long."))
	partial := s.add(s.finding("I/O.\nSee `load()`", "### See load\n\n`load()` shows the I/O under the lock."))
	if len(map[string]bool{cache: true, lock: true, located: true, nested: true, partial: true}) != 5 {
		t.Fatal("entry IDs collided")
	}
	listing := s.ok("", "list")
	var gaps []string
	for _, gap := range listing["uncovered"].([]any) {
		gaps = append(gaps, strings.TrimSpace(gap.(map[string]any)["text"].(string)))
	}
	// Union coverage: the nested range ends before its container, which
	// must not reopen "across " (covered only by the container) as a gap.
	if strings.Join(gaps, "|") != "Intro.|for both.\n\nTrailing note that matters." {
		t.Fatalf("uncovered text: %q", gaps)
	}
	s.fail("coverage", "", "finish")
	s.add(s.context("Intro.", "Introduction."))
	s.add(s.finding(" for both.", "### Both issues share load\n\nBoth concerns are visible here."))
	s.add(s.context("Trailing note that matters.", "Closing remark."))
	s.ok("", "finish")
	findings, err := s.result(ProviderSource{Provider: "grok", ReviewerID: "grok-high"})
	if err != nil || len(findings) != 6 {
		t.Fatalf("%d findings: %v", len(findings), err)
	}
	comments := map[string]string{}
	for _, f := range findings {
		if f.Text != s.body[f.Start:f.End] {
			t.Fatalf("finding text is not its source range: %+v", f)
		}
		comments[f.ID] = f.Comment
	}
	if comments["grok-high-"+cache] == comments["grok-high-"+lock] || len(comments) != 6 {
		t.Fatalf("distinct same-range findings merged: %v", comments)
	}
}

func equalIDs(value any, want ...string) bool {
	got, _ := value.([]any)
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func TestFindingToolContextConflictsAreSymmetric(t *testing.T) {
	praise, issue := "Looks good overall.", "But the retry loop never exits."
	s := newToolSession(t, praise+"\n"+issue+"\n")
	finding := s.add(s.finding(issue, "### Retry loop never exits\n\nIt spins forever."))
	whole := strings.TrimSuffix(s.body, "\n")
	if got := s.fail("context_conflict", entryJSON(t, s.context(whole, "Summary.")), "add"); !equalIDs(got["conflicts"], finding) {
		t.Fatalf("context over finding did not name it: %v", got)
	}
	context := s.add(s.context(praise, "Positive check."))
	if got := s.fail("context_conflict", entryJSON(t, s.context("good overall.\nBut", "Overlap.")), "add"); !equalIDs(got["conflicts"], finding, context) {
		t.Fatalf("context over context and finding: %v", got)
	}
	for _, text := range []string{whole, "overall"} {
		got := s.fail("context_conflict", entryJSON(t, s.finding(text, "### Concern\n\nConcern.")), "add")
		if !equalIDs(got["conflicts"], context) || !strings.Contains(got["error"].(string), "remove --id") {
			t.Fatalf("finding over context did not name it with a fix: %v", got)
		}
	}
	s.ok("", "remove", "--id", context)
	s.add(s.finding(whole, "### Overall\n\nThe retry loop undermines otherwise good work."))
	s.ok("", "finish")
}

func TestFindingToolRejectsInvalidSubmissionsAtomically(t *testing.T) {
	issue := "The handler leaks `conn` on error."
	s := newToolSession(t, "Intro.\n"+issue+"\n")
	s.add(s.context("Intro.", "Introduction."))
	good := s.finding(issue, "### Close the connection\n\nThe handler leaks `conn` on error.")
	start, end := s.span(issue)
	credential := "sk-ant-api03-" + strings.Repeat("A", 24)
	valid := entryJSON(t, good)
	cases := []struct {
		name, constraint, stdin string
		args                    []string
	}{
		{"not JSON", "input", "kind=finding", nil},
		{"array", "input", "[]", nil},
		{"trailing document", "input", strings.TrimSpace(valid) + "\n{}", nil},
		{"trailing text", "input", strings.TrimSpace(valid) + " x", nil},
		{"duplicate key", "input", `{"kind":"finding","kind":"context"}`, nil},
		{"unknown field", "input", entryJSON(t, with(good, "severity", "high")), nil},
		{"null", "input", strings.Replace(valid, `"comment":`, `"path":null,"comment":`, 1), nil},
		{"fraction", "input", strings.Replace(valid, `"start_index":`+itoa(start), `"start_index":`+itoa(start)+".0", 1), nil},
		{"exponent", "input", strings.Replace(valid, `"end_index":`+itoa(end), `"end_index":1e2`, 1), nil},
		{"string index", "input", strings.Replace(valid, `"start_index":`+itoa(start), `"start_index":"`+itoa(start)+`"`, 1), nil},
		{"overflow", "input", strings.Replace(valid, `"end_index":`+itoa(end), `"end_index":99999999999999999999`, 1), nil},
		{"missing body", "input", entryJSON(t, with(good, "body", nil)), nil},
		{"missing kind", "input", entryJSON(t, with(good, "kind", nil)), nil},
		{"empty body", "input", entryJSON(t, with(good, "body", "")), nil},
		{"zero line", "input", entryJSON(t, with(with(good, "path", "a.go"), "line", 0)), nil},
		{"invalid UTF-8", "input", "{\"kind\":\"finding\",\"body\":\"\xff\"}", nil},
		{"oversized", "input", strings.Repeat(" ", ModelInputLimitBytes+1), nil},
		{"arguments", "usage", valid, []string{"add", "--kind", "context"}},
		{"negative", "range", entryJSON(t, with(good, "start_index", -1)), nil},
		{"empty range", "range", entryJSON(t, with(good, "end_index", start)), nil},
		{"past end", "range", entryJSON(t, with(good, "end_index", len(s.body)+1)), nil},
		{"whitespace", "range", entryJSON(t, map[string]any{"kind": "context", "start_index": end, "end_index": end + 1, "body": "\n", "reason": "Space."}), nil},
		{"wrong body", "body", entryJSON(t, with(good, "body", "The handler leaks `conn` on errors")), nil},
		{"kind", "kind", entryJSON(t, with(good, "kind", "issue")), nil},
		{"no comment", "comment", entryJSON(t, with(good, "comment", nil)), nil},
		{"blank comment", "comment", entryJSON(t, with(good, "comment", " \n")), nil},
		{"control comment", "comment", entryJSON(t, with(good, "comment", "### Bell\n\n\u0007")), nil},
		{"marker comment", "comment", entryJSON(t, with(good, "comment", "### X\n\n"+MarkerSentinel+" -->")), nil},
		{"huge comment", "comment", entryJSON(t, with(good, "comment", strings.Repeat("a", findingCommentLimitBytes+1))), nil},
		{"credential comment", "credential", entryJSON(t, with(good, "comment", "### Leak\n\n"+credential)), nil},
		{"credential path", "credential", entryJSON(t, with(good, "path", credential)), nil},
		{"finding reason", "fields", entryJSON(t, with(good, "reason", "Because.")), nil},
		{"context comment", "fields", entryJSON(t, with(with(good, "kind", "context"), "reason", "Why.")), nil},
		{"context location", "fields", entryJSON(t, with(with(with(good, "kind", "context"), "comment", nil), "path", "a.go")), nil},
		{"context without reason", "reason", entryJSON(t, with(with(with(good, "kind", "context"), "comment", nil), "code_sources", nil)), nil},
		{"line without path", "location", entryJSON(t, with(good, "line", 3)), nil},
		{"bad side", "location", entryJSON(t, with(with(good, "path", "a.go"), "side", "UP")), nil},
		{"quote outside body", "location", entryJSON(t, with(with(good, "path", "a.go"), "quote", "defer conn.Close()")), nil},
		{"multi-line quote", "location", entryJSON(t, with(with(good, "path", "a.go"), "quote", "on error.\n")), nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			args := tc.args
			if args == nil {
				args = []string{"add"}
			}
			s.t = t
			s.fail(tc.constraint, tc.stdin, args...)
		})
	}
	s.t = t
	if entries := s.ok("", "list")["entries"].([]any); len(entries) != 1 {
		t.Fatalf("rejections changed accepted entries: %v", entries)
	}
	s.add(with(with(with(good, "path", "handler.go"), "line", 12), "quote", "`conn`"))
	s.ok("", "finish")
	findings, err := s.result(ProviderSource{Provider: "codex"})
	if err != nil || len(findings) != 1 || findings[0].Side != SideRight || findings[0].Path != "handler.go" || findings[0].Line != 12 || findings[0].Quote != "`conn`" {
		t.Fatalf("location semantics changed: %+v %v", findings, err)
	}
}

func itoa(n int) string {
	raw, _ := json.Marshal(n)
	return string(raw)
}

func TestFindingToolRemovalKeepsIDsStableAcrossContinuation(t *testing.T) {
	first, second := "A: first issue.", "B: second issue."
	s := newToolSession(t, first+"\n"+second+"\n")
	a := s.add(s.finding(first, "### First\n\nFirst issue."))
	b := s.add(s.finding(second, "### Second\n\nSecond issue."))
	b2 := s.add(s.finding(second, "### Second, restated\n\nA distinct concern in the same passage."))
	s.ok("", "finish")
	// A continuation turn is a new process reading the same saved state.
	listing := s.ok("", "list")
	var ids []string
	for _, entry := range listing["entries"].([]any) {
		ids = append(ids, entry.(map[string]any)["id"].(string))
	}
	if listing["complete"] != true || strings.Join(ids, ",") != strings.Join([]string{a, b, b2}, ",") {
		t.Fatalf("continuation changed accepted state: %v", listing)
	}
	s.ok("", "remove", "--id", b)
	if _, err := s.result(ProviderSource{Provider: "codex"}); err == nil {
		t.Fatal("editing a finished result left it publishable")
	}
	// The removed entry's range remains covered by its same-range sibling.
	s.ok("", "finish")
	s.ok("", "remove", "--id", a)
	s.fail("coverage", "", "finish")
	s.fail("not_found", "", "remove", "--id", a)
	replacement := s.add(s.finding(first, "### First, corrected\n\nFirst issue."))
	if replacement == a || replacement == b {
		t.Fatalf("removed ID %s reused", replacement)
	}
	s.ok("", "finish")
	raw, _ := os.ReadFile(s.state)
	var ids2 [][]string
	for _, reviewerID := range []string{"codex-a", "codex-b"} {
		findings, err := ValidateNormalization(ProviderSource{Provider: "codex", ReviewerID: reviewerID, Body: []byte(s.body)}, raw)
		if err != nil || len(findings) != 2 {
			t.Fatalf("%+v %v", findings, err)
		}
		ids2 = append(ids2, []string{findings[0].ID, findings[1].ID})
		if findings[0].Comment != "### First, corrected\n\nFirst issue." || findings[0].ReviewerID != reviewerID {
			t.Fatalf("replacement or reviewer identity lost: %+v", findings[0])
		}
	}
	if ids2[0][0] != "codex-a-"+replacement || ids2[1][1] != "codex-b-"+b2 {
		t.Fatalf("finding IDs are not reviewer instance plus entry ID: %v", ids2)
	}
}

func TestValidateNormalizationRejectsCorruptedResults(t *testing.T) {
	praise, issue := "Tests pass.", "The parser drops the last token."
	s := newToolSession(t, praise+"\n"+issue+"\n")
	s.add(s.context(praise, "Positive check."))
	s.add(with(s.finding(issue, "### Last token dropped\n\nThe parser drops it."), "path", "parse.go"))
	s.ok("", "finish")
	valid, _ := os.ReadFile(s.state)
	source := ProviderSource{Provider: "codex", Body: []byte(s.body)}
	if findings, err := ValidateNormalization(source, valid); err != nil || len(findings) != 1 {
		t.Fatalf("valid result rejected: %v", err)
	}
	mutate := func(edit func(*FindingDocument)) []byte {
		var doc FindingDocument
		if err := json.Unmarshal(valid, &doc); err != nil {
			t.Fatal(err)
		}
		edit(&doc)
		raw, _ := json.Marshal(doc)
		return raw
	}
	start, _ := s.span(issue)
	for name, raw := range map[string][]byte{
		"old version":          mutate(func(d *FindingDocument) { d.Version = "source-extraction.v3" }),
		"other source":         mutate(func(d *FindingDocument) { d.SourceSHA256 = sha256Hex([]byte("other")) }),
		"incomplete":           mutate(func(d *FindingDocument) { d.Complete = false }),
		"counter behind IDs":   mutate(func(d *FindingDocument) { d.NextID = 2 }),
		"offset-derived ID":    mutate(func(d *FindingDocument) { d.Selections[1].ID = "text-12-44" }),
		"repeated ID":          mutate(func(d *FindingDocument) { d.Selections[1].ID = d.Selections[0].ID }),
		"range past source":    mutate(func(d *FindingDocument) { d.Selections[1].End = len(s.body) + 1 }),
		"context over finding": mutate(func(d *FindingDocument) { d.Selections[0].End = start + 3 }),
		"uncovered text":       mutate(func(d *FindingDocument) { d.Selections = d.Selections[1:] }),
		"missing comment":      mutate(func(d *FindingDocument) { d.Selections[1].Comment = "" }),
		"marker comment":       mutate(func(d *FindingDocument) { d.Selections[1].Comment = MarkerSentinel }),
		"escaped newline":      mutate(func(d *FindingDocument) { d.Selections[1].Comment = `### Last token dropped\n\nThe parser drops it.` }),
		"missing side":         mutate(func(d *FindingDocument) { d.Selections[1].Side = "" }),
		"unknown field":        bytes.Replace(valid, []byte(`"complete":`), []byte(`"extra":1,"complete":`), 1),
		"trailing data":        append(append([]byte(nil), valid...), []byte(" {}")...),
	} {
		if _, err := ValidateNormalization(source, raw); reviewer.Classify(err) != reviewer.InvalidOutput {
			t.Errorf("%s: corrupted result accepted or misclassified: %v", name, err)
		}
	}
	leaked := mutate(func(d *FindingDocument) { d.Selections[0].Reason = "sk-ant-api03-" + strings.Repeat("A", 24) })
	if _, err := ValidateNormalization(source, leaked); reviewer.Classify(err) != reviewer.CredentialDetected {
		t.Fatalf("credential-bearing result accepted: %v", err)
	}
	// The CLI refuses to build on corrupted saved state rather than repairing it.
	corrupt := mutate(func(d *FindingDocument) { d.Selections[1].ID = d.Selections[0].ID })
	if err := os.WriteFile(s.state, corrupt, 0o600); err != nil {
		t.Fatal(err)
	}
	s.fail("state", "", "finish")
	s.fail("state", entryJSON(t, s.finding(issue, "### Another\n\nAnother concern.")), "add")
}

func TestFindingToolZeroFindingsAndEmptySource(t *testing.T) {
	s := newToolSession(t, "No issues found. Tests pass.\n")
	s.add(s.context("No issues found. Tests pass.", "The review reports no concerns."))
	if got := s.ok("", "finish"); got["complete"] != true {
		t.Fatalf("finish: %v", got)
	}
	findings, err := s.result(ProviderSource{Provider: "claude"})
	if err != nil || len(findings) != 0 {
		t.Fatalf("zero-finding review not valid: %+v %v", findings, err)
	}
	for _, body := range []string{"", " \n\t\n"} {
		empty := newToolSession(t, body)
		empty.fail("session", "", "list")
		if _, err := ValidateNormalization(ProviderSource{Provider: "claude", Body: []byte(body)}, []byte(`{}`)); reviewer.Classify(err) != reviewer.InvalidRequest {
			t.Fatalf("empty native review %q treated as a result: %v", body, err)
		}
	}
}

func TestFindingToolConcurrentAdds(t *testing.T) {
	s := newToolSession(t, "First issue.\nSecond issue.")
	var wg sync.WaitGroup
	for _, text := range []string{"First issue.", "Second issue."} {
		stdin := entryJSON(t, s.finding(text, "### Issue\n\n"+text))
		wg.Add(1)
		go func() {
			defer wg.Done()
			if RunFindingTool([]string{"add"}, strings.NewReader(stdin), io.Discard, io.Discard, toolEnv(s.source, s.state)) != 0 {
				t.Error("concurrent add failed")
			}
		}()
	}
	wg.Wait()
	if got := s.ok("", "finish"); got["complete"] != true {
		t.Fatalf("lost concurrent accepted entry: %v", got)
	}
	findings, err := s.result(ProviderSource{Provider: "codex"})
	if err != nil || len(findings) != 2 {
		t.Fatalf("lost concurrent persisted entry: findings=%d err=%v", len(findings), err)
	}
}

// saveTestFinding records the whole native review as one finding, standing in
// for a normalization agent in tests of the surrounding pipeline.
func saveTestFinding(sourcePath, statePath string) error {
	body, err := os.ReadFile(sourcePath)
	if err != nil {
		return err
	}
	entry, _ := json.Marshal(map[string]any{"kind": "finding", "start_index": 0, "end_index": len(body), "body": string(body), "comment": "### Finding\n\nThe native review reports this issue."})
	var out bytes.Buffer
	if RunFindingTool([]string{"add"}, bytes.NewReader(entry), &out, io.Discard, toolEnv(sourcePath, statePath)) != 0 {
		return &testToolError{out.String()}
	}
	if RunFindingTool([]string{"finish"}, strings.NewReader(""), &out, io.Discard, toolEnv(sourcePath, statePath)) != 0 {
		return &testToolError{out.String()}
	}
	return nil
}

type testToolError struct{ message string }

func (e *testToolError) Error() string { return e.message }

// PR #32's normalization built comments in shell strings whose literal
// backslash-n separators a JSON encoder then preserved; the tool accepted all
// three and two were published showing "\n\n". An escaped paragraph break in
// Markdown prose is rejected wherever it appears, even beside real line
// breaks. Code that CommonMark parses as a span or block keeps its escapes.
// A raw HTML block is not code: its source is checked, including tags and
// comments. Single escapes such as Windows paths, Markdown-escaped
// backslashes, or one backslash-n on each side of an autolink are ordinary
// text, on one line or many.
func TestFindingCommentsRejectEscapedParagraphBreaksInProse(t *testing.T) {
	issue := "Offer calls DescribeExecution twice for the same ARN."
	s := newToolSession(t, issue+"\n")
	for name, comment := range map[string]string{
		"retained shape":            "### Minor Observation (Duplicate `DescribeExecution` Call)" + `\n\n` + "`Controller.Offer` calls it twice.",
		"trailing real newline":     "### Duplicate call" + `\n\n` + "Offer calls it twice.\n",
		"after real heading":        "### Duplicate call\n\nFirst paragraph." + `\n\n` + "Second paragraph.\n",
		"escaped CRLF":              "### Line endings" + `\r\n\r\n` + "Normalize them.",
		"escaped LF then CRLF":      "### Line endings" + `\n\r\n` + "Normalize them.",
		"in quoted prose":           "> Finding" + `\n\n` + "Actual paragraph.",
		"in list item prose":        "### Two issues\n\n- first" + `\n\n` + "second\n",
		"beside a real code span":   "### Split\n\nUse `a" + `\n\n` + "b`." + `\n\n` + "Then retry.\n",
		"before separated code":     "First" + `\n\n` + "second `code`" + `\n` + " third.",
		"in details html":           "<details>\ntext" + `\n\n` + "more\n</details>\n",
		"html block swallows prose": "<br/>\ntext" + `\n\n` + "more\n",
		"in pre html":               "<pre>text" + `\n\n` + "more</pre>\n",
		"in html attribute":         "<div title=\"a" + `\n\n` + "b\">visible</div>\n",
		"in html comment":           "<!--\nexample " + `\n\n` + "hidden\n-->\n",
		"between inline html tags":  "See <span>a" + `\n\n` + "b</span> now.\n",
	} {
		constraint, guidance := "comment", "real newline"
		if name == "in pre html" {
			constraint, guidance = "code_fidelity", "Markdown"
		}
		response := s.fail(constraint, entryJSON(t, s.finding(issue, comment)), "add")
		if !strings.Contains(response["error"].(string), guidance) {
			t.Errorf("%s: correction guidance missing: %v", name, response)
		}
	}
	for _, comment := range []string{
		"### Minor Observation (Duplicate `DescribeExecution` Call)\n\n`Controller.Offer` calls it twice.",
		"Use `" + `\n` + "` as a delimiter.",
		"Use " + `\n` + "`separator`" + `\n` + " literally.",
		"The " + `C:\new\notes` + " path is unavailable.",
		"### Split\n\nUse `strings.Split(s, \"" + `\n\n` + "\")` or ``a`" + `\n\n` + "`` instead.",
		"### Fenced\n\n```go\nfmt.Print(\"" + `\n\n` + "\")\n```\n\n~~~\nprintf '" + `\n\n` + "'\n~~~\n",
		"### Indented\n\n    s = \"" + `\n\n` + "\"\n",
		"### List and quote\n\n- Example:\n\n  ```text\n  " + `\n\n` + "\n  ```\n\n> ```text\n> " + `\n\n` + "\n> ```\n",
		"### Paths\n\nPath " + `C:\new\notes\file.txt` + " and escaped " + `\\n\\n` + " stay as written; café ✓.",
		"<details>\n<summary>Notes</summary>\n\nA real paragraph.\n</details>\n",
		"<div>\nPath " + `C:\new\notes` + "\n</div>\n",
		"### Fenced html\n\n```html\n<details>\ntext" + `\n\n` + "more\n</details>\n```\n",
		"See <span>a" + `\n` + "b</span> now.\n",
		"first" + `\n` + "<https://example.com>" + `\n` + "last",
	} {
		if err := validateComment(comment); err != nil {
			t.Fatalf("valid Markdown comment rejected: %v", err)
		}
	}
	fixed := "### Duplicate call\n\nOffer calls twice."
	s.add(s.finding(issue, fixed))
	s.ok("", "finish")
	findings, err := s.result(ProviderSource{Provider: "antigravity"})
	if err != nil || len(findings) != 1 || findings[0].Comment != fixed {
		t.Fatalf("findings=%+v err=%v", findings, err)
	}
}
