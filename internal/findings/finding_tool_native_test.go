package findings

import (
	"bytes"
	"context"
	"encoding/json"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestFindingCLITaskResponsesRetainCanonicalEvidence(t *testing.T) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "reviewer")
	build := exec.Command("go", "build", "-o", binary, "./cmd/reviewer")
	build.Dir = repoRoot(t)
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, out)
	}
	body := "Intro.\nFinding."
	source := writeFile(t, dir, "source.md", body)
	state := filepath.Join(dir, "finding-state.json")
	run := func(input any, args ...string) map[string]json.RawMessage {
		t.Helper()
		cmd := exec.Command(binary, append([]string{"findings"}, args...)...)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "MAR_FINDINGS_SOURCE=" + source, "MAR_FINDINGS_STATE=" + state}
		if input != nil {
			payload, _ := json.Marshal(input)
			cmd.Stdin = bytes.NewReader(payload)
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %v %s", args, err, out)
		}
		var response map[string]json.RawMessage
		if err := json.Unmarshal(out, &response); err != nil {
			t.Fatal(err)
		}
		return response
	}
	context := map[string]any{"kind": "context", "start_index": 0, "end_index": 6, "body": "Intro.", "reason": "Introduction."}
	if got := run(context, "add"); len(got) != 2 || string(got["id"]) != `"entry-1"` {
		t.Fatal("add echoed unnecessary submission fields")
	}
	finding := map[string]any{"kind": "finding", "start_index": 7, "end_index": 15, "body": "Finding.", "comment": "### Finding\n\nA concern."}
	if got := run(finding, "add"); len(got) != 2 || string(got["id"]) != `"entry-2"` {
		t.Fatal("add response contains optional empty diagnostics")
	}
	before, err := os.ReadFile(state)
	if err != nil {
		t.Fatal(err)
	}
	if got := run(finding, "add"); len(got) != 3 || string(got["unchanged"]) != "true" {
		t.Fatal("repeat lost accepted-state acknowledgement")
	}
	if after, _ := os.ReadFile(state); !bytes.Equal(before, after) {
		t.Fatal("repeat changed canonical state")
	}
	finding["comment"] = "### Distinct concern\n\nAnother concern."
	if got := run(finding, "add"); string(got["same_range"]) != `["entry-2"]` {
		t.Fatal("same-range diagnostic lost")
	}
	listed := run(nil, "list")
	var entries []map[string]json.RawMessage
	if err := json.Unmarshal(listed["entries"], &entries); err != nil {
		t.Fatal(err)
	}
	if len(entries) != 3 || entries[0]["same_range"] != nil || string(entries[1]["start_index"]) != "7" || string(entries[1]["same_range"]) != `["entry-3"]` {
		t.Fatal("list lost task ranges or contains empty optional fields")
	}
	if len(run(nil, "remove", "--id", "entry-3")) != 2 {
		t.Fatal("remove response changed")
	}
	finished := run(nil, "finish")
	if len(finished) != 2 || string(finished["complete"]) != "true" {
		t.Fatal("finish returned analytic counts instead of completion")
	}
	raw, err := os.ReadFile(state)
	if err != nil {
		t.Fatal(err)
	}
	var doc FindingDocument
	if json.Unmarshal(raw, &doc) != nil || doc.Version != NormalizationSchemaVersion || doc.SourceSHA256 != sha256Hex([]byte(body)) || doc.NextID != 4 || !doc.Complete || len(doc.Selections) != 2 {
		t.Fatal("canonical persistence metadata lost")
	}
	findings, err := ValidateNormalization(ProviderSource{Provider: reviewer.Codex, Body: []byte(body)}, raw)
	if err != nil || len(findings) != 1 || findings[0].Text != "Finding." || findings[0].ID != "codex-entry-2" {
		t.Fatalf("persisted linkage: %v", err)
	}
}

func TestNativeNormalizationUsesCLIAndResumesUnfinishedWork(t *testing.T) {
	for _, empty := range []bool{false, true} {
		name := "partial-state"
		if empty {
			name = "no-state"
		}
		t.Run(name, func(t *testing.T) { testNativeNormalizationResume(t, empty) })
	}
}

