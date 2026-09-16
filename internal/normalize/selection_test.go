package normalize

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

type selectionContractRunner struct{ body string }

func (r selectionContractRunner) Normalize(_ context.Context, req Request) error {
	return os.WriteFile(req.OutputPath, []byte(r.body), 0600)
}

func TestPipelineRejectsOldCopiedBodyContract(t *testing.T) {
	input, _ := ComposeModelInput([]ProviderSource{{Provider: "grok", Classification: "success", Body: []byte("Exact native text.")}}, []byte(hunkDiff))
	result, err := RunPipeline(context.Background(), selectionContractRunner{`{"segments":[{"text":"Exact native text.","kind":"finding"}]}`}, PipelineWork{Model: "configured", Reasoning: "high", WorkDir: t.TempDir(), ModelInput: input, Diff: []byte(hunkDiff), Schemas: testSchemas(t)})
	if err == nil || result.Final != nil || len(result.Log) != 1 {
		t.Fatalf("accepted legacy output or lost evidence: %v", err)
	}
	if result.Log[0].Input != "Exact native text." {
		t.Fatal("did not retain original Markdown")
	}
}

// Issue starts are independently enumerated from native reviews. This tests
// source preservation through the actual CLI boundary, not model accuracy.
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
			source, err := os.ReadFile("testdata/" + tc.file)
			if err != nil {
				t.Fatal(err)
			}
			text := string(source)
			types := map[int]string{0: "context"}
			var offsets []int
			for _, start := range tc.starts {
				at := strings.Index(text, start)
				if at < 0 || strings.Count(text, start) != 1 {
					t.Fatalf("ambiguous golden issue %s", start)
				}
				offsets = append(offsets, at)
				types[at] = "finding"
			}
			if tc.file == "pr23-first-grok.txt" {
				types[strings.Index(text, "## What looks solid")] = "context"
			}
			if tc.tail != "" {
				at := strings.Index(text, tc.tail)
				if at < 0 {
					t.Fatal("missing golden tail")
				}
				types[at] = "context"
			}
			var boundaries []int
			for at := range types {
				boundaries = append(boundaries, at)
			}
			sort.Ints(boundaries)
			boundaries = append(boundaries, len(source))
			dir := t.TempDir()
			input := writeFile(t, dir, "source.md", text)
			state := filepath.Join(dir, "findings.json")
			env := toolEnv(input, state)
			expected := map[int]string{}
			for i := len(boundaries) - 2; i >= 0; i-- {
				start, end := boundaries[i], boundaries[i+1]
				kind := types[start]
				args := []string{"add", "--kind", kind}
				if kind == "context" {
					args = append(args, "--reason", "Audited introduction or concluding assessment")
				} else {
					expected[start] = text[start:end]
				}
				var out bytes.Buffer
				if RunFindingTool(args, strings.NewReader(text[start:end]), &out, &out, env) != 0 {
					t.Fatalf("add: %s", out.String())
				}
			}
			var out bytes.Buffer
			if RunFindingTool([]string{"finish"}, strings.NewReader(""), &out, &out, env) != 0 {
				t.Fatalf("finish: %s", out.String())
			}
			raw, _ := os.ReadFile(state)
			findings, err := toolFindings(ProviderSource{Provider: "grok", Body: source}, raw)
			if err != nil || len(findings) != len(tc.starts) {
				t.Fatalf("lost issues: %v count=%d", err, len(findings))
			}
			for i, f := range findings {
				if f.Text != expected[offsets[i]] {
					t.Fatalf("rewrote issue %d", i)
				}
			}
		})
	}
}
