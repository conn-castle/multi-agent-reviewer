package findings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
	const seed, refreshed = `{"token":{"refresh_token":"seed"}}`, `{"token":{"refresh_token":"refreshed"}}`
	for _, stopped := range []bool{true, false} {
		t.Run(fmt.Sprintf("stopped=%t", stopped), func(t *testing.T) {
			logs := logctxtest.Capture(t, "consolidate")
			r := &correctingRunner{t: t, respond: func(_ int, spec reviewer.ProcessSpec, handle string) (string, string) {
				writeFile(t, envValue(spec.ExtraEnv, "JETSKI_APP_DATA_DIR"), "antigravity-oauth-token", refreshed)
				return submitConsolidationFixture(t, spec, validSelection), handle
			}}
			cfg, req := correctionFixture(t, agentRunnerFunc(func(ctx context.Context, spec reviewer.ProcessSpec) (reviewer.ProcessResult, error) {
				if !stopped && spec.Args[1] != "start" {
					return reviewer.ProcessResult{}, errors.New("stop proof unavailable")
				}
				result, err := r.Run(ctx, spec)
				if !stopped && err == nil {
					var observation dispatchObservation
					_ = json.Unmarshal(result.Stdout, &observation)
					observation.Stopped = false
					result.Stdout, _ = json.Marshal(observation)
				}
				return result, err
			}))
			req.Agent, req.Model, req.Reasoning = reviewer.Antigravity, "claude-opus-5-5-high", "high"
			shared := writeFile(t, cfg.AuthSource, "antigravity-oauth-token", seed)

			err := NewDispatch(cfg).Run(t.Context(), req)
			saved, _ := os.ReadFile(shared)
			skipped := logctxtest.Records(t, logs.Bytes(), "credential_refresh_save_skipped")
			want := map[bool]string{true: refreshed, false: seed}[stopped]
			if (err == nil) != stopped || string(saved) != want || (len(skipped) == 0) != stopped {
				t.Fatalf("err=%v shared token=%q skipped=%v", err, saved, skipped)
			}
		})
	}
}
