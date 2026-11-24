package findings

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// Exercise the released Agent Layer Claude adapter with an offline native CLI.
// The fixture executes real submission tools and leaves unfinished work for
// MAR to detect; it does not fabricate accepted artifacts or a continuation.
func TestClaudeDispatchCompletesBothStagesThroughToolsAfterContinuation(t *testing.T) {
	dir := t.TempDir()
	build := exec.Command("go", "build", "-o", filepath.Join(dir, "reviewer"), "./cmd/reviewer")
	build.Dir = repoRoot(t)
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, out)
	}
	script := `#!/bin/sh
set -eu
if [ "${1:-}" = --version ]; then echo '2.1.296 (Claude Code)'; exit; fi
test -z "${AWS_ACCESS_KEY_ID:-}"
test -z "${MAR_DATABASE_URL:-}"
test -z "${CODEX_HOME:-}"
test "$CLAUDE_CODE_OAUTH_TOKEN" = sk-ant-oat01-aaaaaaaaaaaaaaaaaaaa
resume=false
session=11111111-1111-4111-8111-111111111111
model=
effort=
while [ "$#" -gt 0 ]; do
  case "$1" in
    --resume) resume=true; shift; session=$1;;
    --session-id) shift; session=$1;;
    --model) shift; model=$1;;
    --effort) shift; effort=$1;;
  esac
  shift
done
test "$model" = fixture-haiku
test "$effort" = medium
cat >/dev/null
if [ "$resume" = true ]; then
  test "$(cat "$CLAUDE_CONFIG_DIR/session-marker")" = "$session"
  if [ -n "${MAR_FINDINGS_SOURCE:-}" ]; then
    printf '%s\n' '{"kind":"finding","start_index":0,"end_index":12,"body":"First issue.","comment":"### First issue\n\nFirst issue."}' | reviewer findings add >&2
    reviewer findings finish >&2
  else
    printf '%s\n' '{"members":["codex-entry-1"],"representative":"codex-entry-1","rationale":"Only finding."}' | reviewer groups add >&2
    reviewer groups finish >&2
  fi
else
  printf '%s' "$session" > "$CLAUDE_CONFIG_DIR/session-marker"
fi
printf '{"type":"system","subtype":"init","session_id":"%s"}\n' "$session"
printf '{"type":"result","subtype":"success","is_error":false,"session_id":"%s","result":"Chat is not the result.","usage":{"input_tokens":1,"output_tokens":1},"total_cost_usd":0}\n' "$session"
`
	if err := os.WriteFile(filepath.Join(dir, "claude"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("AWS_ACCESS_KEY_ID", "must-not-reach-provider")
	t.Setenv("MAR_DATABASE_URL", "must-not-reach-provider")
	for _, op := range []Operation{OpNormalize, OpConsolidate} {
		t.Run(string(op), func(t *testing.T) {
			cfg, req := correctionFixture(t, nil)
			cfg.Binary = ""
			req.Agent, req.Model, req.Reasoning, req.Operation = reviewer.Claude, "fixture-haiku", "medium", op
			if op == OpNormalize {
				req.InputPath = writeFile(t, filepath.Dir(req.OutputPath), "source.md", "First issue.")
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			tokenFile := filepath.Join(filepath.Dir(req.OutputPath), "setup-token")
			if err := os.WriteFile(tokenFile, []byte("sk-ant-oat01-aaaaaaaaaaaaaaaaaaaa"), 0600); err != nil {
				t.Fatal(err)
			}
			command := exec.CommandContext(ctx, filepath.Join(dir, "reviewer"), "normalize", "--agent", req.Agent, "--model", req.Model, "--reasoning", req.Reasoning, "--operation", string(req.Operation), "--input", req.InputPath, "--schema", req.SchemaPath, "--output", req.OutputPath)
			command.Env = append(os.Environ(), "REVIEWER_AUTH_SOURCE="+cfg.AuthSource, "REVIEWER_RUNTIME="+cfg.Runtime, "MAR_CLAUDE_SETUP_TOKEN_FILE="+tokenFile)
			if out, err := command.CombinedOutput(); err != nil {
				logFixtureDispatchFailures(t, cfg.Runtime)
				t.Fatalf("controlled Claude CLI: %v %s", err, out)
			}
			turns := readTurns(t, req.OutputPath)
			if len(turns) != 2 || turns[0].Classification != "invalid_output" || turns[1].Classification != "success" || turns[0].SessionID != turns[1].SessionID || turns[0].InvocationID == turns[1].InvocationID || turns[0].ProviderSessionID != turns[1].ProviderSessionID {
				t.Fatalf("Claude continuation lost identity or validation: %+v", turns)
			}
			body, err := os.ReadFile(req.OutputPath)
			if err != nil {
				t.Fatal(err)
			}
			if op == OpNormalize {
				findings, err := ValidateNormalization(ProviderSource{Provider: reviewer.Codex, Body: []byte("First issue.")}, body)
				if err != nil || len(findings) != 1 || findings[0].Text != "First issue." {
					t.Fatalf("Claude Normalize not tool-derived: %+v %v", findings, err)
				}
			} else {
				var consolidation Consolidation
				if json.Unmarshal(body, &consolidation) != nil || len(consolidation.Groups) != 1 || consolidation.Groups[0].Representative != "codex-entry-1" {
					t.Fatalf("Claude Consolidate not tool-derived: %s", body)
				}
			}
		})
	}
}

func TestAntigravityDispatchFindsSharedCredentialsAndContinuesBothStages(t *testing.T) {
	dir := t.TempDir()
	build := exec.Command("go", "build", "-o", filepath.Join(dir, "reviewer"), "./cmd/reviewer")
	build.Dir = repoRoot(t)
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, out)
	}
	script := `#!/bin/sh
set -eu
gemini=
if [ "${1:-}" = --version ]; then echo '1.3.3'; exit; fi
model=
resume=false
session=11111111-1111-4111-8111-111111111111
while [ "$#" -gt 0 ]; do
  case "$1" in
    --gemini_dir=*) gemini=${1#--gemini_dir=};;
    --model) shift; model=$1;;
    --conversation) resume=true; shift; session=$1;;
    --effort) exit 51;;
  esac
  shift
done
test "$model" = claude-opus-5-5-high
test "$JETSKI_APP_DATA_DIR" = "$gemini/antigravity-cli"
test -L "$gemini/antigravity-cli/antigravity-oauth-token"
grep -q synthetic-native-token "$gemini/antigravity-cli/antigravity-oauth-token"
test -z "${AWS_ACCESS_KEY_ID:-}"
if [ "$resume" = true ]; then
  test "$(cat "$gemini/session-marker")" = "$session"
  if [ -n "${MAR_FINDINGS_SOURCE:-}" ]; then
    printf '%s\n' '{"kind":"finding","start_index":0,"end_index":12,"body":"First issue.","comment":"### First issue\n\nFirst issue."}' | reviewer findings add >&2
    reviewer findings finish >&2
  else
    printf '%s\n' '{"members":["codex-entry-1"],"representative":"codex-entry-1","rationale":"Only finding."}' | reviewer groups add >&2
    reviewer groups finish >&2
  fi
else
  printf '%s' "$session" > "$gemini/session-marker"
fi
printf '{"event":"result","result":{"status":"SUCCESS","conversation_id":"%s","response":"Chat is diagnostic only.","usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}\n' "$session"
`
	if err := os.WriteFile(filepath.Join(dir, "agy"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("AWS_ACCESS_KEY_ID", "must-not-reach-provider")
	for _, profile := range []string{"flat", "nested"} {
		for _, operation := range []Operation{OpNormalize, OpConsolidate} {
			t.Run(profile+"/"+string(operation), func(t *testing.T) {
				cfg, req := correctionFixture(t, nil)
				cfg.Binary = ""
				cfg.Runner = fixtureNativeDispatchRunner{t}
				req.Agent, req.Model, req.Reasoning, req.Operation = reviewer.Antigravity, "claude-opus-5-5-high", "high", operation
				if operation == OpNormalize {
					req.InputPath = writeFile(t, filepath.Dir(req.OutputPath), "source.md", "First issue.")
					req.SchemaPath = writeFile(t, filepath.Dir(req.OutputPath), "extraction-schema.json", normalizationSchema)
				}
				auth := cfg.AuthSource
				if profile == "nested" {
					auth = filepath.Join(auth, "antigravity-cli")
					if err := os.Mkdir(auth, 0700); err != nil {
						t.Fatal(err)
					}
				}
				writeFile(t, auth, "antigravity-oauth-token", `{"token":"synthetic-native-token"}`)
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				if err := NewDispatch(cfg).Run(ctx, req); err != nil {
					logFixtureDispatchFailures(t, cfg.Runtime)
					t.Fatal(err)
				}
				turns := readTurns(t, req.OutputPath)
				if len(turns) != 2 || turns[0].Classification != "invalid_output" || turns[1].Classification != "success" || turns[0].SessionID != turns[1].SessionID || turns[0].ProviderSessionID != turns[1].ProviderSessionID || turns[0].InvocationID == turns[1].InvocationID {
					t.Fatalf("Antigravity tool continuation did not preserve lineage: %+v", turns)
				}
			})
		}
	}
}

type fixtureNativeDispatchRunner struct{ t *testing.T }

func (r fixtureNativeDispatchRunner) Run(ctx context.Context, spec reviewer.ProcessSpec) (reviewer.ProcessResult, error) {
	result, err := (reviewer.NativeRunner{}).Run(ctx, spec)
	if err != nil || result.ExitCode != 0 {
		r.t.Logf("offline native dispatch diagnostic: %s", result.Stderr)
	}
	return result, err
}
