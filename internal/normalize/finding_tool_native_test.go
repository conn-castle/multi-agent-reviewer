package normalize

import (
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

func TestNativeExtractionUsesCLIAndResumesUnfinishedWork(t *testing.T) {
	for _, empty := range []bool{false, true} {
		name := "partial-state"
		if empty {
			name = "no-state"
		}
		t.Run(name, func(t *testing.T) { testNativeExtractionResume(t, empty) })
	}
}

func testNativeExtractionResume(t *testing.T, empty bool) {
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
	req.Operation = OpExtract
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
	if err := NewCodex(cfg).Normalize(ctx, req); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(req.OutputPath)
	if err != nil {
		t.Fatal(err)
	}
	findings, err := ValidateExtraction(ProviderSource{Provider: "codex", Body: []byte("First issue.\nSecond issue.\n")}, raw)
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
