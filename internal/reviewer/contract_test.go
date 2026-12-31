package reviewer

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

func buildFakeCLI(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "fakecli")
	cmd := exec.Command("go", "build", "-o", bin, "./testdata/fakecli")
	cmd.Dir = packageDir(t)
	started := time.Now()
	out, err := cmd.CombinedOutput()
	elapsed := time.Since(started).Milliseconds()
	if err != nil {
		t.Fatalf("build fakecli: %v\n%s", err, out)
	}
	t.Logf("fakecli_build_ms=%d", elapsed)
	return bin
}

func packageDir(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return wd
}

func testRequest(t *testing.T) (ReviewRequest, string) {
	t.Helper()
	root := t.TempDir()
	checkout := filepath.Join(root, "checkout")
	head := initGitCheckout(t, checkout)
	output := filepath.Join(root, "native-output")
	return ReviewRequest{
		CheckoutPath: checkout,
		BaseCommit:   "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		HeadCommit:   head,
		OutputPath:   output,
		Model:        "test-model",
		Reasoning:    "high",
	}, root
}

func initGitCheckout(t *testing.T, dir string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "README"), []byte("checkout\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "AGENTS.md"), []byte("mar-test-root\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = []string{
			"PATH=" + os.Getenv("PATH"),
			"GIT_CONFIG_NOSYSTEM=1",
			"GIT_CONFIG_GLOBAL=/dev/null",
			"GIT_TERMINAL_PROMPT=0",
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.test",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.test",
			"GIT_AUTHOR_DATE=2026-01-15T12:00:00Z",
			"GIT_COMMITTER_DATE=2026-01-15T12:00:00Z",
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "-b", "main")
	run("add", "-A")
	run("commit", "--no-gpg-sign", "-m", "test")
	return run("rev-parse", "HEAD")
}