func testNativeNormalizationResume(t *testing.T, empty bool) {
	dir := t.TempDir()
	build := exec.Command("go", "build", "-o", filepath.Join(dir, "reviewer"), "./cmd/reviewer")
	build.Dir = repoRoot(t)
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, out)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("AWS_ACCESS_KEY_ID", "must-not-reach-provider")
	t.Setenv("MAR_DATABASE_URL", "must-not-reach-provider")
	cfg, req := correctionFixture(t, nil)
	req.Operation = OpNormalize
	req.InputPath = writeFile(t, dir, "source.md", "First issue.\nSecond issue.\n")
	fixture := `#!/bin/sh
set -eu
if [ "${1:-}" = --version ]; then echo 'codex-cli 0.153.0'; exit; fi
test -z "${AWS_ACCESS_KEY_ID:-}"
test -z "${MAR_DATABASE_URL:-}"
resume=false
while [ "$#" -gt 0 ]; do
  case "$1" in
    resume) resume=true;;
    --output-schema) exit 8;;
    --output-last-message) shift; dest=$1;;
  esac
  shift
done
prompt=$(cat)
if [ "$resume" = true ]; then
  case "$prompt" in *'reviewer findings'*) ;; *) exit 7;; esac
  reviewer findings list >&2
  if [ ! -f "$MAR_FINDINGS_STATE" ]; then printf '%s\n' @FIRST@ | reviewer findings add >&2; fi
  printf '%s\n' '{"kind":"finding","start_index":13,"end_index":26,"body":"Second issue.","comment":"### Second issue\n\nSecond issue."}' | reviewer findings add >&2
  sleep 2
  reviewer findings finish >&2
else
  if printf '%s\n' '{"kind":"finding","start_index":0,"end_index":13,"body":"Invented text","comment":"### Invented\n\nInvented."}' | reviewer findings add >&2; then exit 6; fi
  printf '%s\n' @FIRST@ | reviewer findings add >&2
fi
printf '%s\n' '{"type":"thread.started","thread_id":"11111111-1111-4111-8111-111111111111"}'
printf '%s\n' '{"type":"item.completed","item":{"type":"agent_message","text":"Chat prose is not the artifact."}}'
printf '%s\n' '{"type":"turn.completed","usage":{"input_tokens":1,"output_tokens":1}}'
`
	if empty {
		fixture = strings.Replace(fixture, "  printf '%s\\n' @FIRST@ | reviewer findings add >&2\nfi", "  :\nfi", 1)
	}
	fixture = strings.ReplaceAll(fixture, "@FIRST@", `'{"kind":"finding","start_index":0,"end_index":12,"body":"First issue.","comment":"### First issue\n\nFirst issue."}'`)
	providerBinary := writeFile(t, dir, "codex", fixture)
	cfg.Binary = ""
	if err := os.Chmod(providerBinary, 0700); err != nil {
		t.Fatal(err)
	}
	ref := &reviewer.EvidenceReference{}
	cfg.Evidence = &reviewer.EvidenceConfig{Directory: filepath.Join(dir, "evidence"), Prefix: "native", Provider: reviewer.Codex, Operation: "extract", Result: ref}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := NewDispatch(cfg).Run(ctx, req); err != nil {
		// TempDir cleanup removes this synthetic fixture's private dispatch
		// records. Keep bounded failure diagnostics in the test log first.
		indexRaw, readErr := readBoundedFile(filepath.Join(dir, "evidence", "index.json"), 1<<20, "fixture evidence index")
		var index reviewer.EvidenceIndex
		if readErr == nil {
			readErr = json.Unmarshal(indexRaw, &index)
		}
		if readErr != nil {
			t.Logf("fixture evidence index unavailable: %v", readErr)
		}
		logged := 0
		for _, chunk := range index.Chunks {
			if chunk.Stream != "dispatch-dispatch.json" && chunk.Stream != "dispatch-provider.stderr" {
				continue
			}
			if logged == 16 {
				t.Log("fixture diagnostics truncated after 16 chunks")
				break
			}
			logged++
			body, readErr := readBoundedFile(filepath.Join(dir, "evidence", filepath.Base(chunk.Key)), 64<<10, "fixture evidence chunk")
			if readErr != nil {
				t.Logf("fixture invocation %d %s unavailable: %v", chunk.Invocation, chunk.Stream, readErr)
				continue
			}
			if !reviewer.SafeDiagnostic(body) || reviewer.ContainsCredential(body) {
				t.Logf("fixture invocation %d %s withheld: unsafe diagnostic", chunk.Invocation, chunk.Stream)
				continue
			}
			if chunk.Stream == "dispatch-provider.stderr" {
				t.Logf("fixture invocation %d stderr (first %d/%d bytes): %q", chunk.Invocation, min(len(body), 4096), len(body), body[:min(len(body), 4096)])
				continue
			}
			var record struct {
				dispatchRecord
				TerminalReason string `json:"terminal_reason"`
				Stopped        bool   `json:"termination_confirmed"`
				Proof          string `json:"termination_proof"`
			}
			if readErr := json.Unmarshal(body, &record); readErr != nil {
				t.Logf("fixture invocation %d dispatch record invalid: %v", chunk.Invocation, readErr)
				continue
			}
			t.Logf("fixture invocation %d dispatch id=%q mode=%q state=%q terminal_reason=%q termination_confirmed=%t termination_proof=%q", chunk.Invocation, record.ID, record.Mode, record.State, record.TerminalReason[:min(len(record.TerminalReason), 2048)], record.Stopped, record.Proof)
		}
		t.Fatal(err)
	}
	raw, err := os.ReadFile(req.OutputPath)
	if err != nil {
		t.Fatal(err)
	}
	findings, err := ValidateNormalization(ProviderSource{Provider: "codex", Body: []byte("First issue.\nSecond issue.\n")}, raw)
	if err != nil || len(findings) != 2 || findings[0].Text != "First issue." || findings[1].Comment != "### Second issue\n\nSecond issue." {
		t.Fatalf("%v %v", findings, err)
	}
	turns := readTurns(t, req.OutputPath)
	if len(turns) != 2 || (!empty && turns[0].Artifact == "") || turns[1].Artifact == "" || turns[0].SessionID != turns[1].SessionID || turns[0].Output != "Chat prose is not the artifact." || !ref.Complete {
		t.Fatalf("incomplete evidence: %+v %+v", turns, ref)
	}
	indexRaw, err := os.ReadFile(filepath.Join(dir, "evidence", "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	var index reviewer.EvidenceIndex
	if err := json.Unmarshal(indexRaw, &index); err != nil {
		t.Fatal(err)
	}
	snapshots := map[int]string{}
	for _, chunk := range index.Chunks {
		if chunk.Stream == "finding-artifact" {
			body, err := os.ReadFile(filepath.Join(dir, "evidence", filepath.Base(chunk.Key)))
			if err != nil {
				t.Fatal(err)
			}
			snapshots[chunk.Invocation] += string(body)
		}
	}
	if snapshots[4] != turns[1].Artifact || (!empty && snapshots[2] != turns[0].Artifact) {
		t.Fatal("immutable per-turn snapshots missing from evidence")
	}
}
