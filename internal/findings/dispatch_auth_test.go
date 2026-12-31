package findings

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

func TestGrokDispatchReadsAndRefreshesSharedCredentialsAcrossContinuation(t *testing.T) {
	const refreshed = `{"auth_mode":"refreshed-subscription"}`
	runner := &correctingRunner{t: t}
	cfg, req := correctionFixture(t, runner)
	cfg.Binary = "" // Use the pinned Agent Layer to generate the project before the first turn.
	req.Agent = reviewer.Grok
	runner.respond = func(attempt int, spec reviewer.ProcessSpec, session string) (string, string) {
		auth := filepath.Join(filepath.Dir(spec.Dir), "auth")
		path := envValue(spec.ExtraEnv, "GROK_AUTH_PATH")
		if envValue(spec.ExtraEnv, "GROK_HOME") != auth || path != filepath.Join(cfg.AuthSource, "auth.json") ||
			envValue(spec.ExtraEnv, "GROK_FOLDER_TRUST") != "1" {
			t.Fatal("Grok dispatch did not isolate its home from the workspace and shared credentials")
		}
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("Grok cannot read its selected credentials: %v", err)
		}
		if attempt == 1 {
			// Native Grok also materializes its vendor bundle on first use.
			if err := os.Mkdir(filepath.Join(auth, "bundled"), 0700); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(auth, "bundled"), "manifest.json", "{}")
			// Native Grok refreshes with an atomic replacement, so a private
			// snapshot or a symlink used as the writer path cannot suffice.
			candidate := filepath.Join(filepath.Dir(path), "refreshed-auth.json")
			if err := os.WriteFile(candidate, []byte(refreshed), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(candidate, path); err != nil {
				t.Fatal(err)
			}
			return "Still needs tool submissions.", session
		}
		if string(body) != refreshed {
			t.Fatal("continuation did not see the native credential refresh")
		}
		return submitConsolidationFixture(t, spec, validSelection), session
	}
	if err := NewDispatch(cfg).Run(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(filepath.Join(cfg.AuthSource, "auth.json"))
	if err != nil || string(body) != refreshed {
		t.Fatalf("native credential refresh was not persisted to shared storage: %v", err)
	}
	turns := readTurns(t, req.OutputPath)
	if len(turns) != 2 || turns[0].SessionID != turns[1].SessionID || turns[1].Classification != "success" {
		t.Fatalf("shared credentials did not support tool correction: %+v", turns)
	}
}

func TestGrokDispatchRejectsNewConfigurationBeforeContinuing(t *testing.T) {
	for _, tc := range []struct {
		home bool
		path string
		body string
	}{
		{false, ".grok/config.toml", "[mcp_servers.fixture]\nenabled = false\n"},
		{true, "hooks/fixture.json", "{\"hooks\":{}}\n"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			runner := &correctingRunner{t: t, respond: func(attempt int, spec reviewer.ProcessSpec, session string) (string, string) {
				if attempt != 1 {
					t.Fatal("continued after a Grok configuration change")
				}
				dir := spec.Dir
				if tc.home {
					dir = envValue(spec.ExtraEnv, "GROK_HOME")
				}
				dir = filepath.Join(dir, filepath.Dir(tc.path))
				if err := os.MkdirAll(dir, 0700); err != nil {
					t.Fatal(err)
				}
				writeFile(t, dir, filepath.Base(tc.path), tc.body)
				return "Still needs tool submissions.", session
			}}
			cfg, req := correctionFixture(t, runner)
			req.Agent = reviewer.Grok
			err := NewDispatch(cfg).Run(context.Background(), req)
			if reviewer.Classify(err) != reviewer.LaunchFailed ||
				!strings.Contains(err.Error(), "Grok's settings changed during the run") {
				t.Fatalf("expected configuration change failure, got %v", err)
			}
		})
	}
}

func TestMuseDispatchRequiresSubscriptionBeforeNativeLaunch(t *testing.T) {
	for _, operation := range []Operation{OpNormalize, OpConsolidate} {
		for _, mechanism := range []string{"api_key", "oauth"} {
			t.Run(string(operation)+"/"+mechanism, func(t *testing.T) {
				runner := &correctingRunner{t: t, respond: func(_ int, spec reviewer.ProcessSpec, session string) (string, string) {
					if operation == OpNormalize {
						agentTool(t, spec, findingEntry(t, "First issue.", "First issue.", "### First issue\n\nFirst issue."), "add")
						agentTool(t, spec, "", "finish")
						return "Saved through tools.", session
					}
					return submitConsolidationFixture(t, spec, validSelection), session
				}}
				cfg, req := correctionFixture(t, runner)
				req.Agent, req.Operation = reviewer.Muse, operation
				if operation == OpNormalize {
					req.InputPath = writeFile(t, filepath.Dir(req.OutputPath), "source.md", "First issue.")
					req.SchemaPath = writeFile(t, filepath.Dir(req.OutputPath), "extraction-schema.json", normalizationSchema)
				}
				writeFile(t, cfg.AuthSource, "auth.json", `{"providers":{"meta":{"mechanism":"`+mechanism+`","access_token":"synthetic-browser-token","api_key":"synthetic-minted-key"}}}`)
				err := NewDispatch(cfg).Run(context.Background(), req)
				if mechanism == "oauth" {
					if err != nil {
						t.Fatalf("browser OAuth with a minted key should be accepted: %v", err)
					}
					return
				}
				if reviewer.Classify(err) != reviewer.AuthenticationRequired {
					t.Fatalf("API-key account was not rejected: %v", err)
				}
				if len(runner.calls) != 0 {
					t.Fatal("native dispatch was invoked before subscription validation")
				}
				if _, err := os.Stat(req.OutputPath); !os.IsNotExist(err) {
					t.Fatal("rejected API-key account published stage output")
				}
			})
		}
	}
}