func testAdapter(t *testing.T, provider string, cfg Config) Reviewer {
	t.Helper()
	if cfg.AuthSource != "" {
		if err := os.MkdirAll(cfg.AuthSource, 0o700); err != nil {
			t.Fatal(err)
		}
		seedTestCredentials(t, provider, cfg.AuthSource)
	}
	reviewer, err := Lookup(provider, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return reviewer
}

func seedTestCredentials(t *testing.T, provider, dir string) {
	t.Helper()
	if HasRequiredCredentials(provider, dir) {
		return
	}
	switch provider {
	case Muse:
		if err := os.WriteFile(filepath.Join(dir, "auth.json"), []byte(`{"schema_version":1,"providers":{"meta":{"mechanism":"oauth","access_token":"synthetic-muse-access-token"}}}`), 0600); err != nil {
			t.Fatal(err)
		}
	case Codex, Grok:
		if err := os.WriteFile(filepath.Join(dir, "auth.json"), []byte(`{"auth_mode":"test"}`), 0o600); err != nil {
			t.Fatal(err)
		}
	case Antigravity:
		if err := os.WriteFile(filepath.Join(dir, antigravityOAuthTokenName), []byte(`{"token":{}}`), 0o600); err != nil {
			t.Fatal(err)
		}
	case Claude:
		if err := os.WriteFile(filepath.Join(dir, claudeCredentialsRel), []byte(`{"claudeAiOauth":{}}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMapWiresProviders(t *testing.T) {
	t.Parallel()
	got := Map(Config{})
	for _, id := range reviewsettings.Providers {
		if _, ok := got[id]; !ok {
			t.Fatalf("missing provider %s", id)
		}
	}
	for id := range got {
		if !reviewsettings.Known(id) {
			t.Fatalf("unexpected provider %s", id)
		}
	}
}

func TestReviewContractRejectsMalformedInputBeforeNativeLaunch(t *testing.T) {
	for _, provider := range reviewsettings.Providers {
		for _, tc := range []struct {
			name   string
			change func(*ReviewRequest)
		}{
			{"model", func(r *ReviewRequest) { r.Model = "model with spaces" }},
			{"reasoning", func(r *ReviewRequest) { r.Reasoning = "HIGH" }},
			{"checkout", func(r *ReviewRequest) { r.CheckoutPath = "relative" }},
			{"output", func(r *ReviewRequest) { r.OutputPath = "relative" }},
			{"commit", func(r *ReviewRequest) { r.BaseCommit = "--option" }},
			{"head", func(r *ReviewRequest) { r.HeadCommit = strings.Repeat("b", 40) }},
		} {
			t.Run(provider+"/"+tc.name, func(t *testing.T) {
				req, _ := testRequest(t)
				tc.change(&req)
				runner := &captureRunner{}
				adapter, err := Lookup(provider, Config{Binary: "/bin/true", Runner: runner})
				if err != nil {
					t.Fatal(err)
				}
				err = adapter.Review(context.Background(), req)
				var failure *Error
				if !errors.As(err, &failure) || failure.Provider != provider || failure.Classification != InvalidRequest {
					t.Fatalf("request failure = %v", err)
				}
				if runner.spec.Path != "" {
					t.Fatal("invalid input launched the native process")
				}
			})
		}
	}
}

func TestCodexPromotesLastMessageFromRuntime(t *testing.T) {
	req, root := testRequest(t)
	runtime := filepath.Join(root, "runtime")
	runner := &recordingRunner{body: []byte("codex native review from runtime")}
	adapter := testAdapter(t, Codex, Config{Binary: "/bin/true", AuthSource: filepath.Join(root, "auth"), Runtime: runtime, Runner: runner})
	if err := adapter.Review(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(runner.spec.Args, " "), filepath.Join(runtime, "work", "last-message")) {
		t.Fatalf("last-message path = %v", runner.spec.Args)
	}
	if strings.Contains(strings.Join(runner.spec.Args, " "), req.OutputPath) {
		t.Fatal("codex wrote last-message onto the retained output path")
	}
	for _, arg := range runner.spec.Args {
		if strings.HasPrefix(arg, "developer_instructions=") || arg == "--add-dir" {
			t.Fatalf("unexpected supplemental Codex instructions: %v", runner.spec.Args)
		}
	}
	if runner.spec.Dir != req.CheckoutPath {
		t.Fatal("Codex must review the pinned checkout")
	}
	reviewAt := argIndex(runner.spec.Args, "review")
	for _, config := range []string{"approval_policy=never", "sandbox_mode=danger-full-access", "project_doc_max_bytes=0", "skills.include_instructions=false"} {
		if !containsAdjacentArgs(runner.spec.Args, "-c", config) {
			t.Fatalf("Codex missing config %s", config)
		}
	}
	if containsArg(runner.spec.Args, "--sandbox") {
		t.Fatal("Codex overrides YOLO sandbox configuration")
	}
	if reviewAt < 0 || len(runner.spec.Args) != reviewAt+3 || runner.spec.Args[reviewAt+1] != "--base" || runner.spec.Args[reviewAt+2] != req.BaseCommit {
		t.Fatalf("codex native review arguments = %v", runner.spec.Args[reviewAt:])
	}
	if containsArg(runner.spec.Args, "--ephemeral") {
		t.Fatal("Codex review disabled required session evidence")
	}

	body, err := os.ReadFile(req.OutputPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != "codex native review from runtime" {
		t.Fatalf("body=%q", body)
	}
	if _, err := os.Stat(filepath.Join(runtime, "work", "last-message")); !os.IsNotExist(err) {
		t.Fatal("ephemeral last-message was not removed after promotion")
	}
}

func containsArg(args []string, expected string) bool {
	for _, arg := range args {
		if arg == expected {
			return true
		}
	}
	return false
}

func argIndex(args []string, expected string) int {
	for i, arg := range args {
		if arg == expected {
			return i
		}
	}
	return -1
}

func argValue(args []string, name string) string {
	for i, arg := range args {
		if arg == name && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

type recordingRunner struct {
	spec ProcessSpec
	body []byte
}

func (r *recordingRunner) Run(_ context.Context, spec ProcessSpec) (ProcessResult, error) {
	r.spec = spec
	path := argValue(spec.Args, "--output-last-message")
	if path == "" {
		return ProcessResult{}, classified(Codex, "test", LaunchFailed, "missing last-message path")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return ProcessResult{}, err
	}
	if err := os.WriteFile(path, r.body, 0o600); err != nil {
		return ProcessResult{}, err
	}
	return ProcessResult{}, nil
}

func TestAdaptersExtractNativeBodies(t *testing.T) {
	bin := buildFakeCLI(t)
	for _, provider := range reviewsettings.Providers {
		provider := provider
		t.Run(provider, func(t *testing.T) {
			req, root := testRequest(t)
			adapter := testAdapter(t, provider, Config{
				Binary:     bin,
				AuthSource: filepath.Join(root, "auth"),
				Runtime:    filepath.Join(root, "runtime"),
				Runner:     injectingRunner{inner: NativeRunner{}, extra: []EnvAssignment{{Name: "REVIEW_FAKE_BEHAVIOR", Value: "success"}}},
			})
			if err := os.MkdirAll(filepath.Join(root, "auth"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := adapter.Review(context.Background(), req); err != nil {
				t.Fatal(err)
			}
			body, err := os.ReadFile(req.OutputPath)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(body), "native review") {
				t.Fatalf("body=%q", body)
			}
		})
	}
}

func TestNativeCommandContractsIncludeReviewRangeAndSelectionsWithoutContext(t *testing.T) {
	// Each adapter disables its CLI's runtime self-update: release policy
	// ships only the pinned, qualified CLI.
	tests := []struct {
		provider           string
		stdout             string
		promptFlag         string
		reasoningFlag      string
		wantEnv, wantValue string
	}{
		{Claude, `{"type":"result","subtype":"success","is_error":false,"result":"native review"}`, "--print", "--effort", "DISABLE_AUTOUPDATER", "1"},
		{Antigravity, `{"event":"result","result":{"status":"SUCCESS","response":"native review"}}`, "--print", "--effort", "AGY_CLI_DISABLE_AUTO_UPDATE", "true"},
		{Grok, `{"stopReason":"end_turn","text":"native review"}`, "--single", "--reasoning-effort", "GROK_DISABLE_AUTOUPDATER", "true"},
	}
	for _, test := range tests {
		test := test
		t.Run(test.provider, func(t *testing.T) {
			req, root := testRequest(t)
			req.Model = "provider-model"
			req.Reasoning = "high"
			if test.provider == Claude {
				req.ReviewIntensity = "low"
			}
			auth := filepath.Join(root, "auth")
			runner := &captureRunner{stdout: []byte(test.stdout)}
			adapter := testAdapter(t, test.provider, Config{
				Binary:     "/bin/true",
				AuthSource: auth,
				Runtime:    filepath.Join(root, "runtime"),
				Runner:     runner,
			})
			if err := adapter.Review(context.Background(), req); err != nil {
				t.Fatal(err)
			}
			prompt := argValue(runner.spec.Args, test.promptFlag)
			if test.provider == Claude {
				args := runner.spec.Args
				if !containsArg(args, "--safe-mode") || !containsAdjacentArgs(args, "--setting-sources", "") ||
					!containsArg(args, "--strict-mcp-config") || !containsAdjacentArgs(args, "--mcp-config", `{"mcpServers":{}}`) {
					t.Fatalf("Claude project settings enabled: %q", args)
				}
				want := "/review low " + req.BaseCommit + "..." + req.HeadCommit
				if prompt != want {
					t.Fatalf("Claude native review target: got %q, want %q", prompt, want)
				}
			} else if !strings.Contains(prompt, req.BaseCommit+"..."+req.HeadCommit) {
				t.Fatalf("%s review prompt=%q", test.provider, prompt)
			}
			if got := argValue(runner.spec.Args, "--model"); got != req.Model {
				t.Fatalf("%s model=%q", test.provider, got)
			}
			if got := argValue(runner.spec.Args, test.reasoningFlag); got != req.Reasoning {
				t.Fatalf("%s reasoning=%q", test.provider, got)
			}
			if runner.spec.Dir != req.CheckoutPath {
				t.Fatalf("%s working directory=%q", test.provider, runner.spec.Dir)
			}
			if got := envValue(runner.spec, test.wantEnv); got != test.wantValue {
				t.Fatalf("%s %s=%q, want %q", test.provider, test.wantEnv, got, test.wantValue)
			}
			if test.provider == Grok {
				if containsArg(runner.spec.Args, "--trust") || envValue(runner.spec, "GROK_FOLDER_TRUST") != "1" || envValue(runner.spec, "GROK_MEMORY") != "0" {
					t.Fatal("Grok must enforce folder trust and disable memory")
				}
				if got := argValue(runner.spec.Args, "--permission-mode"); got != "bypassPermissions" {
					t.Fatalf("grok permission-mode=%q", got)
				}
				if !containsArg(runner.spec.Args, "--always-approve") || containsArg(runner.spec.Args, "--allow") {
					t.Fatalf("grok must run without a command approval allowlist: %v", runner.spec.Args)
				}
				if got := argValue(runner.spec.Args, "--sandbox"); got != "" {
					t.Fatalf("grok nested sandbox=%q", got)
				}
			}
			if containsArg(runner.spec.Args, "--add-dir") || strings.Contains(prompt, "context") || strings.Contains(prompt, "README") {
				t.Fatalf("obsolete reviewer context dependency: %v", runner.spec.Args)
			}
			if containsArg(runner.spec.Args, "--disable-slash-commands") {
				t.Fatalf("%s must preserve native slash commands", test.provider)
			}
			if test.provider != Grok && !containsArg(runner.spec.Args, "--dangerously-skip-permissions") {
				t.Fatalf("%s must bypass unattended permission prompts", test.provider)
			}
			if test.provider == Claude && containsArg(runner.spec.Args, "--permission-mode") {
				t.Fatal("Claude must not override YOLO with a restrictive permission mode")
			}
			if test.provider == Antigravity && containsArg(runner.spec.Args, "--sandbox") {
				t.Fatal("Antigravity must use the outer container sandbox")
			}
		})
	}
}

func TestGrokPrivateGitConfigIgnoresAmbientConfiguration(t *testing.T) {
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	for _, scope := range []string{"system", "global"} {
		t.Run(scope, func(t *testing.T) {
			req, root := testRequest(t)
			bin := filepath.Join(root, "bin")
			if err := os.MkdirAll(filepath.Join(bin, "git.xdg", "git"), 0o700); err != nil {
				t.Fatal(err)
			}
			// Redirect real Git's ambient config locations without changing the
			// host configuration or the adapter's isolation environment.
			wrapper := filepath.Join(bin, "git")
			if err := os.Symlink(git, wrapper+".real"); err != nil {
				t.Fatal(err)
			}
			script := "#!/bin/sh\nif [ \"$1\" = config ]; then\nexport GIT_CONFIG_SYSTEM=\"$0.system\"\nexport XDG_CONFIG_HOME=\"$0.xdg\"\nfi\nexec \"$0.real\" \"$@\"\n"
			if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			badConfig := wrapper + ".system"
			if scope == "global" {
				badConfig = filepath.Join(wrapper+".xdg", "git", "config")
			}
			if err := os.WriteFile(badConfig, []byte("[invalid\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			runner := &captureRunner{stdout: []byte(`{"stopReason":"end_turn","text":"native review"}`)}
			adapter := testAdapter(t, Grok, Config{Binary: "/bin/true", AuthSource: filepath.Join(root, "auth"),
				Runtime: filepath.Join(root, "runtime"), Runner: runner})
			if err := adapter.Review(context.Background(), req); err != nil {
				t.Fatalf("review with invalid ambient %s Git config: %v", scope, err)
			}
			config := filepath.Join(envValue(runner.spec, "HOME"), ".gitconfig")
			cmd := exec.Command(git, "config", "--file", config, "--get-all", "safe.directory")
			cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null"}
			out, err := cmd.CombinedOutput()
			if err != nil || string(out) != req.CheckoutPath+"\n" {
				t.Fatalf("private Git trust: got %q, err %v; want exactly %q", out, err, req.CheckoutPath)
			}
		})
	}
}

func TestAntigravityModelEncodesEffortWithoutDuplicateFlag(t *testing.T) {
	for _, effort := range []string{"low", "medium", "high", "xhigh"} {
		t.Run(effort, func(t *testing.T) {
			req, root := testRequest(t)
			req.Model, req.Reasoning = "gemini-4-hydrogen-"+effort, effort
			auth := filepath.Join(root, "auth")
			if err := os.Mkdir(auth, 0o700); err != nil {
				t.Fatal(err)
			}
			runner := &captureRunner{stdout: []byte(`{"event":"result","result":{"status":"SUCCESS","response":"native review"}}`)}
			adapter := testAdapter(t, Antigravity, Config{Binary: "/bin/true", AuthSource: auth, Runtime: filepath.Join(root, "runtime"), Runner: runner})
			if err := adapter.Review(context.Background(), req); err != nil {
				t.Fatal(err)
			}
			if argValue(runner.spec.Args, "--model") != req.Model {
				t.Fatalf("model selection lost: %v", runner.spec.Args)
			}
			for _, arg := range runner.spec.Args {
				if arg == "--effort" {
					t.Fatalf("duplicate reasoning selection: %v", runner.spec.Args)
				}
			}
		})
	}
}

func TestClaudeReasoningAndReviewIntensityAreIndependent(t *testing.T) {
	for _, reasoning := range []string{"low", "high"} {
		for _, intensity := range []string{"", "low", "medium", "high"} {
			t.Run(reasoning+"/"+intensity, func(t *testing.T) {
				req, root := testRequest(t)
				req.Model, req.Reasoning, req.ReviewIntensity = "opus", reasoning, intensity
				auth := filepath.Join(root, "auth")
				if err := os.Mkdir(auth, 0700); err != nil {
					t.Fatal(err)
				}
				runner := &captureRunner{stdout: []byte(`{"type":"result","subtype":"success","is_error":false,"result":"native review"}`)}
				adapter := testAdapter(t, Claude, Config{Binary: "/bin/true", AuthSource: auth, Runtime: filepath.Join(root, "runtime"), Runner: runner})
				if err := adapter.Review(context.Background(), req); err != nil {
					t.Fatal(err)
				}
				wantIntensity := intensity
				if wantIntensity == "" {
					wantIntensity = "medium"
				}
				wantPrompt := "/review " + wantIntensity + " " + req.BaseCommit + "..." + req.HeadCommit
				if argValue(runner.spec.Args, "--print") != wantPrompt || argValue(runner.spec.Args, "--effort") != reasoning || argValue(runner.spec.Args, "--model") != "opus" {
					t.Fatalf("coupled or incorrect controls: %v", runner.spec.Args)
				}
			})
		}
	}
}

func containsAdjacentArgs(args []string, first, second string) bool {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == first && args[i+1] == second {
			return true
		}
	}
	return false
}

func TestAdaptersRejectInvalidAndCredentialOutput(t *testing.T) {
	bin := buildFakeCLI(t)
	for _, provider := range reviewsettings.Providers {
		provider := provider
		t.Run(provider+"/invalid", func(t *testing.T) {
			req, root := testRequest(t)
			adapter := testAdapter(t, provider, Config{
				Binary:     bin,
				AuthSource: filepath.Join(root, "auth"),
				Runtime:    filepath.Join(root, "runtime"),
				Runner:     injectingRunner{inner: NativeRunner{}, extra: []EnvAssignment{{Name: "REVIEW_FAKE_BEHAVIOR", Value: "invalid"}}},
			})
			_ = os.MkdirAll(filepath.Join(root, "auth"), 0o700)
			err := adapter.Review(context.Background(), req)
			if Classify(err) != InvalidOutput {
				t.Fatalf("invalid envelope class=%s err=%v", Classify(err), err)
			}
		})
		t.Run(provider+"/credential", func(t *testing.T) {
			req, root := testRequest(t)
			adapter := testAdapter(t, provider, Config{
				Binary:     bin,
				AuthSource: filepath.Join(root, "auth"),
				Runtime:    filepath.Join(root, "runtime"),
				Runner:     injectingRunner{inner: NativeRunner{}, extra: []EnvAssignment{{Name: "REVIEW_FAKE_BEHAVIOR", Value: "credential"}}},
			})
			_ = os.MkdirAll(filepath.Join(root, "auth"), 0o700)
			err := adapter.Review(context.Background(), req)
			if Classify(err) != CredentialDetected {
				t.Fatalf("class=%s err=%v", Classify(err), err)
			}
			if strings.Contains(err.Error(), "sk-ant-") {
				t.Fatalf("leaked credential: %v", err)
			}
			if _, statErr := os.Stat(req.OutputPath); !os.IsNotExist(statErr) {
				t.Fatal("credential-bearing output remained")
			}
		})
	}
}

func TestAdapterFailures(t *testing.T) {
	bin := buildFakeCLI(t)
	for _, tc := range []struct {
		behavior  string
		providers []string
		want      Classification
	}{
		{"auth-success", reviewsettings.Providers, AuthenticationRequired},
		{"limit-success", []string{Claude}, UsageLimit},
		{"rejected-arguments", reviewsettings.Providers, NativeFailed},
	} {
		for _, provider := range tc.providers {
			t.Run(provider+"/"+tc.behavior, func(t *testing.T) {
				req, root := testRequest(t)
				adapter := testAdapter(t, provider, Config{
					Binary:     bin,
					AuthSource: filepath.Join(root, "auth"),
					Runtime:    filepath.Join(root, "runtime"),
					Runner: injectingRunner{inner: NativeRunner{}, extra: []EnvAssignment{
						{Name: "REVIEW_FAKE_BEHAVIOR", Value: tc.behavior},
					}},
				})
				if err := os.MkdirAll(filepath.Join(root, "auth"), 0o700); err != nil {
					t.Fatal(err)
				}
				err := adapter.Review(context.Background(), req)
				if Classify(err) != tc.want {
					t.Fatalf("want %s, got %s: %v", tc.want, Classify(err), err)
				}
				if tc.want != NativeFailed {
					if _, err := os.Stat(req.OutputPath); !os.IsNotExist(err) {
						t.Fatal("failure message retained as native output")
					}
					return
				}
				var nativeErr *Error
				if !errors.As(err, &nativeErr) || nativeErr.ExitCode == nil || *nativeErr.ExitCode != 2 {
					t.Fatalf("native process metadata=%+v", nativeErr)
				}
				if strings.Contains(err.Error(), "--broken") || strings.Contains(err.Error(), "Usage:") {
					t.Fatalf("native text leaked through safe error: %v", err)
				}
			})
		}
	}
}

func TestNativeUsageDiagnosticsRequireProviderStderr(t *testing.T) {
	for _, test := range []struct {
		provider, diagnostic string
	}{
		{Codex, "ERROR: You've hit your usage limit. Try again later."},
		{Grok, "You’ve reached your free Grok Build usage limit for now."},
	} {
		err := classifyNativeFailure(test.provider, "review", ProcessResult{ExitCode: 1, Stderr: []byte(test.diagnostic)}, nil)
		var classified *Error
		if !errors.As(err, &classified) || classified.Classification != UsageLimit || classified.Reason != "native_usage_limit" {
			t.Fatalf("%s failure=%v", test.provider, err)
		}
		if got, _, ok := classifyProcessFailure(test.provider, ProcessResult{ExitCode: 1, Stdout: []byte(test.diagnostic)}); ok || got != "" {
			t.Fatalf("%s review text was treated as a terminal diagnostic", test.provider)
		}
	}
}

func TestFailClosedWithoutSubscriptionDoesNotUseAPIKey(t *testing.T) {
	bin := buildFakeCLI(t)
	t.Setenv("OPENAI_API_KEY", "sk-metered-openai-forbidden")
	t.Setenv("CODEX_API_KEY", "sk-metered-codex-forbidden")
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-metered-forbidden")
	t.Setenv("GOOGLE_API_KEY", "AIza-metered-forbidden")
	t.Setenv("GEMINI_API_KEY", "gemini-metered-forbidden")
	t.Setenv("XAI_API_KEY", "xai-metered-forbidden")
	t.Setenv("GROK_CODE_XAI_API_KEY", "xai-grok-metered-forbidden")
	for _, provider := range reviewsettings.Providers {
		provider := provider
		t.Run(provider, func(t *testing.T) {
			req, root := testRequest(t)
			dump := filepath.Join(root, "env.txt")
			adapter := testAdapter(t, provider, Config{
				Binary:     bin,
				AuthSource: filepath.Join(root, "auth"),
				Runtime:    filepath.Join(root, "runtime"),
				Runner: injectingRunner{inner: NativeRunner{}, extra: []EnvAssignment{
					{Name: "REVIEW_FAKE_BEHAVIOR", Value: "auth"},
					{Name: "REVIEW_FAKE_ENVDUMP", Value: dump},
				}},
			})
			_ = os.MkdirAll(filepath.Join(root, "auth"), 0o700)
			err := adapter.Review(context.Background(), req)
			if Classify(err) != AuthenticationRequired {
				t.Fatalf("class=%s err=%v", Classify(err), err)
			}
			var nativeErr *Error
			if !errors.As(err, &nativeErr) || nativeErr.ExitCode == nil || *nativeErr.ExitCode != 1 {
				t.Fatalf("authentication process metadata=%+v", nativeErr)
			}
			names, readErr := os.ReadFile(dump)
			if readErr != nil {
				t.Fatal(readErr)
			}
			env := string(names)
			for _, leaked := range []string{
				"OPENAI_API_KEY", "CODEX_API_KEY", "ANTHROPIC_API_KEY",
				"GOOGLE_API_KEY", "GEMINI_API_KEY", "XAI_API_KEY", "GROK_CODE_XAI_API_KEY",
			} {
				if strings.Contains(env, leaked) {
					t.Fatalf("child env contained %s", leaked)
				}
			}
		})
	}
}

func TestLongNativeAuthenticationDiagnosticIsClassifiedAndKeepsExitCode(t *testing.T) {
	bin := buildFakeCLI(t)
	req, root := testRequest(t)
	auth := filepath.Join(root, "auth")
	if err := os.Mkdir(auth, 0o700); err != nil {
		t.Fatal(err)
	}
	adapter := testAdapter(t, Codex, Config{
		Binary:     bin,
		AuthSource: auth,
		Runtime:    filepath.Join(root, "runtime"),
		Runner: injectingRunner{inner: NativeRunner{}, extra: []EnvAssignment{
			{Name: "REVIEW_FAKE_BEHAVIOR", Value: "auth-long"},
		}},
	})
	err := adapter.Review(context.Background(), req)
	var nativeErr *Error
	if Classify(err) != AuthenticationRequired || !errors.As(err, &nativeErr) || nativeErr.ExitCode == nil || *nativeErr.ExitCode != 1 {
		t.Fatalf("class=%s metadata=%+v err=%v", Classify(err), nativeErr, err)
	}
}

func TestAntigravityInstallsOAuthTokenFile(t *testing.T) {
	t.Setenv("GOOGLE_API_KEY", "AIza-metered-forbidden")
	t.Setenv("GEMINI_API_KEY", "gemini-metered-forbidden")
	req, root := testRequest(t)
	auth := filepath.Join(root, "auth")
	if err := os.MkdirAll(auth, 0o700); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(root, "projected-secret")
	if err := os.WriteFile(secret, []byte(`{"auth_method":"consumer","token":{"access_token":"x","token_type":"Bearer"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ANTIGRAVITY_SECRET_FILE", secret)
	runner := &captureRunner{stdout: []byte(`{"event":"result","result":{"status":"SUCCESS","response":"antigravity native review"}}`)}
	adapter, err := Lookup(Antigravity, Config{
		Binary:     "/bin/true",
		AuthSource: auth,
		Runtime:    filepath.Join(root, "runtime"),
		Runner:     runner,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := adapter.Review(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	installed := filepath.Join(root, "runtime", "auth", antigravityOAuthTokenName)
	info, err := os.Stat(installed)
	if err != nil || info.Size() == 0 {
		t.Fatalf("projected token missing: %v", err)
	}
	for _, item := range runner.spec.ExtraEnv {
		switch item.Name {
		case "GOOGLE_API_KEY", "GEMINI_API_KEY", "ANTIGRAVITY_SECRET_FILE":
			t.Fatalf("secret-bearing name assigned: %s", item.Name)
		}
	}
	if !strings.HasSuffix(envValue(runner.spec, "JETSKI_APP_DATA_DIR"), filepath.Join("runtime", "auth")) {
		t.Fatalf("JETSKI_APP_DATA_DIR=%q", envValue(runner.spec, "JETSKI_APP_DATA_DIR"))
	}
}

func envValue(spec ProcessSpec, name string) string {
	for _, item := range spec.ExtraEnv {
		if item.Name == name {
			return item.Value
		}
	}
	return ""
}

type captureRunner struct {
	spec     ProcessSpec
	stdout   []byte
	exitCode int
}

func (r *captureRunner) Run(_ context.Context, spec ProcessSpec) (ProcessResult, error) {
	r.spec = spec
	return ProcessResult{Stdout: r.stdout, ExitCode: r.exitCode}, nil
}

func TestGrokStructuredQuotaErrorIsUsageLimit(t *testing.T) {
	const code = "subscription:free-usage-exhausted"
	for _, exitCode := range []int{0, 1} {
		req, root := testRequest(t)
		stream := `{"type":"error","error":{"code":"` + code + `"},"stopReason":"error"}`
		adapter := testAdapter(t, Grok, Config{Binary: "/bin/true", AuthSource: filepath.Join(root, "auth"), Runtime: filepath.Join(root, "runtime"), Runner: &captureRunner{stdout: []byte(stream), exitCode: exitCode}})
		err := adapter.Review(context.Background(), req)
		var classified *Error
		if !errors.As(err, &classified) || classified.Classification != UsageLimit || classified.Reason != "native_usage_limit" {
			t.Fatalf("exit=%d failure=%v", exitCode, err)
		}
		if exitCode != 0 && (classified.ExitCode == nil || *classified.ExitCode != exitCode) {
			t.Fatalf("exit=%d lost native exit code: %+v", exitCode, classified)
		}
		if _, statErr := os.Stat(req.OutputPath); !os.IsNotExist(statErr) {
			t.Fatal("quota error was published as review output")
		}
	}
	if grokUsageCode([]byte(`{"type":"text","data":"subscription:free-usage-exhausted"}`)) {
		t.Fatal("review prose was classified as a quota failure")
	}
}

// PR 31 runs 944ab1533cf68c80 and 9699ff7cdda152b4: `codex exec --json`
// reported the usage limit only as stdout error/turn.failed events, left stderr
// empty and exited 1. The retained stdout is testdata/pr31-codex-usage-limit.jsonl
// (evidence chunk sha256 dcacdb15…); MAR classified it native_failed.
func TestCodexJSONUsageLimitEventIsUsageLimit(t *testing.T) {
	stream, err := os.ReadFile(filepath.Join("testdata", "pr31-codex-usage-limit.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	req, root := testRequest(t)
	adapter := testAdapter(t, Codex, Config{Binary: "/bin/true", AuthSource: filepath.Join(root, "auth"), Runtime: filepath.Join(root, "runtime"), Runner: &captureRunner{stdout: stream, exitCode: 1}})
	err = adapter.Review(context.Background(), req)
	var classified *Error
	if !errors.As(err, &classified) || classified.Classification != UsageLimit || classified.Reason != "native_usage_limit" {
		t.Fatalf("failure=%v", err)
	}
	if classified.ExitCode == nil || *classified.ExitCode != 1 {
		t.Fatalf("lost native exit code: %+v", classified)
	}
	if message := FailureMessage(err); !strings.Contains(message, "usage limit was reached; vendor reports try again at Sep 30th, 2026 3:02 PM") {
		t.Fatalf("manifest diagnostic lacks the vendor retry time: %q", message)
	}
	if _, statErr := os.Stat(req.OutputPath); !os.IsNotExist(statErr) {
		t.Fatal("usage-limit notice was published as review output")
	}
	// A failed run whose review text discusses the same notice is not a quota failure.
	prose := []byte(`{"type":"item.completed","item":{"type":"agent_message","text":"You’ve hit your usage limit."}}` + "\n" + `{"type":"turn.failed","error":{"message":"stream disconnected"}}`)
	req, root = testRequest(t)
	adapter = testAdapter(t, Codex, Config{Binary: "/bin/true", AuthSource: filepath.Join(root, "auth"), Runtime: filepath.Join(root, "runtime"), Runner: &captureRunner{stdout: prose, exitCode: 1}})
	if err := adapter.Review(context.Background(), req); Classify(err) != NativeFailed {
		t.Fatalf("review prose was classified as a quota failure: %v", err)
	}
}

func TestMissingAuthSourceIsAuthenticationRequired(t *testing.T) {
	req, root := testRequest(t)
	adapter, err := Lookup(Codex, Config{
		Binary:     buildFakeCLI(t),
		AuthSource: filepath.Join(root, "missing-auth"),
		Runtime:    filepath.Join(root, "runtime"),
	})
	if err != nil {
		t.Fatal(err)
	}
	err = adapter.Review(context.Background(), req)
	if Classify(err) != AuthenticationRequired {
		t.Fatalf("class=%s err=%v", Classify(err), err)
	}
}

func TestClassifyProcessFailureMakesAuthAndSandboxFailuresActionable(t *testing.T) {
	tests := []struct {
		name   string
		stderr string
		want   Classification
	}{
		{name: "signed out", stderr: "Error: Not signed in.", want: AuthenticationRequired},
		{name: "sandbox unavailable", stderr: "this sandbox could not enforce its deny list: bwrap exec failed", want: LaunchFailed},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, _, terminal := classifyProcessFailure(Grok, ProcessResult{ExitCode: 1, Stderr: []byte(test.stderr)})
			if !terminal || got != test.want {
				t.Fatalf("class=%s terminal=%v, want %s/true", got, terminal, test.want)
			}
		})
	}
}

func TestNativeReviewTextDoesNotBecomeAuthenticationFailure(t *testing.T) {
	for _, review := range []string{
		`{"type":"text","data":"Users cannot sign in after this change."}`,
		`{"type":"text","data":"The design in auth.go needs another state."}`,
		`{"type":"text","data":"The sign-in button is not accessible."}`,
	} {
		err := ClassifyNativeFailure(Grok, "single", ProcessResult{
			ExitCode: 1,
			Stdout:   []byte(review),
			Stderr:   []byte("native process stopped unexpectedly"),
		}, nil)
		if got := Classify(err); got != NativeFailed {
			t.Fatalf("review %q classified as %s: %v", review, got, err)
		}
	}
	// Even a diagnostic must contain the whole phrase, not the middle of a
	// word such as "design in".
	err := ClassifyNativeFailure(Grok, "single", ProcessResult{
		ExitCode: 1,
		Stderr:   []byte("failed while checking the design in auth.go"),
	}, nil)
	if got := Classify(err); got != NativeFailed {
		t.Fatalf("diagnostic classified as %s: %v", got, err)
	}
}

func TestReviewRespectsCancellation(t *testing.T) {
	bin := buildFakeCLI(t)
	req, root := testRequest(t)
	adapter := testAdapter(t, Grok, Config{
		Binary:     bin,
		AuthSource: filepath.Join(root, "auth"),
		Runtime:    filepath.Join(root, "runtime"),
		Runner: injectingRunner{inner: NativeRunner{}, extra: []EnvAssignment{
			{Name: "REVIEW_FAKE_BEHAVIOR", Value: "hang-descendant"},
			{Name: "REVIEW_FAKE_READY", Value: filepath.Join(root, "ready")},
		}},
	})
	_ = os.MkdirAll(filepath.Join(root, "auth"), 0o700)
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	err := adapter.Review(ctx, req)
	class := Classify(err)
	if class != TimedOut && class != Cancelled {
		t.Fatalf("class=%s err=%v", class, err)
	}
}

type injectingRunner struct {
	inner Runner
	extra []EnvAssignment
}

func (r injectingRunner) Run(ctx context.Context, spec ProcessSpec) (ProcessResult, error) {
	spec.ExtraEnv = append(append([]EnvAssignment{}, spec.ExtraEnv...), r.extra...)
	return r.inner.Run(ctx, spec)
}

func TestAdaptersRetainOnlyFinalReviewAndCaptureChatterAsEvidence(t *testing.T) {
	bin := buildFakeCLI(t)
	for _, provider := range reviewsettings.Providers {
		t.Run(provider, func(t *testing.T) {
			req, root := testRequest(t)
			dir := filepath.Join(root, "evidence")
			adapter := testAdapter(t, provider, Config{
				Binary: bin, AuthSource: filepath.Join(root, "auth"), Runtime: filepath.Join(root, "runtime"),
				Evidence: &EvidenceConfig{Directory: dir, Prefix: "output", Provider: provider, Secrets: []string{"synthetic-private-token"}},
				Runner:   injectingRunner{inner: NativeRunner{}, extra: []EnvAssignment{{Name: "REVIEW_FAKE_BEHAVIOR", Value: "chatter"}}},
			})
			if err := adapter.Review(context.Background(), req); err != nil {
				t.Fatal(err)
			}
			body, err := os.ReadFile(req.OutputPath)
			if err != nil {
				t.Fatal(err)
			}
			want := "## Final review\n\nPreserve `\\n` and café.\n"
			if provider == Codex {
				want += "\n"
			}
			if string(body) != want {
				t.Fatalf("retained review = %q, want %q", body, want)
			}
			index := readEvidenceIndex(t, dir)
			if !index.Complete {
				t.Fatal("incomplete execution evidence")
			}
			var stdout, stderr strings.Builder
			for _, chunk := range index.Chunks {
				raw, err := os.ReadFile(filepath.Join(dir, filepath.Base(chunk.Key)))
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(string(raw), "synthetic-private-token") {
					t.Fatal("evidence leaked secret")
				}
				if chunk.Stream == "stdout" {
					stdout.Write(raw)
				}
				if chunk.Stream == "stderr" {
					stderr.Write(raw)
				}
			}
			if !strings.Contains(stdout.String(), "Earlier assistant chatter") || !strings.Contains(stderr.String(), "diagnostic") {
				t.Fatal("lost execution evidence")
			}
		})
	}
}

// An opaque token that the provider's CLI refreshes during a review is withheld
// from its output and from evidence written after the process exits.
func TestAdaptersWithholdTokenRefreshedDuringReview(t *testing.T) {
	bin := buildFakeCLI(t)
	for _, provider := range reviewsettings.Providers {
		t.Run(provider, func(t *testing.T) {
			req, root := testRequest(t)
			auth, dir := filepath.Join(root, "auth"), filepath.Join(root, "evidence")
			requireAuthSuccess(t, os.Mkdir(auth, 0o700))
			seedTestCredentials(t, provider, auth)
			cfg := Config{Binary: bin, AuthSource: auth, Runtime: filepath.Join(root, "runtime"),
				Runner: injectingRunner{inner: NativeRunner{}, extra: []EnvAssignment{{Name: "REVIEW_FAKE_BEHAVIOR", Value: "refresh"}}}}
			requireAuthSuccess(t, cfg.ConfigureEvidence(EvidenceConfig{Directory: dir, Prefix: "output", Provider: provider}))
			if err := testAdapter(t, provider, cfg).Review(t.Context(), req); Classify(err) != CredentialDetected {
				t.Fatalf("refreshed token accepted in review: %v", err)
			}
			if _, err := os.Stat(req.OutputPath); !os.IsNotExist(err) {
				t.Fatal("review with refreshed token retained")
			}
			index := readEvidenceIndex(t, dir)
			text := evidenceText(t, dir, index)
			if !index.Complete || strings.Contains(text, "synthetic-private-token") || !strings.Contains(text, "Earlier assistant chatter [REDACTED]") {
				t.Fatalf("complete=%t evidence=%s", index.Complete, text)
			}
		})
	}
}

func TestAdaptersRejectProgressWithoutFinalResponse(t *testing.T) {
	bin := buildFakeCLI(t)
	for _, provider := range []string{Codex, Grok} {
		t.Run(provider, func(t *testing.T) {
			req, root := testRequest(t)
			adapter := testAdapter(t, provider, Config{
				Binary: bin, AuthSource: filepath.Join(root, "auth"), Runtime: filepath.Join(root, "runtime"),
				Runner: injectingRunner{inner: NativeRunner{}, extra: []EnvAssignment{{Name: "REVIEW_FAKE_BEHAVIOR", Value: provider + "-progress-only"}}},
			})
			if err := adapter.Review(context.Background(), req); Classify(err) != InvalidOutput {
				t.Fatalf("expected invalid output, got %v", err)
			}
			if _, err := os.Stat(req.OutputPath); !os.IsNotExist(err) {
				t.Fatal("progress retained as review")
			}
		})
	}
}

func TestGrokTerminalReviewSelection(t *testing.T) {
	const chunks = "{\"type\":\"text\",\"data\":\"final review\"}\n"
	for _, tc := range []struct{ name, stream, want string }{
		{"absent terminal text", chunks + `{"stopReason":"end_turn"}`, "final review"},
		{"empty terminal text", chunks + `{"stopReason":"end_turn","text":""}`, ""},
		{"null terminal text", chunks + `{"stopReason":"end_turn","text":null}`, ""},
		{"numeric terminal text", chunks + `{"stopReason":"end_turn","text":42}`, ""},
		{"object terminal text", chunks + `{"stopReason":"end_turn","text":{}}`, ""},
		{"whitespace terminal text", chunks + `{"stopReason":"end_turn","text":" \n\t"}`, ""},
		{"explicit terminal text", "{\"type\":\"text\",\"data\":\"earlier chatter\"}\n{\"stopReason\":\"end_turn\",\"text\":\"final review\"}\n", "final review"},
		{"text after terminal", "{\"stopReason\":\"end_turn\"}\n{\"type\":\"text\",\"data\":\"late chatter\"}\n", ""},
		{"duplicate terminal", "{\"stopReason\":\"end_turn\",\"text\":\"first\"}\n{\"stopReason\":\"end_turn\",\"text\":\"second\"}\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, root := testRequest(t)
			adapter := testAdapter(t, Grok, Config{Binary: "/bin/true", AuthSource: filepath.Join(root, "auth"), Runtime: filepath.Join(root, "runtime"), Runner: &captureRunner{stdout: []byte(tc.stream)}})
			err := adapter.Review(context.Background(), req)
			if tc.want == "" {
				if Classify(err) != InvalidOutput {
					t.Fatalf("expected invalid output, got %v", err)
				}
				if _, err := os.Stat(req.OutputPath); !os.IsNotExist(err) {
					t.Fatal("invalid review retained")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			body, err := os.ReadFile(req.OutputPath)
			if err != nil || string(body) != tc.want {
				t.Fatalf("review = %q, error = %v", body, err)
			}
		})
	}
}

// Codex runs the configured model and reasoning, ignores user configuration,
// retains invocation-scoped session evidence and never self-updates.
func TestCodexCommandContractIncludesSelectionsAndIsolation(t *testing.T) {
	req, root := testRequest(t)
	req.Model, req.Reasoning = "provider-model", "xhigh"
	auth := filepath.Join(root, "auth")
	runner := &recordingRunner{body: []byte("codex native review")}
	adapter := testAdapter(t, Codex, Config{Binary: "/bin/true", AuthSource: auth, Runtime: filepath.Join(root, "runtime"), Runner: runner})
	if err := adapter.Review(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if got := argValue(runner.spec.Args, "--model"); got != req.Model {
		t.Fatalf("model=%q", got)
	}
	if !containsAdjacentArgs(runner.spec.Args, "-c", "model_reasoning_effort="+tomlQuoted(req.Reasoning)) {
		t.Fatalf("reasoning selection missing: %v", runner.spec.Args)
	}
	for _, flag := range []string{"--ignore-user-config", "--ignore-rules"} {
		if !containsArg(runner.spec.Args, flag) {
			t.Fatalf("missing isolation flag %s: %v", flag, runner.spec.Args)
		}
	}
	if got := envValue(runner.spec, "CODEX_DISABLE_AUTO_UPDATE"); got != "1" {
		t.Fatalf("CODEX_DISABLE_AUTO_UPDATE=%q", got)
	}
}
