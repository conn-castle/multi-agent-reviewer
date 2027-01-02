package findings

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/install"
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
# Agent Layer waits for initialization before sending the user turn.
IFS= read -r request
case "$request" in *'"request_id":"initialize"'*) ;; *) exit 1;; esac
printf '%s\n' '{"type":"control_response","response":{"subtype":"success","request_id":"initialize","response":{}}}'
IFS= read -r prompt
case "$prompt" in *'"type":"user"'*) ;; *) exit 1;; esac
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
	version := strings.Split(install.EmbeddedNativeRecipe().Providers[reviewer.Antigravity].Version, "-")[0]
	script := fmt.Sprintf(`#!/usr/bin/env python3
import json
import os
import subprocess
import sys

VERSION = %q

argv = sys.argv[1:]
if argv == ["--version"]:
    print(VERSION)
    sys.exit(0)

if len(argv) < 2 or argv[0] != "acp" or argv[1] != "--stdio":
    sys.exit(52)

gemini = ""
skip_perms = False
for arg in argv[2:]:
    flag = arg.split("=", 1)[0]
    if flag in ("--effort", "--reasoning-effort", "--model", "--conversation"):
        sys.exit(51)
    if arg.startswith("--gemini_dir="):
        gemini = arg[len("--gemini_dir="):]
    elif arg == "--dangerously-skip-permissions":
        skip_perms = True

if not gemini or not skip_perms:
    sys.exit(52)

if os.environ.get("JETSKI_APP_DATA_DIR") != gemini + "/antigravity-cli":
    sys.exit(53)
token_path = os.path.join(gemini, "antigravity-cli", "antigravity-oauth-token")
if os.path.islink(token_path):  # agy must not write the shared file directly
    sys.exit(54)
with open(token_path, "r", encoding="utf-8") as fh:
    if "synthetic-native-token" not in fh.read():
        sys.exit(55)
if os.environ.get("AWS_ACCESS_KEY_ID"):
    sys.exit(56)

fixture = os.path.dirname(__file__)
with open(os.path.join(fixture, "mode")) as f:
    mode = f.read()
with open(os.path.join(fixture, "launches"), "a") as f:
    f.write("x")
    count = f.tell()
if count == 1:
    with open(token_path + ".tmp", "w") as f:
        f.write('{"token":"synthetic-native-token-refreshed"}')
    os.replace(token_path + ".tmp", token_path)

def send(obj):
    sys.stdout.write(json.dumps(obj) + "\n")
    sys.stdout.flush()

initialized = False
session = ""
resumed = False
model_set = False
marker_path = os.path.join(gemini, "session-marker")

for raw in sys.stdin:
    line = raw.strip()
    if not line:
        continue
    msg = json.loads(line)
    method = msg.get("method", "")
    req_id = msg.get("id")
    params = msg.get("params") or {}
    if req_id is None:
        continue
    if method == "initialize":
        initialized = True
        send({
            "jsonrpc": "2.0",
            "id": req_id,
            "result": {
                "protocolVersion": 1,
                "agentInfo": {"name": "Antigravity ACP Server", "version": VERSION},
            },
        })
    elif method == "session/new":
        if mode == "auth":
            send({"jsonrpc": "2.0", "id": req_id, "error": {"code": -32000, "message": "Unauthorized"}})
            sys.exit(1)
        session = f"11111111-1111-4111-8111-{count:012d}"
        resumed = False
        with open(marker_path, "w", encoding="utf-8") as fh:
            fh.write(session)
        send({"jsonrpc": "2.0", "id": req_id, "result": {"sessionId": session}})
    elif method == "session/resume":
        session = params.get("sessionId", "")
        with open(marker_path, "r", encoding="utf-8") as fh:
            if fh.read() != session or not session:
                sys.exit(57)
        resumed = True
        send({"jsonrpc": "2.0", "id": req_id, "result": {"sessionId": session}})
    elif method == "session/set_model":
        if not session or params.get("sessionId") != session or params.get("modelId") != "claude-opus-5-5-high":
            sys.exit(58)
        if mode == "transient" and count == 1:
            send({"jsonrpc": "2.0", "id": req_id, "error": {"code": -32001, "message": "model catalog unavailable"}})
            sys.exit(1)
        model_set = True
        send({"jsonrpc": "2.0", "id": req_id, "result": {}})
    elif method == "session/prompt":
        if not initialized or not session or not model_set or params.get("sessionId") != session:
            sys.exit(59)
        if mode == "post-prompt":
            sys.exit(1)
        if resumed or mode == "transient":
            if os.environ.get("MAR_FINDINGS_SOURCE"):
                finding = '{"kind":"finding","start_index":0,"end_index":12,"body":"First issue.","comment":"### First issue\\n\\nFirst issue."}\n'
                subprocess.run(["reviewer", "findings", "add"], input=finding, text=True, stdout=sys.stderr, check=True)
                subprocess.run(["reviewer", "findings", "finish"], stdout=sys.stderr, check=True)
            else:
                group = '{"members":["codex-entry-1"],"representative":"codex-entry-1","rationale":"Only finding."}\n'
                subprocess.run(["reviewer", "groups", "add"], input=group, text=True, stdout=sys.stderr, check=True)
                subprocess.run(["reviewer", "groups", "finish"], stdout=sys.stderr, check=True)
        send({
            "jsonrpc": "2.0",
            "method": "session/update",
            "params": {
                "sessionId": session,
                "update": {
                    "sessionUpdate": "agent_message_chunk",
                    "content": {"type": "text", "text": "Chat is diagnostic only."},
                },
            },
        })
        send({"jsonrpc": "2.0", "id": req_id, "result": {"stopReason": "end_turn"}})
    else:
        sys.exit(60)
`, version)
	if err := os.WriteFile(filepath.Join(dir, "agy"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("AWS_ACCESS_KEY_ID", "must-not-reach-provider")
	// Exercise both sides of session/prompt with the pinned Agent Layer CLI.
	for _, tc := range []struct {
		mode     string
		want     reviewer.Classification
		launches int
	}{
		{"flat", reviewer.Success, 2},
		{"nested", reviewer.Success, 2},
		{"transient", reviewer.Success, 2},
		{"post-prompt", reviewer.NativeFailed, 1},
		{"auth", reviewer.AuthenticationRequired, 1},
	} {
		for _, operation := range []Operation{OpNormalize, OpConsolidate} {
			t.Run(tc.mode+"/"+string(operation), func(t *testing.T) {
				writeFile(t, dir, "mode", tc.mode)
				launches := writeFile(t, dir, "launches", "")
				cfg, req := correctionFixture(t, nil)
				// Registered after TempDir: join AL publishers before recursive deletion.
				t.Cleanup(func() {
					joinCtx, joinCancel := context.WithTimeout(context.Background(), 30*time.Second)
					defer joinCancel()
					records, err := filepath.Glob(filepath.Join(cfg.Runtime, "invocation-*", "work", dispatchRunsDir, "*", "dispatch.json"))
					if err != nil {
						t.Fatal(err)
					}
					for _, path := range records {
						var rec struct {
							SupervisorPID   int    `json:"supervisor_pid"`
							SupervisorStart string `json:"supervisor_start_identity"`
							LauncherPID     int    `json:"launcher_pid"`
							LauncherStart   string `json:"launcher_start_identity"`
						}
						if err := json.Unmarshal([]byte(readRepoFile(t, path)), &rec); err != nil {
							t.Fatalf("decode publisher identity: %v", err)
						}
						if err := waitDispatchPublishers(joinCtx, rec.SupervisorPID, rec.SupervisorStart, rec.LauncherPID, rec.LauncherStart); err != nil {
							t.Fatalf("publisher cleanup: %v", err)
						}
					}
				})
				cfg.Binary = ""
				cfg.Runner = fixtureNativeDispatchRunner{t}
				req.Agent, req.Model, req.Reasoning, req.Operation = reviewer.Antigravity, "claude-opus-5-5-high", "high", operation
				if operation == OpNormalize {
					req.InputPath = writeFile(t, filepath.Dir(req.OutputPath), "source.md", "First issue.")
					req.SchemaPath = writeFile(t, filepath.Dir(req.OutputPath), "extraction-schema.json", normalizationSchema)
				}
				auth := cfg.AuthSource
				if tc.mode == "nested" {
					auth = filepath.Join(auth, "antigravity-cli")
					if err := os.Mkdir(auth, 0700); err != nil {
						t.Fatal(err)
					}
				}
				token := writeFile(t, auth, "antigravity-oauth-token", `{"token":"synthetic-native-token"}`)
				ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
				defer cancel()
				if err := NewDispatch(cfg).Run(ctx, req); reviewer.Classify(err) != tc.want {
					logFixtureDispatchFailures(t, cfg.Runtime)
					t.Fatalf("want %s, got %v", tc.want, err)
				}
				if readRepoFile(t, token) != `{"token":"synthetic-native-token-refreshed"}` {
					t.Fatal("first launch's atomic refresh was lost")
				}
				turns := readTurns(t, req.OutputPath)
				if len(turns) != tc.launches || len(readRepoFile(t, launches)) != tc.launches {
					t.Fatalf("expected %d launches and turns, got %+v", tc.launches, turns)
				}
				if tc.want != reviewer.Success {
					return
				}
				if turns[0].SessionID != turns[1].SessionID || turns[0].InvocationID == turns[1].InvocationID || turns[1].Classification != "success" || turns[1].ProviderSessionID == "" {
					t.Fatalf("invalid turn lineage: %+v", turns)
				}
				if tc.mode == "transient" {
					if turns[0].Classification != "native_failed" || turns[0].ProviderSessionID != "" || turns[1].Feedback != "" {
						t.Fatalf("invalid startup retry: %+v", turns)
					}
				} else if turns[0].Classification != "invalid_output" || turns[0].ProviderSessionID != turns[1].ProviderSessionID {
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
