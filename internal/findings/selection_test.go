package findings

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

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
			for _, start := range tc.starts {
				at := strings.Index(text, start)
				if at < 0 || strings.Count(text, start) != 1 {
					t.Fatalf("ambiguous golden issue %s", start)
				}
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
			env := coreToolEnv(input, state)
			expected := map[int]string{}
			for i := len(boundaries) - 2; i >= 0; i-- {
				start, end := boundaries[i], boundaries[i+1]
				entry := coreEntry{Kind: types[start], Start: start, End: end, Body: text[start:end]}
				if entry.Kind == "context" {
					entry.Reason = "Audited introduction or concluding assessment"
				} else {
					expected[start] = text[start:end]
					entry.Comment = fmt.Sprintf("### Issue at byte %d\n\nNormalized comment.", start)
				}
				payload, _ := json.Marshal(entry)
				var out bytes.Buffer
				if RunFindingTool([]string{"add"}, bytes.NewReader(payload), &out, &out, env) != 0 {
					t.Fatalf("add: %s", out.String())
				}
			}
			var out bytes.Buffer
			if RunFindingTool([]string{"finish"}, strings.NewReader(""), &out, &out, env) != 0 {
				t.Fatalf("finish: %s", out.String())
			}
			raw, _ := os.ReadFile(state)
			findings, err := ValidateNormalization(ProviderSource{Provider: "grok", Body: source}, raw)
			if err != nil || len(findings) != len(tc.starts) {
				t.Fatalf("lost issues: %v count=%d", err, len(findings))
			}
			for _, f := range findings {
				if f.Text != expected[f.Start] || f.Comment != fmt.Sprintf("### Issue at byte %d\n\nNormalized comment.", f.Start) {
					t.Fatalf("rewrote issue at byte %d", f.Start)
				}
			}
		})
	}
}
