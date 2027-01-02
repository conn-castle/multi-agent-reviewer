package findings

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/install"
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
				binary, version, check = "agy", strings.Split(install.EmbeddedNativeRecipe().Providers[reviewer.Antigravity].Version, "-")[0], `test -r "$JETSKI_APP_DATA_DIR/antigravity-oauth-token"`
			case reviewer.Grok:
				binary, version, check = "grok", install.EmbeddedNativeRecipe().Providers[reviewer.Grok].Version, `test -r "$GROK_AUTH_PATH"
test "$GROK_HOME/sessions" -ef "$(dirname "$PWD")/auth/sessions"
test "$GROK_FOLDER_TRUST" = 1
grep -Fqx "[folders.\"$PWD\"]" "$GROK_HOME/trusted_folders.toml"`
			case reviewer.Muse:
				binary, version, check = "muse", "1.4.7-R6101.1", `test -r "$XDG_CONFIG_HOME/muse/auth.json"`
			}
			cfg, req := correctionFixture(t, nil)
			cfg.Binary = ""
			req.Agent = agent
			if agent == reviewer.Codex || agent == reviewer.Muse {
				// Both transports send the selected model after initialization.
				check += fmt.Sprintf(`
python3 -c '
import json
init = json.loads(input())
assert init["method"] == "initialize"
print(json.dumps({"id": init["id"], "result": {"schema": {"version": 1}}}), flush=True)
assert json.loads(input())["method"] == "initialized"
msg = json.loads(input())
method, key = ("thread/start", "model") if %q == "codex" else ("session/start", "modelId")
assert msg["method"] == method and msg["params"][key] == %q
'`, agent, req.Model)
			}
			marker := "offline-native-started-" + agent
			script := fmt.Sprintf("#!/bin/sh\nset -eu\nif [ \"${1:-}\" = --version ]; then echo '%s'; exit; fi\n%s\nprintf '%%s\\n' '%s' >&2\nexit 77\n", version, check, marker)
			if err := os.WriteFile(filepath.Join(dir, binary), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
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
			err := NewDispatch(cfg).Run(ctx, req)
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
				t.Fatal("native provider did not confirm its credentials and launch settings")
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
				return submitConsolidationFixture(t, spec, validSelection), session
			}}
			cfg, req := correctionFixture(t, runner)
			req.Agent, req.Model, req.Reasoning = reviewer.Antigravity, selection.model, selection.effort
			writeFile(t, cfg.AuthSource, "antigravity-oauth-token", `{"token":{}}`)
			err := NewDispatch(cfg).Run(context.Background(), req)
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

// Match clap's explicit flag-value parse diagnostic, not generic model/auth
// errors or structured provider events that happen to contain similar words.
var nativeFlagValueDiagnostic = regexp.MustCompile(`(?m)^error: invalid value '[^'\r\n]*' for '--[a-z][a-z0-9-]*(?:[ =][^'\r\n]+)?'(?:[ \t:].*)?$`)

