package normalize

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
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

func TestFindingHelpSucceedsWithoutReadingOrChangingSession(t *testing.T) {
	for _, args := range [][]string{{"--help"}, {"-h"}, {"help"}, {"add", "--help"}, {"list", "--help"}, {"remove", "--help"}, {"finish", "--help"}} {
		var output bytes.Buffer
		getenv := func(string) string { t.Fatal("help accessed session"); return "" }
		if code := RunFindingTool(args, nil, &output, io.Discard, getenv); code != 0 {
			t.Fatalf("%v: %s", args, output.String())
		}
		for _, flag := range []string{"--kind", "--reason", "--path", "--line", "--old-code", "--quote", "--within", "--id"} {
			if !strings.Contains(output.String(), flag) {
				t.Fatalf("help omitted %s", flag)
			}
		}
	}
}

func TestFindingToolPreservesTextAndRepairsWithoutRegeneration(t *testing.T) {
	dir := t.TempDir()
	body := "Introduction.\r\n\r\nFirst issue: unsafe `$(echo nope)`.\r\n```go\r\npanic(\"bad\")\r\n```\r\n\r\nSecond issue — missing cleanup.\r\n"
	source := writeFile(t, dir, "source.md", body)
	state := filepath.Join(dir, "findings.json")
	call := func(want int, text string, args ...string) string {
		t.Helper()
		var out bytes.Buffer
		got := RunFindingTool(args, strings.NewReader(text), &out, io.Discard, toolEnv(source, state))
		if got != want {
			t.Fatalf("%v: code %d, want %d: %s", args, got, want, out.String())
		}
		return out.String()
	}
	call(1, "rewritten finding", "add")
	call(0, "Second issue — missing cleanup.\r\n", "add")
	before, _ := os.ReadFile(state)
	call(0, "Second issue — missing cleanup.\r\n", "add")
	after, _ := os.ReadFile(state)
	if !bytes.Equal(before, after) {
		t.Fatal("idempotent retry changed accepted state")
	}
	call(1, "Second issue — missing cleanup.\r\n", "add", "--path", "other.go")
	call(1, "", "finish")
	remaining := call(0, "", "list")
	if !strings.Contains(remaining, "Introduction.") {
		t.Fatal("remaining source absent")
	}
	call(0, "First issue: unsafe `$(echo nope)`.\r\n```go\r\npanic(\"bad\")\r\n```\r\n", "add")
	call(1, "Introduction.", "add", "--kind", "context")
	call(0, "Introduction.", "add", "--kind", "context", "--reason", "Introductory prose")
	call(0, "", "finish")
	raw, _ := os.ReadFile(state)
	findings, err := toolFindings(ProviderSource{Provider: "claude", Model: "selected", Attempt: "attempt-1", Body: []byte(body)}, raw)
	if err != nil || len(findings) != 2 {
		t.Fatalf("%+v %v", findings, err)
	}
	if !strings.HasPrefix(findings[0].Text, "First issue:") || findings[1].Text != "Second issue — missing cleanup.\r\n" {
		t.Fatal("original bytes or source ordering lost")
	}
	if findings[0].Provider != "claude" || findings[0].Attempt != "attempt-1" {
		t.Fatal("host provenance lost")
	}
	var doc FindingDocument
	json.Unmarshal(raw, &doc)
	call(0, "", "remove", "--id", doc.Selections[0].ID)
	raw, _ = os.ReadFile(state)
	if _, err := toolFindings(ProviderSource{Provider: "claude", Body: []byte(body)}, raw); err == nil {
		t.Fatal("editing a finished result left it publishable")
	}
}

func TestFindingToolRejectsAmbiguityAndHostRejectsForgery(t *testing.T) {
	dir := t.TempDir()
	source := writeFile(t, dir, "source.md", "Repeated. Repeated.")
	state := filepath.Join(dir, "findings.json")
	var out bytes.Buffer
	if RunFindingTool([]string{"add"}, strings.NewReader("Repeated."), &out, io.Discard, toolEnv(source, state)) == 0 || !strings.Contains(out.String(), "2 places") {
		t.Fatal("ambiguous text accepted or error not visible")
	}
	doc := FindingDocument{Version: findingDocumentVersion, SourceSHA256: sha256Hex([]byte("Repeated. Repeated.")), Complete: true, Selections: []FindingSelection{{ID: "text-0-9", Start: 0, End: 9, Kind: "finding"}}}
	if _, err := validateFindingDocument([]byte("Repeated. Repeated."), doc, true); err == nil {
		t.Fatal("forged completion hid remaining finding")
	}
	doc.SourceSHA256 = "wrong"
	if _, err := validateFindingDocument([]byte("Repeated. Repeated."), doc, true); err == nil {
		t.Fatal("source mutation accepted")
	}
}

