package findings

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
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

func TestAntigravityDispatchRefreshRequiresStopProof(t *testing.T) {
	const (
		seed      = `{"token":{"access_token":"seed","refresh_token":"seed"}}`
		refreshed = `{"token":{"access_token":"refreshed","refresh_token":"refreshed"}}`
	)
	refreshToken := func(t *testing.T, spec reviewer.ProcessSpec) {
		t.Helper()
		path := filepath.Join(envValue(spec.ExtraEnv, "JETSKI_APP_DATA_DIR"), "antigravity-oauth-token")
		if err := os.WriteFile(path+".tmp", []byte(refreshed), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(path+".tmp", path); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		mode      string
		wantSaved bool
		wantErr   bool
	}{
		{"confirmed", true, false},
		{"close_confirmed", true, true},
		{"close_unconfirmed", false, true},
		{"unrecovered_launch", false, true},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			var logs bytes.Buffer
			old := slog.Default()
			slog.SetDefault(logctx.New(&logs, "normalize"))
			defer slog.SetDefault(old)

			base := &correctingRunner{t: t, respond: func(_ int, spec reviewer.ProcessSpec, handle string) (string, string) {
				refreshToken(t, spec)
				return submitConsolidationFixture(t, spec, validSelection), handle
			}}
			cfg, req := correctionFixture(t, nil)
			cfg.Runner = agentRunnerFunc(func(ctx context.Context, spec reviewer.ProcessSpec) (reviewer.ProcessResult, error) {
				if tc.mode == "unrecovered_launch" {
					refreshToken(t, spec)
					return reviewer.ProcessResult{}, errors.New("start response lost")
				}
				if tc.mode != "confirmed" {
					switch spec.Args[1] {
					case "wait":
						return reviewer.ProcessResult{}, errors.New("wait failed")
					case "inspect", "cancel":
						if tc.mode == "close_unconfirmed" {
							return reviewer.ProcessResult{}, errors.New("stop proof unavailable")
						}
						body, _ := json.Marshal(dispatchObservation{Handle: base.sessions[spec.Dir], Invocation: spec.Args[2], State: "cancelled", Stopped: spec.Args[1] == "cancel"})
						return reviewer.ProcessResult{Stdout: body}, nil
					}
				}
				res, err := base.Run(ctx, spec)
				if err == nil && tc.mode != "confirmed" && spec.Args[1] == "start" {
					var obs dispatchObservation
					_ = json.Unmarshal(res.Stdout, &obs)
					obs.State, obs.Stopped = "running", false
					res.Stdout, _ = json.Marshal(obs)
				}
				return res, err
			})
			req.Agent, req.Model, req.Reasoning = reviewer.Antigravity, "claude-opus-5-5-high", "high"
			writeFile(t, cfg.AuthSource, "antigravity-oauth-token", seed)

			if err := NewDispatch(cfg).Run(t.Context(), req); (err != nil) != tc.wantErr {
				t.Fatalf("err=%v wantErr=%t", err, tc.wantErr)
			}
			wantToken := map[bool]string{false: seed, true: refreshed}[tc.wantSaved]
			if got, err := os.ReadFile(filepath.Join(cfg.AuthSource, "antigravity-oauth-token")); err != nil || string(got) != wantToken {
				t.Fatalf("shared token=%q err=%v, want %q", got, err, wantToken)
			}
			var skipped []map[string]any
			if logs.Len() > 0 {
				for _, line := range logctxtest.Lines(t, logs.Bytes()) {
					if line["msg"] == "credential_refresh_save_skipped" {
						skipped = append(skipped, line)
					}
				}
			}
			if tc.wantSaved && len(skipped) != 0 {
				t.Fatalf("unexpected skipped-save log: %v", skipped)
			}
			if !tc.wantSaved && (len(skipped) != 1 || skipped[0]["level"] != "WARN" || skipped[0]["provider"] != reviewer.Antigravity || skipped[0]["reason"] != "termination_unconfirmed") {
				t.Fatalf("want one WARN skipped-save log for antigravity, got %v", skipped)
			}
		})
	}
}