func TestAntigravityDispatchSavesRefreshOnlyAfterStopProof(t *testing.T) {
	const (
		seed       = `{"token":{"refresh_token":"seed"}}`
		refreshed1 = `{"token":{"refresh_token":"refreshed-1"}}`
		refreshed2 = `{"token":{"refresh_token":"refreshed-2"}}`
		taskARN    = "arn:aws:ecs:us-east-1:123456789012:task/test/1"
	)
	for _, tc := range []struct {
		name        string
		wantErr     bool
		wantToken   string
		wantSkipped int
		wantCancel  string
	}{
		{"confirmed", false, refreshed1, 0, ""},
		{"unconfirmed", true, seed, 1, ""},
		{"correction_turn_unconfirmed", true, refreshed1, 1, ""},
		{"stale_reused_invocation", true, seed, 1, fixtureInvocation(2)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := logctxtest.Capture(t, "consolidate")
			var cancelled string
			r := &correctingRunner{t: t, respond: func(attempt int, spec reviewer.ProcessSpec, handle string) (string, string) {
				authDir := envValue(spec.ExtraEnv, "JETSKI_APP_DATA_DIR")
				switch tc.name {
				case "correction_turn_unconfirmed":
					if attempt == 1 {
						writeFile(t, authDir, "antigravity-oauth-token", refreshed1)
						return invalidSelection, handle
					}
					writeFile(t, authDir, "antigravity-oauth-token", refreshed2)
				case "stale_reused_invocation":
					if attempt == 1 {
						return invalidSelection, handle
					}
					writeFile(t, authDir, "antigravity-oauth-token", refreshed2)
				default:
					writeFile(t, authDir, "antigravity-oauth-token", refreshed1)
				}
				return submitConsolidationFixture(t, spec, validSelection), handle
			}}
			cfg, req := correctionFixture(t, agentRunnerFunc(func(ctx context.Context, spec reviewer.ProcessSpec) (reviewer.ProcessResult, error) {
				cmd := spec.Args[1]
				if cmd == "cancel" {
					cancelled = spec.Args[2]
				}
				if tc.name == "unconfirmed" && cmd != "start" {
					return reviewer.ProcessResult{}, errors.New("stop proof unavailable")
				}
				if (tc.name == "correction_turn_unconfirmed" || tc.name == "stale_reused_invocation") && len(r.calls[spec.Dir]) >= 2 && cmd != "continue" {
					return reviewer.ProcessResult{}, errors.New("stop proof unavailable")
				}
				result, err := r.Run(ctx, spec)
				if err != nil {
					return result, err
				}
				var obs dispatchObservation
				_ = json.Unmarshal(result.Stdout, &obs)
				switch {
				case tc.name == "unconfirmed" && cmd == "start", tc.name == "correction_turn_unconfirmed" && cmd == "continue":
					obs.Stopped = false
				case tc.name == "stale_reused_invocation" && cmd == "continue":
					// Return the prior invocation's stopped observation while run 2 exists on disk.
					obs.Invocation, obs.Stopped = fixtureInvocation(1), true
				default:
					return result, nil
				}
				result.Stdout, _ = json.Marshal(obs)
				return result, nil
			}))
			req.Agent, req.Model, req.Reasoning = reviewer.Antigravity, "claude-opus-5-5-high", "high"
			shared := writeFile(t, cfg.AuthSource, "antigravity-oauth-token", seed)
			ctx := logctx.With(t.Context(), logctx.Generation, "2", logctx.TaskARN, taskARN)

			err := NewDispatch(cfg).Run(ctx, req)
			saved, _ := os.ReadFile(shared)
			skipped := logctxtest.Records(t, logs.Bytes(), "credential_refresh_save_skipped")
			if (err != nil) != tc.wantErr || string(saved) != tc.wantToken || len(skipped) != tc.wantSkipped {
				t.Fatalf("err=%v shared=%q want=%q skipped=%v", err, saved, tc.wantToken, skipped)
			}
			if tc.wantSkipped == 1 {
				got := skipped[0]
				if got["level"] != "WARN" || got["provider"] != reviewer.Antigravity || got["reason"] != "termination_unconfirmed" ||
					got["generation"] != "2" || got["task_arn"] != taskARN {
					t.Fatalf("skipped warning=%v", got)
				}
			}
			if tc.wantCancel != "" && cancelled != tc.wantCancel {
				t.Fatalf("cancelled=%q want %q", cancelled, tc.wantCancel)
			}
		})
	}
}