// Run as the native UID inside an assembled candidate with --network none.
// This qualifies the actual AL/provider launch contract for both consumers,
// not successful model-backed extraction/grouping.
func TestPinnedNativeDispatchOffline(t *testing.T) {
	agent := os.Getenv("MAR_NATIVE_DISPATCH_AGENT")
	if agent == "" {
		t.Skip("requires an assembled candidate with MAR_NATIVE_DISPATCH_AGENT")
	}
	switch agent {
	case reviewer.Codex, reviewer.Claude, reviewer.Antigravity, reviewer.Muse:
	default:
		t.Fatalf("unsupported native dispatch fixture agent %q; supported: codex, claude, antigravity, muse", agent)
	}
	if os.Getuid() != 65532 {
		t.Fatal("run as native UID 65532")
	}
	interfaces, err := net.Interfaces()
	if err != nil {
		t.Fatal(err)
	}
	for _, iface := range interfaces {
		if iface.Flags&net.FlagLoopback == 0 {
			t.Fatal("requires --network none")
		}
	}
	pin, ok := install.EmbeddedNativeRecipe().Providers[agent]
	if !ok {
		t.Fatal("unknown native provider", agent)
	}
	if os.Getenv("MAR_NATIVE_VERSION") != agent+"-"+pin.Version {
		t.Fatal("candidate native version disagrees with embedded pin")
	}
	name := agent
	if agent == reviewer.Antigravity {
		name = "agy"
	}
	binary, err := exec.LookPath(name)
	if err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(binary)
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.New()
	_, err = io.Copy(hash, file)
	_ = file.Close()
	expected := pin.PayloadSHA256
	if expected == "" {
		expected = pin.SHA256
	}
	if err != nil || hex.EncodeToString(hash.Sum(nil)) != expected {
		t.Fatal("native executable does not match canonical payload pin", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	version, err := exec.CommandContext(ctx, binary, "--version").CombinedOutput()
	cancel()
	reportedVersion := pin.Version
	if agent == reviewer.Antigravity {
		reportedVersion = strings.Split(pin.Version, "-")[0]
	}
	if err != nil || !strings.Contains(string(version), reportedVersion) {
		t.Fatalf("native version=%q: %v", version, err)
	}
	t.Logf("verified %s %s executable SHA-256 %s", agent, pin.Version, expected)
	for _, operation := range []Operation{OpNormalize, OpConsolidate} {
		t.Run(string(operation), func(t *testing.T) {
			var cleanupRoot string
			var callFinished chan struct{}
			identityErr := fmt.Errorf("dispatch identity not captured")
			type publisherCleanupRecord struct {
				ID                   string `json:"id"`
				State                string `json:"state"`
				Launch               bool   `json:"provider_launch_intent"`
				PID                  int    `json:"pid"`
				PGID                 int    `json:"process_group_id"`
				Start                string `json:"process_start_identity"`
				SupervisorPID        int    `json:"supervisor_pid"`
				SupervisorStart      string `json:"supervisor_start_identity"`
				LauncherPID          int    `json:"launcher_pid"`
				LauncherStart        string `json:"launcher_start_identity"`
				LaunchFenced         bool   `json:"launch_fenced"`
				TerminationConfirmed bool   `json:"termination_confirmed"`
				TerminationProof     string `json:"termination_proof"`
			}
			var cleanupRecord publisherCleanupRecord
			// Registered first: TempDir cleanup runs before this failure-only snapshot.
			t.Cleanup(func() { logNativeCleanupFailure(t, cleanupRoot, cleanupRecord, identityErr) })
			cfg, req := correctionFixture(t, nil)
			// Registered after TempDir: join its publishers before recursive deletion.
			t.Cleanup(func() {
				if callFinished == nil {
					return
				}
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				select {
				case <-callFinished:
				case <-ctx.Done():
					t.Fatal("normalizer did not return before fixture cleanup", ctx.Err())
				}
				records, err := filepath.Glob(filepath.Join(cfg.Runtime, "invocation-*", "work", ".agent-layer/state/runs/*/dispatch.json"))
				if err != nil || len(records) != 1 {
					t.Fatalf("publisher cleanup requires one invocation record: count=%d err=%v", len(records), err)
				}
				body, err := os.ReadFile(records[0])
				if err != nil {
					t.Fatal("read publisher identity", err)
				}
				cleanupRecord = publisherCleanupRecord{}
				identityErr = json.Unmarshal(body, &cleanupRecord)
				if identityErr != nil || cleanupRecord.ID != filepath.Base(filepath.Dir(records[0])) || !cleanupRecord.Launch || !cleanupRecord.LaunchFenced || !cleanupRecord.TerminationConfirmed || cleanupRecord.TerminationProof == "" || cleanupRecord.PID <= 0 || cleanupRecord.PGID <= 0 || !regexp.MustCompile(`^proc:[1-9][0-9]*$`).MatchString(cleanupRecord.Start) || (cleanupRecord.State != "failed" && cleanupRecord.State != "cancelled") {
					t.Fatalf("invalid terminal publisher record: invocation=%q err=%v", cleanupRecord.ID, identityErr)
				}
				if err := waitDispatchPublishers(ctx, cleanupRecord.SupervisorPID, cleanupRecord.SupervisorStart, cleanupRecord.LauncherPID, cleanupRecord.LauncherStart); err != nil {
					t.Fatalf("invocation %s publisher cleanup: %v", cleanupRecord.ID, err)
				}
			})
			cleanupRoot = filepath.Dir(cfg.Runtime)
			cfg.Binary = ""
			req.Agent, req.Model, req.Operation = agent, "fixture-model", operation
			credentialEnv := "CODEX_HOME"
			switch agent {
			case reviewer.Codex:
				writeFile(t, cfg.AuthSource, "auth.json", `{"auth_mode":"chatgpt","tokens":{"id_token":"synthetic-id","access_token":"synthetic-access","refresh_token":"synthetic-refresh","account_id":"synthetic-account"}}`)
			case reviewer.Claude:
				cfg.ClaudeOAuthToken = "sk-ant-oat01-synthetic_test_credential_only_1234567890"
				credentialEnv = "CLAUDE_CODE_OAUTH_TOKEN"
				req.Model = "claude-sonnet-4-6"
			case reviewer.Antigravity:
				writeFile(t, cfg.AuthSource, "antigravity-oauth-token", `{"auth_method":"consumer","token":{"access_token":"synthetic-access","refresh_token":"synthetic-refresh","token_type":"Bearer","expiry":"2099-01-01T00:00:00Z"}}`)
				credentialEnv = "JETSKI_APP_DATA_DIR"
				req.Model, req.Reasoning = "gemini-3.8-flash-high", "high"
			case reviewer.Muse:
				writeFile(t, cfg.AuthSource, "auth.json", `{"schema_version":1,"providers":{"meta":{"mechanism":"oauth","obtained_via":"device_code","access_token":"synthetic-access","api_key":"synthetic-minted-key","api_base_url":"http://127.0.0.1:1","expires_at":4102444800}}}`)
				credentialEnv = "XDG_CONFIG_HOME"
			}
			logDiagnostic := func(label string, body []byte) {
				for _, secret := range []string{cfg.ClaudeOAuthToken, "synthetic-access", "synthetic-refresh", "synthetic-minted-key"} {
					if secret != "" {
						body = bytes.ReplaceAll(body, []byte(secret), []byte("[synthetic credential]"))
					}
				}
				if len(body) > 4096 {
					body = body[len(body)-4096:]
				}
				t.Logf("%s (last at most 4096 bytes): %q", label, body)
			}
			defer func() {
				paths, _ := filepath.Glob(filepath.Join(cfg.Runtime, "invocation-*", "work", ".agent-layer", "state", "runs", "*", "provider.stderr"))
				for _, path := range paths {
					file, err := os.Open(path)
					if err != nil {
						t.Logf("provider stderr unavailable: %v", err)
						continue
					}
					if info, err := file.Stat(); err == nil && info.Size() > 4096 {
						_, _ = file.Seek(-4096, io.SeekEnd)
					}
					body, err := io.ReadAll(io.LimitReader(file, 4096))
					_ = file.Close()
					if err != nil {
						t.Logf("provider stderr read failed: %v", err)
					} else {
						logDiagnostic("synthetic provider stderr", body)
					}
				}
				turns, err := readTurnHistory(correctionHistoryPath(req.OutputPath))
				if err != nil {
					t.Logf("turn failure unavailable: %v", err)
					return
				}
				for _, turn := range turns {
					logDiagnostic("synthetic turn failure", []byte(turn.Failure))
				}
			}()
			if operation == OpNormalize {
				req.InputPath = writeFile(t, filepath.Dir(req.OutputPath), "source.md", "First issue.")
				req.SchemaPath = writeFile(t, filepath.Dir(req.OutputPath), "extract.json", normalizationSchema)
			}
			evidence := filepath.Join(filepath.Dir(req.OutputPath), "evidence")
			if err := cfg.ConfigureEvidence(reviewer.EvidenceConfig{Provider: agent, Operation: string(operation), Directory: evidence, Prefix: "native"}); err != nil {
				t.Fatal(err)
			}
			before, err := reviewer.CredentialDigest(agent, cfg.AuthSource)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			defer cancel()
			done := make(chan error, 1)
			callFinished = make(chan struct{})
			go func() {
				defer close(callFinished)
				done <- NewDispatch(cfg).Run(ctx, req)
			}()
			// Observe the real executable and projected environment, rather than
			// accepting AL's launch intent as proof of a native process.
			observed := false
			observedProcess := ""
			ticker := time.NewTicker(10 * time.Millisecond)
			defer ticker.Stop()
			var runErr error
		wait:
			for {
				select {
				case runErr = <-done:
					break wait
				case <-ticker.C:
					if observed {
						continue
					}
					processes, _ := filepath.Glob("/proc/[0-9]*/exe")
					actual, _ := os.Stat(binary)
					for _, process := range processes {
						info, err := os.Stat(process)
						if err != nil || !os.SameFile(actual, info) {
							continue
						}
						env, _ := os.ReadFile(filepath.Join(filepath.Dir(process), "environ"))
						args, _ := os.ReadFile(filepath.Join(filepath.Dir(process), "cmdline"))
						projection := ""
						for _, assignment := range strings.Split(string(env), "\x00") {
							if value, ok := strings.CutPrefix(assignment, credentialEnv+"="); ok {
								projection = value
							}
						}
						if agent == reviewer.Claude {
							if projection != cfg.ClaudeOAuthToken {
								continue
							}
						} else {
							if !strings.HasPrefix(projection, cfg.Runtime+string(os.PathSeparator)) {
								continue
							}
							relative := "auth.json"
							if agent == reviewer.Muse {
								relative = filepath.Join("muse", "auth.json")
							}
							source := "auth.json"
							if agent == reviewer.Antigravity {
								relative, source = "antigravity-oauth-token", "antigravity-oauth-token"
							}
							projected, projectErr := os.ReadFile(filepath.Join(projection, relative))
							original, sourceErr := os.ReadFile(filepath.Join(cfg.AuthSource, source))
							if projectErr != nil || sourceErr != nil || !bytes.Equal(projected, original) {
								continue
							}
						}
						// Codex and Muse receive the model over RPC after launch.
						switch agent {
						case reviewer.Codex:
							if !bytes.Contains(args, []byte("\x00app-server\x00")) {
								continue
							}
						case reviewer.Muse:
							if !bytes.Contains(args, []byte("\x00serve\x00")) {
								continue
							}
						case reviewer.Antigravity:
							if !strings.Contains(string(args), "acp\x00--stdio\x00") || !strings.Contains(string(args), "--gemini_dir=") {
								continue
							}
						default:
							if !strings.Contains(string(args), req.Model) {
								continue
							}
						}
						observed = true
						observedProcess = process
					}
				}
			}
			if !observed {
				logDiagnostic("native launch error", []byte(fmt.Sprint(runErr)))
				t.Fatal("actual native launch/credential projection not observed; see bounded diagnostics")
			}
			if runErr == nil {
				t.Fatal("offline native invocation falsely succeeded")
			}
			if _, err := os.Stat(observedProcess); err == nil {
				t.Fatal("native process survived dispatch termination")
			}

			if _, err := os.Stat(req.OutputPath); !os.IsNotExist(err) {
				t.Fatal("offline invocation published normalized output", err)
			}
			after, err := reviewer.CredentialDigest(agent, cfg.AuthSource)
			if err != nil || before != after {
				t.Fatal("offline native invocation mutated credentials", err)
			}
			records, _ := filepath.Glob(filepath.Join(cfg.Runtime, "invocation-*", "work", ".agent-layer", "state", "runs", "*", "dispatch.json"))
			if len(records) != 1 {
				t.Fatalf("expected one retained AL invocation, got %d", len(records))
			}
			record, err := os.ReadFile(records[0])
			identityErr = err
			if identityErr == nil {
				identityErr = json.Unmarshal(record, &cleanupRecord)
				if identityErr == nil && (cleanupRecord.PID <= 0 || cleanupRecord.PGID <= 0 || cleanupRecord.Start == "" || cleanupRecord.SupervisorPID <= 0 || cleanupRecord.SupervisorStart == "") {
					identityErr = fmt.Errorf("required native/supervisor identity fields missing")
				}
			}
			var retained struct {
				Launch            bool   `json:"provider_launch_intent"`
				State             string `json:"state"`
				PromptDelivery    string `json:"prompt_delivery"`
				ProviderSessionID string `json:"provider_session_id,omitempty"`
			}
			if err != nil || json.Unmarshal(record, &retained) != nil || !retained.Launch || (retained.State != "failed" && retained.State != "cancelled") {
				t.Fatalf("missing terminal native launch evidence: %s %v", record, err)
			}
			if agent == reviewer.Antigravity {
				if retained.PromptDelivery == "not_delivered" {
					if retained.ProviderSessionID != "" {
						t.Fatalf("unexpected Antigravity provider_session_id before prompt delivery: %s", record)
					}
				} else if retained.ProviderSessionID == "" {
					t.Fatalf("missing Antigravity provider_session_id in terminal record: %s", record)
				}
			}
			for _, name := range []string{"provider.stdout", "provider.stderr", "provider.events"} {
				body, err := os.ReadFile(filepath.Join(filepath.Dir(records[0]), name))
				if err != nil {
					t.Fatal("missing retained provider evidence", name, err)
				}
				lower := strings.ToLower(string(body))
				if strings.Contains(lower, "malformed auth file") {
					logDiagnostic("native fixture rejection", body)
					t.Fatal("native CLI rejected the synthetic credential fixture")
				}
				if nativeFlagValueDiagnostic.Match(body) {
					logDiagnostic("native CLI rejection", body)
					t.Fatalf("native CLI rejected a flag value in %s", name)
				}
				for _, rejection := range []string{"unknown option", "unknown argument", "unrecognized option", "unexpected argument", "unknown flag", "unknown shorthand flag", "unrecognized argument", "flag provided but not defined"} {
					if strings.Contains(lower, rejection) {
						logDiagnostic("native CLI rejection", body)
						t.Fatalf("native CLI rejected AL arguments in %s: %s", name, rejection)
					}
				}
				if agent == reviewer.Antigravity && name == "provider.stdout" {
					stdout := string(body)
					if !strings.Contains(stdout, `"agentInfo":{"name":"Antigravity ACP Server"`) || !strings.Contains(stdout, `"sessionId":`) || !strings.Contains(stdout, req.Model) {
						logDiagnostic("native ACP stdout", body)
						t.Fatalf("Antigravity ACP stdout missing initialize/session/model proof")
					}
				}
			}
			summary, _ := json.Marshal(retained)
			t.Logf("retained AL terminal launch record: %s", summary)
			turns := readTurns(t, req.OutputPath)
			if len(turns) != 1 || turns[0].Classification == "success" {
				t.Fatal("missing failed invocation history")
			}
			t.Logf("%s: actual pinned native executable, isolated synthetic credentials, terminal AL evidence and no normalized output (%s)", operation, retained.State)
		})
	}
}

// Check the opt-in public test boundary before any UID, image or provider setup.
func TestPinnedNativeDispatchRejectsUnsupportedAgent(t *testing.T) {
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, binary, "-test.run", "^TestPinnedNativeDispatchOffline$", "-test.count=1")
	command.Env = append(os.Environ(), "MAR_NATIVE_DISPATCH_AGENT=grok")
	body, err := command.CombinedOutput()
	if err == nil || !strings.Contains(string(body), "unsupported native dispatch fixture agent") {
		t.Fatalf("unsupported fixture agent was not rejected upfront: %s %v", body, err)
	}
}

func TestNativeFlagValueDiagnostic(t *testing.T) {
	for _, tc := range []struct {
		body     string
		rejected bool
	}{
		{"error: invalid value 'x' for '--sandbox <MODE>'\n", true},
		{"error: invalid value 'x' for '--sandbox <MODE>': expected a mode\n", true},
		{"provider: invalid value for model fixture-model", false},
		{"error: invalid value 'x' for model 'fixture-model'", false},
		{`{"error":"error: invalid value 'x' for '--sandbox <MODE>'"}`, false},
		{"remote server: error: invalid value 'x' for '--sandbox <MODE>'", false},
		{"unknown command in provider response; invalid argument", false},
	} {
		if got := nativeFlagValueDiagnostic.MatchString(tc.body); got != tc.rejected {
			t.Errorf("diagnostic %q: rejected=%v, want %v", tc.body, got, tc.rejected)
		}
	}
}

// Snapshot failed tests with surviving fixture entries; never read payloads.
func logNativeCleanupFailure(t *testing.T, root string, identity any, identityErr error) {
	if !t.Failed() || root == "" {
		return
	}
	if _, err := os.Lstat(root); os.IsNotExist(err) {
		return
	}
	t.Logf("cleanup evidence at %s: identity_available=%t", time.Now().UTC().Format(time.RFC3339Nano), identityErr == nil)
	if identityErr != nil {
		t.Logf("cleanup AL identity unavailable: %v", identityErr)
	} else {
		t.Logf("cleanup last AL identity=%+v", identity)
	}
	deadline, remaining := time.Now().Add(time.Second), 64
	entryCap, entryDeadline := false, false
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		entryCap, entryDeadline = remaining == 0, time.Now().After(deadline)
		if entryCap || entryDeadline {
			return fs.SkipAll
		}
		remaining--
		if err != nil {
			t.Logf("cleanup entry unavailable: %v", err)
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			t.Logf("cleanup entry metadata unavailable path=%q: %v", path, err)
		} else {
			t.Logf("cleanup entry path=%q type=%s size=%d", path, info.Mode().Type(), info.Size())
		}
		return nil
	})
	t.Logf("cleanup entry scan: entries=%d cap_hit=%t deadline_hit=%t error=%v", 64-remaining, entryCap, entryDeadline, err)
	// Independent budget: directory metadata cannot consume process sampling time.
	deadline = time.Now().Add(time.Second)
	processes, procErr := filepath.Glob("/proc/[0-9]*")
	pidsScanned, fdCaps, processDeadline := 0, 0, false
	for _, proc := range processes[:min(len(processes), 256)] {
		if time.Now().After(deadline) {
			processDeadline = true
			break
		}
		pidsScanned++
		fds, _ := filepath.Glob(proc + "/fd/*")
		if len(fds) > 64 {
			fdCaps++
		}
		var matches []string
		for _, link := range append([]string{proc + "/cwd"}, fds[:min(len(fds), 64)]...) {
			target, _ := os.Readlink(link)
			if strings.HasPrefix(target, root+string(os.PathSeparator)) || target == root {
				matches = append(matches, link+" -> "+target)
			}
		}
		if len(matches) == 0 {
			continue
		}
		// Read identity once per matching PID, regardless of matching FD count.
		stat, statErr := os.ReadFile(proc + "/stat")
		text := string(stat)
		end := strings.LastIndexByte(text, ')')
		fields := strings.Fields(text[end+1:])
		if statErr != nil || end < 0 || len(fields) < 20 {
			t.Logf("cleanup owner identity unavailable pid=%s links=%q error=%v", filepath.Base(proc), matches, statErr)
			continue
		}
		comm := text[strings.IndexByte(text, '(')+1 : end]
		// /proc's top-level PID is TGID; no environment, argv or unrelated paths.
		t.Logf("cleanup owner pid/tgid=%s ppid=%s pgid=%s start=%s comm=%q links=%q", filepath.Base(proc), fields[1], fields[2], fields[19], comm, matches)
	}
	t.Logf("cleanup process scan: pids=%d discovered=%d pid_cap_hit=%t fd_cap_hits=%d deadline_hit=%t error=%v (limits: 256 PIDs, 64 FDs/PID, independent 1s)", pidsScanned, len(processes), len(processes) > 256, fdCaps, processDeadline, procErr)
}
