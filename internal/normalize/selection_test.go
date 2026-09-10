package normalize

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestSourceSelectionsAssembleVerbatimWithoutModelCopy(t *testing.T) {
	source := "Intro.## First\r\nUnicode λ & `x`\r\n```go\r\n}\r\n```\r\n## Second\nExact [link](file.go).\n"
	findings, err := selectedFindings(ProviderSource{Provider: "grok", Body: []byte(source)}, []SourceSelection{
		{StartLine: 1, Kind: "context", Reason: "Introduction"},
		{StartLine: 1, StartAnchor: "## First", Kind: "finding"},
		{StartLine: 6, Kind: "finding"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 2 || findings[0].Text != "## First\r\nUnicode λ & `x`\r\n```go\r\n}\r\n```\r\n" || findings[1].Text != "## Second\nExact [link](file.go).\n" {
		t.Fatalf("changed source: %+v", findings)
	}
}

func TestSourceSelectionRejectsAmbiguityGapsAndReordering(t *testing.T) {
	source := ProviderSource{Provider: "grok", Body: []byte("same same\nsecond\n")}
	for _, selections := range [][]SourceSelection{
		{{StartLine: 1, StartAnchor: "same", Kind: "finding"}},
		{{StartLine: 2, Kind: "finding"}},
		{{StartLine: 1, Kind: "finding"}, {StartLine: 1, Kind: "finding"}},
		{{StartLine: 3, Kind: "finding"}},
		{{StartLine: 1, Kind: "finding"}, {StartLine: 2, StartAnchor: "invented", Kind: "finding"}},
		{{StartLine: 1, Kind: "uncertain"}},
	} {
		if _, err := selectedFindings(source, selections); err == nil {
			t.Fatalf("accepted invalid boundary: %+v", selections)
		}
	}
}

func TestSourceSelectionRejectsOverlappingAnchors(t *testing.T) {
	_, err := selectedFindings(ProviderSource{Provider: "grok", Body: []byte("aaa\n")}, []SourceSelection{
		{StartLine: 1, StartAnchor: "aa", Kind: "finding"},
	})
	if err == nil {
		t.Fatal("accepted overlapping boundary anchor")
	}
}

type selectionContractRunner struct{ output string }

func (r selectionContractRunner) Normalize(_ context.Context, req Request) error {
	return os.WriteFile(req.OutputPath, []byte(r.output), 0600)
}

func TestNumberedExtractionInputRejectsBeforeMarshal(t *testing.T) {
	body := bytes.Repeat([]byte("x\n"), 3<<20)
	if !numberedSourceExceedsLimit("grok", body) {
		t.Fatal("expanded short lines were not bounded before JSON marshaling")
	}
}

func TestNumberedExtractionInputStaysWithinModelLimit(t *testing.T) {
	body := bytes.Repeat([]byte("x\n"), 512*1024)
	input, err := findingModelInput(map[string]any{"provider": "grok", "lines": sourceLineTexts(body)})
	if err != nil {
		t.Fatal(err)
	}
	if len(input) > ModelInputLimitBytes {
		t.Fatalf("compact lines exceeded model input: %d", len(input))
	}
	var parsed struct {
		Lines []string `json:"lines"`
	}
	if json.Unmarshal(input, &parsed) != nil || len(parsed.Lines) != len(body)/2 {
		t.Fatalf("lost line array: n=%d", len(parsed.Lines))
	}
}

func TestPipelineRejectsOldCopiedBodyContract(t *testing.T) {
	input, _ := ComposeModelInput([]ProviderSource{{Provider: "grok", Classification: "success", Body: []byte("Exact native text.")}}, []byte(hunkDiff))
	result, err := RunPipeline(context.Background(), selectionContractRunner{`{"segments":[{"text":"Exact native text.","kind":"finding"}]}`}, PipelineWork{Model: "configured", Reasoning: "high", WorkDir: t.TempDir(), ModelInput: input, Diff: []byte(hunkDiff), Schemas: testSchemas(t)})
	if err == nil || result.Final != nil || len(result.Log) != 1 {
		t.Fatalf("accepted body or lost failed call: %v", err)
	}
	var inputObject map[string]json.RawMessage
	if json.Unmarshal([]byte(result.Log[0].Input), &inputObject) != nil || inputObject["lines"] == nil || inputObject["source"] != nil {
		t.Fatal("did not present numbered source")
	}
	if !strings.Contains(string(result.LogBytes), "Exact native text.") {
		t.Fatal("failed input/output evidence lost")
	}
}

// These manually enumerated issue starts come from the retained native reviews,
// not from extraction output. The test proves exact host assembly/accounting;
// native model selection accuracy is a separate qualification gate.
func TestPR23NativeSourceSelectionInventory(t *testing.T) {
	cases := []struct {
		file   string
		starts []string
		tail   string
	}{
		{"pr23-first-antigravity.txt", []string{"#### 1. Inverted", "#### 2. Per-Line", "#### 3. Strict", "#### 4. Byte-by-Byte", "#### 5. Relative"}, "### Verification Assessment"},
		{"pr23-first-grok.txt", []string{"### 1. Timing", "### 2. Evidence", "### 3. Evidence", "### 4. Quote-based", "### 5. One provider", "- `sourceQuoteMatches`", "- Leftover draft/disposition"}, "The extract/group design"},
		{"pr23-last-antigravity.txt", []string{"1. **Status File", "2. **Repeated I/O", "3. **Redundant Manifest", "4. **Per-Line", "5. **Schema Pattern"}, ""},
		{"pr23-last-grok.txt", []string{"## Timeout and cancellation", "## Local evidence recheck", "## Stage timing failures", "## Evidence capture holds", "## `review` does not", "## Grok and Antigravity"}, "The grouping host checks"},
	}
	for _, tc := range cases {
		t.Run(tc.file, func(t *testing.T) {
			body, err := os.ReadFile("testdata/" + tc.file)
			if err != nil {
				t.Fatal(err)
			}
			text := string(body)
			selections := []SourceSelection{{StartLine: 1, Kind: "context", Reason: "Native introduction"}}
			var offsets []int
			var ends []int
			for _, start := range tc.starts {
				at := strings.Index(text, start)
				if at < 0 || strings.Count(text, start) != 1 {
					t.Fatalf("ambiguous golden issue %s", start)
				}
				offsets = append(offsets, at)
				if len(ends) < len(offsets)-1 {
					ends = append(ends, at)
				}
				if tc.file == "pr23-first-grok.txt" && start == "- `sourceQuoteMatches`" {
					contextAt := strings.Index(text, "## What looks solid")
					ends[len(ends)-1] = contextAt
					selections = append(selections, SourceSelection{StartLine: strings.Count(text[:contextAt], "\n") + 1, Kind: "context", Reason: "Positive assessment before residual suggestions"})
				}
				line := strings.Count(text[:at], "\n") + 1
				anchor := ""
				if at > 0 && text[at-1] != '\n' {
					anchor = start
				}
				selections = append(selections, SourceSelection{StartLine: line, StartAnchor: anchor, Kind: "finding"})
			}
			end := len(text)
			if tc.tail != "" {
				end = strings.Index(text, tc.tail)
				if end < 0 {
					t.Fatal("missing golden tail")
				}
				selections = append(selections, SourceSelection{StartLine: strings.Count(text[:end], "\n") + 1, Kind: "context", Reason: "Concluding assessment"})
			}
			ends = append(ends, end)
			findings, err := selectedFindings(ProviderSource{Provider: "grok", Body: body}, selections)
			if err != nil || len(findings) != len(tc.starts) {
				t.Fatalf("lost original issues: %v", err)
			}
			for i, f := range findings {
				if f.Text != text[offsets[i]:ends[i]] {
					t.Fatalf("rewrote issue %d", i)
				}
			}
		})
	}
}
