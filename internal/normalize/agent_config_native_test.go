package normalize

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

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

// Validate every generated provider project against the actual bundled schema.
// Options reads configuration without launching a provider or a model call.
func TestGeneratedDispatchProjectsAcceptedByPinnedAgentLayer(t *testing.T) {
	binary, err := exec.LookPath("al")
	if err != nil {
		t.Fatal("pinned Agent Layer is required for generated-project validation", err)
	}
	for _, agent := range reviewsettings.Providers {
		t.Run(agent, func(t *testing.T) {
			root := t.TempDir()
			home := filepath.Join(root, "home")
			work := filepath.Join(root, "work")
			for _, dir := range []string{home, work} {
				if err := os.Mkdir(dir, 0700); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			spec := reviewer.ProcessSpec{Dir: work, ExtraEnv: []reviewer.EnvAssignment{{Name: "HOME", Value: home}}}
			if err := prepareAgentDispatchProject(ctx, spec, agent); err != nil {
				t.Fatal(err)
			}
			command := exec.CommandContext(ctx, binary, "dispatch", "options")
			command.Dir = work
			command.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "AL_VERSION=" + agentLayerVersion, "AL_NO_NETWORK=1"}
			body, err := command.Output()
			if err != nil {
				if failure, ok := err.(*exec.ExitError); ok {
					t.Fatalf("generated %s config rejected: %v %s", agent, err, failure.Stderr)
				}
				t.Fatal(err)
			}
			var options struct {
				Agents []struct {
					Agent string `json:"agent"`
				} `json:"agents"`
			}
			if err := json.Unmarshal(body, &options); err != nil {
				t.Fatal(err)
			}
			for _, option := range options.Agents {
				if option.Agent == agent {
					return
				}
			}
			t.Fatalf("selected %s agent absent from validated options", agent)
		})
	}
}

// Exercise sync and launch too: options alone cannot detect provider-specific
// startup prerequisites such as Muse's protected, Git-ignored MCP file.
func TestAllDispatchAgentsReachNativeWithIsolatedSharedCredentials(t *testing.T) {
	for _, agent := range reviewsettings.Providers {
		t.Run(agent, func(t *testing.T) {
			dir := t.TempDir()
			binary, version, check := "", "", ""
			switch agent {
			case reviewer.Codex:
				binary, version, check = "codex", "0.162.1", `test -r "$CODEX_HOME/auth.json"`
			case reviewer.Claude:
				binary, version, check = "claude", "2.1.296", `test -r "$CLAUDE_CONFIG_DIR/.credentials.json"`
			case reviewer.Antigravity:
				binary, version, check = "agy", "1.3.3", `test -r "$JETSKI_APP_DATA_DIR/antigravity-oauth-token"`
			case reviewer.Grok:
				binary, version, check = "grok", "1.0.52", `test -r "$GROK_AUTH_PATH"`
			case reviewer.Muse:
				binary, version, check = "muse", "1.4.7-R6101.1", `test -r "$XDG_CONFIG_HOME/muse/auth.json"`
			}
			marker := "offline-native-started-" + agent
			script := fmt.Sprintf("#!/bin/sh\nset -eu\nif [ \"${1:-}\" = --version ]; then echo '%s'; exit; fi\n%s\nprintf '%%s\\n' '%s' >&2\nexit 77\n", version, check, marker)
			if err := os.WriteFile(filepath.Join(dir, binary), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			cfg, req := correctionFixture(t, nil)
			cfg.Binary = ""
			req.Agent = agent
			switch agent {
			case reviewer.Claude:
				writeFile(t, cfg.AuthSource, ".credentials.json", `{"claudeAiOauth":{}}`)
			case reviewer.Antigravity:
				req.Model, req.Reasoning = "gemini-3.8-flash-high", "high"
				writeFile(t, cfg.AuthSource, "antigravity-oauth-token", `{"token":{}}`)
			case reviewer.Muse:
				writeFile(t, cfg.AuthSource, "auth.json", `{"providers":{"meta":{"mechanism":"oauth","access_token":"synthetic-browser-token"}}}`)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			err := NewDispatch(cfg).Normalize(ctx, req)
			if reviewer.Classify(err) != reviewer.NativeFailed {
				t.Fatalf("expected the fixture's deliberate native failure: %v", err)
			}
			launched := false
			if err := filepath.WalkDir(cfg.Runtime, func(path string, entry os.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if entry.Name() == "provider.stderr" {
					body, err := os.ReadFile(path)
					if err != nil {
						return err
					}
					launched = launched || strings.Contains(string(body), marker)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if !launched {
				logFixtureDispatchFailures(t, cfg.Runtime)
				t.Fatal("dispatch failed before the native provider could read its credentials")
			}
			if agent == reviewer.Muse {
				files, err := filepath.Glob(filepath.Join(cfg.Runtime, "invocation-*", "work", ".mcp.json"))
				if err != nil || len(files) != 1 {
					t.Fatal("Muse MCP config was not created", err)
				}
				info, err := os.Lstat(files[0])
				if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0600 {
					t.Fatal("Muse MCP config must be a private regular file", err)
				}
				command := exec.CommandContext(ctx, "git", "check-ignore", ".mcp.json")
				command.Dir = filepath.Dir(files[0])
				if out, err := command.CombinedOutput(); err != nil {
					t.Fatalf("Muse resolved config is not Git-ignored: %v %s", err, out)
				}
			}
		})
	}
}

func TestAntigravityDispatchRejectsUnhonoredReasoningBeforeLaunch(t *testing.T) {
	for _, selection := range []struct{ model, effort string }{
		{"claude-opus-5-5", "high"},
		{"claude-opus-5-5-high", "low"},
		{"claude-opus-5-5-high", "high"},
	} {
		t.Run(selection.model+"/"+selection.effort, func(t *testing.T) {
			runner := &correctingRunner{t: t, respond: func(_ int, spec reviewer.ProcessSpec, session string) (string, string) {
				if argument(spec.Args, "--reasoning-effort") != "" {
					t.Fatal("unsupported Antigravity reasoning override sent to dispatch")
				}
				return submitGroupingFixture(t, spec, validSelection), session
			}}
			cfg, req := correctionFixture(t, runner)
			req.Agent, req.Model, req.Reasoning = reviewer.Antigravity, selection.model, selection.effort
			writeFile(t, cfg.AuthSource, "antigravity-oauth-token", `{"token":{}}`)
			err := NewDispatch(cfg).Normalize(context.Background(), req)
			if selection.model == "claude-opus-5-5-high" && selection.effort == "high" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if reviewer.Classify(err) != reviewer.InvalidRequest || len(runner.calls) != 0 {
				t.Fatalf("unhonored selection should fail before dispatch: %v", err)
			}
		})
	}
}
