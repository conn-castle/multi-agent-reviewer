package normalize

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// Keep the native input size fixed while increasing the number of findings.
// Both public boundaries must avoid parsing that entire input per selection.
func benchmarkCodeFidelityDocument(b *testing.B, count int) ([]byte, FindingDocument) {
	b.Helper()
	context := strings.Repeat("Review context.\n", 1<<16) + "\n"
	source := []byte(context + "Native code `call()` needs checking.\n")
	start := len(context)
	codeStart := start + len("Native code `")
	doc := FindingDocument{Version: ExtractionSchemaVersion, SourceSHA256: sha256Hex(source), NextID: count + 2, Complete: true,
		Selections: []FindingSelection{{ID: "entry-1", Kind: "context", Start: 0, End: start, Reason: "Background context."}}}
	for i := range count {
		doc.Selections = append(doc.Selections, FindingSelection{
			ID: fmt.Sprintf("entry-%d", i+2), Kind: "finding", Start: start, End: len(source),
			Comment:     fmt.Sprintf("### Concern %d\n\nThe `call()` needs checking.", i),
			CodeSources: []CodeSource{{Start: codeStart, End: codeStart + len("call()")}},
		})
	}
	return source, doc
}

func BenchmarkValidateExtractionCodeFidelity(b *testing.B) {
	for _, count := range []int{1, 10, 100} {
		b.Run(fmt.Sprintf("findings-%d", count), func(b *testing.B) {
			source, doc := benchmarkCodeFidelityDocument(b, count)
			raw, err := json.Marshal(doc)
			if err != nil {
				b.Fatal(err)
			}
			provider := ProviderSource{Provider: "grok", Body: source}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				if _, err := ValidateExtraction(provider, raw); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkFindingToolAddCodeFidelity(b *testing.B) {
	for _, count := range []int{1, 10, 100} {
		b.Run(fmt.Sprintf("saved-findings-%d", count), func(b *testing.B) {
			source, doc := benchmarkCodeFidelityDocument(b, count)
			raw, err := json.Marshal(doc)
			if err != nil {
				b.Fatal(err)
			}
			entry := doc.Selections[len(doc.Selections)-1]
			input, err := json.Marshal(map[string]any{
				"kind": entry.Kind, "start_index": entry.Start, "end_index": entry.End,
				"body": string(source[entry.Start:entry.End]), "code_sources": entry.CodeSources,
				"comment": "### Additional concern\n\nThe `call()` needs another check.",
			})
			if err != nil {
				b.Fatal(err)
			}
			dir := b.TempDir()
			sourcePath, statePath := filepath.Join(dir, "source.md"), filepath.Join(dir, "findings.json")
			if err := os.WriteFile(sourcePath, source, 0o600); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				b.StopTimer()
				if err := os.WriteFile(statePath, raw, 0o600); err != nil {
					b.Fatal(err)
				}
				b.StartTimer()
				if code := RunFindingTool([]string{"add"}, bytes.NewReader(input), io.Discard, io.Discard, toolEnv(sourcePath, statePath)); code != 0 {
					b.Fatalf("add exited %d", code)
				}
			}
		})
	}
}

func TestFindingCodeFidelityRevalidatesEverySavedSelection(t *testing.T) {
	passages := []string{
		"The `first()` call has a problem.\n",
		"The `middle()` call has a problem.\n",
		"The `last()` call has a problem.\n",
	}
	for corrupted := range passages {
		t.Run(fmt.Sprintf("entry-%d", corrupted+1), func(t *testing.T) {
			s := newToolSession(t, strings.Join(passages, ""))
			for i, passage := range passages {
				code := []string{"first()", "middle()", "last()"}[i]
				start, end := s.span(passage)
				s.add(map[string]any{
					"kind": "finding", "start_index": start, "end_index": end, "body": passage,
					"comment":      fmt.Sprintf("### Call %d\n\nThe `%s` call has a problem.", i+1, code),
					"code_sources": []CodeSource{sourceRef(s.body, start, code)},
				})
			}
			s.ok("", "finish")
			if findings, err := s.result(ProviderSource{Provider: "grok"}); err != nil || len(findings) != len(passages) {
				t.Fatalf("valid multi-entry extraction failed: %+v %v", findings, err)
			}
			raw, err := os.ReadFile(s.state)
			if err != nil {
				t.Fatal(err)
			}
			var doc FindingDocument
			if err := json.Unmarshal(raw, &doc); err != nil {
				t.Fatal(err)
			}
			doc.Selections[corrupted].Comment = "### Changed call\n\nThe `changed()` call has a problem."
			forged, err := json.Marshal(doc)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(s.state, forged, 0o600); err != nil {
				t.Fatal(err)
			}
			// Every invocation must revalidate saved entries before reading or
			// changing state, even when an index was used to accept them earlier.
			s.fail("state", "", "list")
			s.fail("state", "{}", "add")
			if _, err := s.result(ProviderSource{Provider: "grok"}); reviewer.Classify(err) != reviewer.InvalidOutput || !strings.Contains(err.Error(), doc.Selections[corrupted].ID) {
				t.Fatalf("corrupted selection passed host validation: %v", err)
			}
		})
	}
}

func sourceRef(source string, offset int, fragment string) CodeSource {
	at := strings.Index(source[offset:], fragment)
	if at < 0 {
		panic("missing test source fragment")
	}
	return CodeSource{Start: offset + at, End: offset + at + len(fragment)}
}

func TestFindingCodeFidelityRejectsPR33MutationBeforeSaving(t *testing.T) {
	const original = `(?:(?:\\r)?\\n){2}`
	const mutated = `(?:(?:\r)?\n){2}`
	first := "The first finding concerns a timeout."
	passage := "Regex: `" + original + "` drops the separator. Nearby `" + mutated + "` is a different example."
	s := newToolSession(t, first+"\n"+passage+"\n")
	firstID := s.add(s.finding(first, "### Timeout\n\nThe timeout is too short."))
	start, _ := s.span(passage)
	ref := sourceRef(s.body, start, original)
	bad := s.finding(passage, "### Preserve separator\n\nThe regex `"+mutated+"` drops the separator.")
	bad["code_sources"] = []CodeSource{ref}
	response := s.fail("code_fidelity", entryJSON(t, bad), "add")
	if !strings.Contains(response["error"].(string), "backslashes") || !strings.Contains(response["error"].(string), "source bytes") {
		t.Fatalf("correction guidance missing: %v", response)
	}
	entries := s.ok("", "list")["entries"].([]any)
	if len(entries) != 1 || entries[0].(map[string]any)["id"] != firstID {
		t.Fatalf("accepted entry changed: %v", entries)
	}
	good := with(bad, "comment", "### Preserve separator\n\nThe regex `"+original+"` drops the separator.")
	secondID := s.add(good)
	if secondID == firstID {
		t.Fatal("correction reused an accepted ID")
	}
	if repeated := s.ok(entryJSON(t, good), "add"); repeated["id"] != secondID || repeated["unchanged"] != true {
		t.Fatalf("identical code-linked submission changed identity: %v", repeated)
	}
	s.ok("", "finish")
	findings, err := s.result(ProviderSource{Provider: "grok"})
	if err != nil || len(findings) != 2 || !strings.Contains(findings[1].Comment, original) {
		t.Fatalf("corrected artifact rejected: %v %+v", err, findings)
	}
	// Editing durable JSON after CLI acceptance is checked by the host.
	raw, err := os.ReadFile(s.state)
	if err != nil {
		t.Fatal(err)
	}
	var doc FindingDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	doc.Selections[1].Comment = bad["comment"].(string)
	forged, _ := json.Marshal(doc)
	if _, err := ValidateExtraction(ProviderSource{Provider: "grok", Body: []byte(s.body)}, forged); reviewer.Classify(err) != reviewer.InvalidOutput || !strings.Contains(err.Error(), "code quote 1") {
		t.Fatalf("edited artifact passed host validation: %v", err)
	}
}

func TestFindingWithoutCodeKeepsIDForRepeatedEmptySources(t *testing.T) {
	s := newToolSession(t, "The timeout is too short.")
	entry := s.finding(s.body, "### Timeout\n\nThe timeout is too short.")
	entry["code_sources"] = []CodeSource{}
	first := s.add(entry)
	repeated := s.ok(entryJSON(t, entry), "add")
	if repeated["id"] != first || repeated["unchanged"] != true {
		t.Fatalf("repeating an accepted prose finding changed its ID: %v", repeated)
	}
	if entries := s.ok("", "list")["entries"].([]any); len(entries) != 1 {
		t.Fatalf("repeat created a second entry: %v", entries)
	}
}

func TestCodeSourceOffsetsAreExplicitAtCLIAndHost(t *testing.T) {
	const source = "F() can panic."
	s := newToolSession(t, source)
	comment := "### Panic\n\n`F()` can panic."
	request := func(refs string) string {
		raw, err := json.Marshal(map[string]any{
			"kind": "finding", "start_index": 0, "end_index": len(source), "body": source,
			"comment": comment, "code_sources": json.RawMessage(refs),
		})
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	valid := `[{"start_index":0,"end_index":3}]`
	cases := []struct {
		name, refs, message string
	}{
		{"missing start", `[{"end_index":3}]`, "requires start_index and end_index"},
		{"missing end", `[{"start_index":0}]`, "requires start_index and end_index"},
		{"null start", `[{"start_index":null,"end_index":3}]`, `start_index" must not be null`},
		{"spaced null start", `[{"start_index":   null,"end_index":3}]`, `start_index" must not be null`},
		{"null end", `[{"start_index":0,"end_index":null}]`, `end_index" must not be null`},
		{"repeated start", `[{"start_index":1,"start_index":0,"end_index":3}]`, `start_index" appears more than once`},
		{"repeated end", `[{"start_index":0,"end_index":2,"end_index":3}]`, `end_index" appears more than once`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			response := s.fail("input", request(tc.refs), "add")
			if !strings.Contains(response["error"].(string), tc.message) {
				t.Fatalf("rejection did not identify the range error: %v", response)
			}
		})
	}
	if entries := s.ok("", "list")["entries"].([]any); len(entries) != 0 {
		t.Fatalf("invalid range changed state: %v", entries)
	}
	if added := s.ok(request(valid), "add"); added["id"] != "entry-1" {
		t.Fatalf("valid zero start offset was rejected: %v", added)
	}
	s.ok("", "finish")
	provider := ProviderSource{Provider: "codex", Body: []byte(source)}
	if _, err := s.result(provider); err != nil {
		t.Fatalf("valid zero offset failed host validation: %v", err)
	}
	raw, err := os.ReadFile(s.state)
	if err != nil {
		t.Fatal(err)
	}
	old := []byte(`"code_sources":` + valid)
	for _, tc := range cases {
		t.Run("host "+tc.name, func(t *testing.T) {
			forged := bytes.Replace(raw, old, []byte(`"code_sources":`+tc.refs), 1)
			if bytes.Equal(forged, raw) {
				t.Fatal("test did not change the persisted code source")
			}
			if _, err := ValidateExtraction(provider, forged); reviewer.Classify(err) != reviewer.InvalidOutput {
				t.Fatalf("host accepted malformed persisted range: %v", err)
			}
		})
	}
}

func TestFindingCodeFidelityRejectsCutNativeEscapeAtCLIAndHost(t *testing.T) {
	source := "The code `\\\\n` must preserve its escape."
	s := newToolSession(t, source)
	start := strings.Index(source, `\\n`)
	entry := s.finding(source, "### Escape\n\nThe code `\\n` must preserve its escape.")
	entry["code_sources"] = []CodeSource{{Start: start + 1, End: start + 3}}
	response := s.fail("code_fidelity", entryJSON(t, entry), "add")
	if !strings.Contains(response["error"].(string), "cuts bytes") {
		t.Fatalf("partial native code needs actionable feedback: %v", response)
	}
	forged := FindingDocument{Version: ExtractionSchemaVersion, SourceSHA256: sha256Hex([]byte(source)), NextID: 2, Complete: true,
		Selections: []FindingSelection{{ID: "entry-1", Kind: "finding", Start: 0, End: len(source), Comment: entry["comment"].(string), CodeSources: entry["code_sources"].([]CodeSource)}}}
	raw, _ := json.Marshal(forged)
	if _, err := ValidateExtraction(ProviderSource{Provider: "grok", Body: []byte(source)}, raw); reviewer.Classify(err) != reviewer.InvalidOutput || !strings.Contains(err.Error(), "cuts bytes") {
		t.Fatalf("partial code bypassed host artifact check: %v", err)
	}
	entry["comment"] = "### Escape\n\nThe code `\\\\n` must preserve its escape."
	entry["code_sources"] = []CodeSource{{Start: start, End: start + len(`\\n`)}}
	s.add(entry)
	s.ok("", "finish")
}

func TestFindingCodeFidelityRejectsRawHTMLCodeAndNonCodeSourceNodes(t *testing.T) {
	source := "Native: `x()`\n\n<div>unrelated</div>\n"
	s := newToolSession(t, source)
	for _, comment := range []string{
		"### HTML\n\nUse <code>changed()</code> here.",
		"### HTML\n\n<pre>changed()</pre>",
		"### HTML\n\nUse <CODE class=\"lang\">changed()</CODE> here.",
	} {
		response := s.fail("code_fidelity", entryJSON(t, s.finding(source, comment)), "add")
		if !strings.Contains(response["error"].(string), "Markdown") {
			t.Fatalf("HTML code correction was unclear: %v", response)
		}
	}
	entry := s.finding(source, "### Preserve code\n\nThe `x()` call matters; x < y is an ordinary comparison.")
	entry["code_sources"] = []CodeSource{{Start: strings.Index(source, "`x()`"), End: len(source)}}
	s.fail("code_fidelity", entryJSON(t, entry), "add") // HTML beside the code is not whitespace.
	entry["code_sources"] = []CodeSource{{Start: strings.Index(source, "x()"), End: strings.Index(source, "x()") + len("x()")}}
	s.add(entry)
	s.ok("", "finish")
	markup := newToolSession(t, "The literal `<code>ok</code>` and x < y are examples.")
	markupEntry := markup.finding(markup.body, "### Examples\n\nThe literal `<code>ok</code>` and x < y are examples.")
	markupEntry["code_sources"] = []CodeSource{sourceRef(markup.body, 0, "<code>ok</code>")}
	markup.add(markupEntry)
	markup.ok("", "finish")
}

func TestFindingCodeFidelityMarkdownAndUTF8(t *testing.T) {
	passage := "Café: `a  b` and regex `\\\\n`.\n\n```go\nfmt.Println(\"✓\\\\n\")\n```"
	s := newToolSession(t, passage)
	comment := "### Reformat explanation\n\nThe `` a  b `` case and `\\\\n` need care.\n\n~~~go\nfmt.Println(\"✓\\\\n\")\n~~~"
	entry := s.finding(passage, comment)
	entry["code_sources"] = []CodeSource{
		sourceRef(s.body, 0, "`a  b`"),
		sourceRef(s.body, 0, "`\\\\n`"),
		sourceRef(s.body, 0, "```go\nfmt.Println(\"✓\\\\n\")\n```"),
	}
	changedSpace := with(entry, "comment", strings.Replace(comment, "a  b", "a b", 1))
	s.fail("code_fidelity", entryJSON(t, changedSpace), "add")
	brokenUTF8 := with(entry, "code_sources", []CodeSource{{Start: 3, End: 4}, entry["code_sources"].([]CodeSource)[1], entry["code_sources"].([]CodeSource)[2]})
	s.fail("code_fidelity", entryJSON(t, brokenUTF8), "add")
	s.add(entry)
	s.ok("", "finish")
	if _, err := s.result(ProviderSource{Provider: "codex"}); err != nil {
		t.Fatal(err)
	}
}

func TestFindingCodeFidelitySupersetRangeGuidanceAtCLIAndHost(t *testing.T) {
	cases := []struct {
		name, source, quoted, content string
	}{
		{"preceding prose", "Native: `x()`", "`x()`", "x()"},
		{"following prose", "`x()` needs checking.", "`x()`", "x()"},
		{"following HTML", "`x()`\n\n<div>unrelated</div>\n", "`x()`", "x()"},
		{"fenced block with prose", "Native:\n\n```go\nx()\n```\n", "```go\nx()\n```", "x()\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newToolSession(t, tc.source)
			entry := s.finding(tc.source, "### Preserve code\n\nCheck this code:\n\n"+tc.quoted)
			entry["code_sources"] = []CodeSource{{Start: 0, End: len(tc.source)}}
			response := s.fail("code_fidelity", entryJSON(t, entry), "add")
			message := response["error"].(string)
			if !strings.Contains(message, "narrow the range") || !strings.Contains(message, "complete code content") || strings.Contains(message, "changes native source bytes") {
				t.Fatalf("faithful code with surrounding non-code needs range guidance: %v", response)
			}
			doc := FindingDocument{Version: ExtractionSchemaVersion, SourceSHA256: sha256Hex([]byte(tc.source)), NextID: 2, Complete: true,
				Selections: []FindingSelection{{ID: "entry-1", Kind: "finding", Start: 0, End: len(tc.source), Comment: entry["comment"].(string), CodeSources: entry["code_sources"].([]CodeSource)}}}
			forged, err := json.Marshal(doc)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := ValidateExtraction(ProviderSource{Provider: "grok", Body: []byte(tc.source)}, forged); reviewer.Classify(err) != reviewer.InvalidOutput || !strings.Contains(err.Error(), "narrow the range") {
				t.Fatalf("host needs the same range guidance: %v", err)
			}
			changed := with(entry, "comment", strings.Replace(entry["comment"].(string), "x()", "y()", 1))
			response = s.fail("code_fidelity", entryJSON(t, changed), "add")
			if !strings.Contains(response["error"].(string), "copy the original code exactly") {
				t.Fatalf("changed code must still receive fidelity guidance: %v", response)
			}
			entry["code_sources"] = []CodeSource{sourceRef(tc.source, 0, tc.content)}
			s.add(entry)
			s.ok("", "finish")
			if _, err := s.result(ProviderSource{Provider: "grok"}); err != nil {
				t.Fatalf("narrowed range failed host validation: %v", err)
			}
		})
	}
}

func TestFindingCodeFidelityContainerContentAtCLIAndHost(t *testing.T) {
	cases := []struct {
		name, source, content, quoted string
	}{
		{
			name:    "list fenced block",
			source:  "1. **[P1] Bug** in loop:\n   ```go\n   x := 1\n   y := 2\n   ```\n",
			content: "x := 1\n   y := 2\n",
			quoted:  "```go\nx := 1\ny := 2\n```",
		},
		{
			name:    "blockquote fenced block",
			source:  "> The loop is incorrect:\n> ```go\n> x := 1\n> y := 2\n> ```\n",
			content: "x := 1\n> y := 2\n",
			quoted:  "```go\nx := 1\ny := 2\n```",
		},
		{
			name:    "multiline inline code",
			source:  "The code `x := 1\ny := 2` is incorrect.\n",
			content: "x := 1\ny := 2",
			quoted:  "`x := 1 y := 2`",
		},
		{
			name:    "CRLF multiline native inline code",
			source:  "The code `x := 1\r\ny := 2` is incorrect.\r\n",
			content: "x := 1\r\ny := 2",
			quoted:  "`x := 1 y := 2`",
		},
		{
			name:    "CRLF multiline quoted inline code",
			source:  "The code `x := 1 y := 2` is incorrect.\n",
			content: "x := 1 y := 2",
			quoted:  "`x := 1\r\ny := 2`",
		},
		{
			name:    "inline delimiters with surrounding whitespace",
			source:  "The code is incorrect:\n\n`x := 1 y := 2` \n",
			content: "\n\n`x := 1 y := 2` \n",
			quoted:  "`x := 1 y := 2`",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newToolSession(t, tc.source)
			comment := "### Loop\n\nThe loop is incorrect:\n\n" + tc.quoted
			entry := s.finding(tc.source, comment)
			// Literal source fragments and expected rendered code are independent
			// of the validator's parser. Container markers remain in the range.
			entry["code_sources"] = []CodeSource{sourceRef(tc.source, 0, tc.content)}
			id := s.add(entry)
			if repeated := s.ok(entryJSON(t, entry), "add"); repeated["id"] != id || repeated["unchanged"] != true {
				t.Fatalf("identical container code changed identity: %v", repeated)
			}
			s.ok("", "finish")
			findings, err := s.result(ProviderSource{Provider: "grok"})
			if err != nil || len(findings) != 1 || findings[0].Comment != comment || findings[0].Text != tc.source {
				t.Fatalf("faithful code failed host validation: %+v %v", findings, err)
			}

			raw, err := os.ReadFile(s.state)
			if err != nil {
				t.Fatal(err)
			}
			var doc FindingDocument
			if err := json.Unmarshal(raw, &doc); err != nil {
				t.Fatal(err)
			}
			doc.Selections[0].Comment = strings.Replace(comment, "y := 2", "y := 3", 1)
			forged, _ := json.Marshal(doc)
			if _, err := ValidateExtraction(ProviderSource{Provider: "grok", Body: []byte(tc.source)}, forged); reviewer.Classify(err) != reviewer.InvalidOutput {
				t.Fatalf("changed container code passed host validation: %v", err)
			}
			fresh := newToolSession(t, tc.source)
			bad := with(entry, "comment", doc.Selections[0].Comment)
			fresh.fail("code_fidelity", entryJSON(t, bad), "add")
		})
	}
}

func TestRetainedV4ExtractionRequiresLegacyInstructionVersion(t *testing.T) {
	const source = "The pattern `\\\\n` is significant."
	doc := FindingDocument{Version: "source-extraction.v4", SourceSHA256: sha256Hex([]byte(source)), NextID: 2, Complete: true,
		Selections: []FindingSelection{{ID: "entry-1", Kind: "finding", Start: 0, End: len(source), Comment: "### Pattern\n\nThe pattern `\\n` is significant."}}}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	provider := ProviderSource{Provider: "grok", Body: []byte(source)}
	if _, err := ValidateExtraction(provider, raw); reviewer.Classify(err) != reviewer.InvalidOutput {
		t.Fatalf("v4 artifact bypassed live v5 contract: %v", err)
	}
	retained, err := ValidateExtractionForInstruction(provider, raw, LegacyExtractionInstructionVersion)
	if err != nil || len(retained) != 1 || retained[0].Comment != doc.Selections[0].Comment {
		t.Fatalf("historical evidence was rewritten or rejected: %+v %v", retained, err)
	}
	if _, err := ValidateExtractionForInstruction(provider, raw, ExtractionInstructionVersion); reviewer.Classify(err) != reviewer.InvalidOutput {
		t.Fatalf("v7 instruction accepted v4 evidence: %v", err)
	}
	doc.Selections[0].Comment = "### Pattern\n\n<code>historical()</code>"
	legacyHTML, _ := json.Marshal(doc)
	if _, err := ValidateExtractionForInstruction(provider, legacyHTML, LegacyExtractionInstructionVersion); err != nil {
		t.Fatalf("new HTML rule was applied retroactively to v4 evidence: %v", err)
	}
	withNewField := strings.Replace(string(raw), `"kind":"finding"`, `"kind":"finding","code_sources":null`, 1)
	if _, err := ValidateExtractionForInstruction(provider, []byte(withNewField), LegacyExtractionInstructionVersion); reviewer.Classify(err) != reviewer.InvalidOutput {
		t.Fatalf("v4 evidence accepted a field its original strict decoder rejected: %v", err)
	}
	s := newToolSession(t, source)
	if err := os.WriteFile(s.state, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	s.fail("state", "", "list")
}