func TestFindingToolRepeatedSeparatorsUseListedPassageIDs(t *testing.T) {
	dir := t.TempDir()
	source := writeFile(t, dir, "source.md", "First.\n---\nSecond.\n---\nSummary.")
	state := filepath.Join(dir, "findings.json")
	call := func(text string, args ...string) string {
		t.Helper()
		var out bytes.Buffer
		if RunFindingTool(args, strings.NewReader(text), &out, io.Discard, toolEnv(source, state)) != 0 {
			t.Fatalf("%v: %s", args, out.String())
		}
		return out.String()
	}
	for _, text := range []string{"First.", "Second.", "Summary."} {
		call(text, "add")
	}
	for i := 0; i < 2; i++ {
		var listing struct {
			Unaccounted []findingGap `json:"unaccounted"`
		}
		if err := json.Unmarshal([]byte(call("", "list")), &listing); err != nil {
			t.Fatal(err)
		}
		call("---", "add", "--kind", "context", "--reason", "Section separator", "--within", listing.Unaccounted[0].ID)
	}
	call("", "finish")
	raw, _ := os.ReadFile(state)
	findings, err := toolFindings(ProviderSource{Provider: "grok", Body: []byte("First.\n---\nSecond.\n---\nSummary.")}, raw)
	if err != nil || len(findings) != 3 || findings[0].Text != "First." {
		t.Fatalf("%+v %v", findings, err)
	}
}

func TestFindingToolHeredocNewlineMatchesScopedGap(t *testing.T) {
	dir := t.TempDir()
	source := writeFile(t, dir, "source.md", "The defect is here.\nKeep this.\nThe defect is here.")
	state := filepath.Join(dir, "findings.json")
	call := func(want int, text string, args ...string) string {
		t.Helper()
		var out bytes.Buffer
		got := RunFindingTool(args, strings.NewReader(text), &out, io.Discard, toolEnv(source, state))
		if got != want {
			t.Fatalf("%v: code %d, want %d: %s", args, got, want, out.String())
		}
		return out.String()
	}
	call(0, "Keep this.\n", "add", "--kind", "context", "--reason", "Separator")
	var listing struct {
		Unaccounted []findingGap `json:"unaccounted"`
	}
	if err := json.Unmarshal([]byte(call(0, "", "list")), &listing); err != nil || len(listing.Unaccounted) < 2 {
		t.Fatalf("listing=%+v err=%v", listing, err)
	}
	gap := listing.Unaccounted[len(listing.Unaccounted)-1]
	if got := call(0, "The defect is here.\n", "add", "--within", gap.ID); !strings.Contains(got, "text-") {
		t.Fatalf("scoped heredoc rejected: %s", got)
	}
}

func TestFindingToolConcurrentAdds(t *testing.T) {
	dir := t.TempDir()
	source := writeFile(t, dir, "source.md", "First issue.\nSecond issue.")
	state := filepath.Join(dir, "findings.json")
	var wg sync.WaitGroup
	for _, text := range []string{"First issue.", "Second issue."} {
		wg.Add(1)
		go func(text string) {
			defer wg.Done()
			if RunFindingTool([]string{"add"}, strings.NewReader(text), io.Discard, io.Discard, toolEnv(source, state)) != 0 {
				t.Error("concurrent add failed")
			}
		}(text)
	}
	wg.Wait()
	if RunFindingTool([]string{"finish"}, strings.NewReader(""), io.Discard, io.Discard, toolEnv(source, state)) != 0 {
		t.Fatal("lost concurrent accepted item")
	}
}

func saveTestFinding(sourcePath, statePath string) error {
	body, err := os.ReadFile(sourcePath)
	if err != nil {
		return err
	}
	var out bytes.Buffer
	if RunFindingTool([]string{"add"}, bytes.NewReader(body), &out, io.Discard, toolEnv(sourcePath, statePath)) != 0 {
		return &testToolError{out.String()}
	}
	if RunFindingTool([]string{"finish"}, strings.NewReader(""), &out, io.Discard, toolEnv(sourcePath, statePath)) != 0 {
		return &testToolError{out.String()}
	}
	return nil
}

type testToolError struct{ message string }

func (e *testToolError) Error() string { return e.message }
