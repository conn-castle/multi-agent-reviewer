package containerrun

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

func TestClaudeFindingsAgentSetupTokenMountIsPrivateAndProviderScoped(t *testing.T) {
	args := strings.Join(FindingsAgentArgs(FindingsAgentJob{Provider: reviewer.Claude, Auth: "/saved-auth", ClaudeSetupTokenFile: "/private/setup-token"}), "\n")
	if !strings.Contains(args, "/private/setup-token:/claude-setup-token:ro") || !strings.Contains(args, "MAR_CLAUDE_SETUP_TOKEN_FILE=/claude-setup-token") || !strings.Contains(args, "REVIEWER_AUTH_SOURCE=/runtime") || !strings.Contains(args, "--agent\nclaude") {
		t.Fatal("controlled stage missing its private Claude token handoff")
	}
	if strings.Contains(args, "/saved-auth") || strings.Contains(args, "CLAUDE_CODE_OAUTH_TOKEN=") {
		t.Fatal("credentials exposed in container arguments")
	}
	other := strings.Join(FindingsAgentArgs(FindingsAgentJob{Provider: reviewer.Grok, Auth: "/grok-auth", ClaudeSetupTokenFile: "/private/setup-token"}), "\n")
	if strings.Contains(other, "setup-token") {
		t.Fatal("another agent received Claude credentials")
	}
}

func TestClaudeSetupTokenMountKeepsSavedCredentialsOutOfContainer(t *testing.T) {
	args := strings.Join(RunArgs(Job{Provider: reviewer.Claude, Auth: "/saved-auth", ClaudeSetupTokenFile: "/private/setup-token"}), "\n")
	if !strings.Contains(args, "/private/setup-token:/claude-setup-token:ro") || !strings.Contains(args, "MAR_CLAUDE_SETUP_TOKEN_FILE=/claude-setup-token") {
		t.Fatal("missing read-only setup-token handoff")
	}
	if strings.Contains(args, "/saved-auth") || strings.Contains(args, "CLAUDE_CODE_OAUTH_TOKEN=") {
		t.Fatal("saved credentials or raw token exposed in Docker arguments")
	}
	if !strings.Contains(args, "REVIEWER_AUTH_SOURCE=/runtime") {
		t.Fatal("setup-token invocation did not use a private auth directory")
	}
	// Another provider must never receive Claude's token even if a caller
	// mistakenly populates the optional field.
	other := strings.Join(RunArgs(Job{Provider: reviewer.Grok, Auth: "/grok-auth", ClaudeSetupTokenFile: "/private/setup-token"}), "\n")
	if strings.Contains(other, "setup-token") {
		t.Fatal("cross-provider credential exposure")
	}
}

func TestClaudeContainerKeepsReviewIntensitySeparate(t *testing.T) {
	args := RunArgs(Job{Provider: "claude", Model: "opus", Reasoning: "high", ReviewIntensity: "low"})
	value := func(flag string) string {
		for i := 0; i+1 < len(args); i++ {
			if args[i] == flag {
				return args[i+1]
			}
		}
		return ""
	}
	if value("--reasoning") != "high" || value("--review-intensity") != "low" {
		t.Fatalf("independent controls lost: %v", args)
	}
}

func TestProjectJobAuthExcludesDeveloperHomeContamination(t *testing.T) {
	root := t.TempDir()
	durable := filepath.Join(root, ".codex")
	if err := os.MkdirAll(filepath.Join(durable, "sessions"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(durable, "auth.json"), []byte(`{"auth_mode":"chatgpt"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(durable, "history.jsonl"), []byte("prior-session"), 0o600); err != nil {
		t.Fatal(err)
	}
	projected, err := sharedJobAuth(reviewer.Codex, durable)
	if err != nil {
		t.Fatal(err)
	}
	if projected == durable {
		t.Fatal("developer home was mounted as native auth")
	}
	if _, err := os.Stat(filepath.Join(projected, "history.jsonl")); !os.IsNotExist(err) {
		t.Fatal("developer history was projected")
	}
	if err := os.WriteFile(filepath.Join(projected, "auth.json"), []byte(`{"auth_mode":"chatgpt","last_refresh":"new"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	again, err := sharedJobAuth(reviewer.Codex, durable)
	if err != nil || again != projected {
		t.Fatalf("shared store not reused: %q %v", again, err)
	}
	body, err := os.ReadFile(filepath.Join(again, "auth.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != `{"auth_mode":"chatgpt","last_refresh":"new"}` {
		t.Fatalf("durable=%s", body)
	}
	if _, err := os.Stat(filepath.Join(durable, "history.jsonl")); err != nil {
		t.Fatal("developer home incidental files were deleted")
	}
}

func TestProjectJobAuthProjectsClaudeCredentialsOnly(t *testing.T) {
	root := t.TempDir()
	durable := filepath.Join(root, ".claude-config")
	if err := os.MkdirAll(filepath.Join(durable, "sessions"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(durable, ".credentials.json"), []byte(`{"claudeAiOauth":{"accessToken":"x"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(durable, "history.jsonl"), []byte("prior-session"), 0o600); err != nil {
		t.Fatal(err)
	}
	projected, err := sharedJobAuth(reviewer.Claude, durable)
	if err != nil {
		t.Fatal(err)
	}
	if projected == durable {
		t.Fatal("developer Claude home was mounted")
	}
	if _, err := os.Stat(filepath.Join(projected, "history.jsonl")); !os.IsNotExist(err) {
		t.Fatal("Claude session history was projected")
	}
	if _, err := os.Stat(filepath.Join(projected, ".credentials.json")); err != nil {
		t.Fatal(err)
	}
}

func TestSharedJobAuthRejectsEmptyExistingStore(t *testing.T) {
	root := t.TempDir()
	shared := filepath.Join(root, ".mar-auth", reviewer.Codex)
	if err := os.MkdirAll(shared, 0o700); err != nil {
		t.Fatal(err)
	}
	_, err := sharedJobAuth(reviewer.Codex, shared)
	if reviewer.Classify(err) != reviewer.AuthenticationRequired {
		t.Fatalf("err=%v", err)
	}
}

func TestSharedJobAuthAllowsEmptyExistingAntigravityStore(t *testing.T) {
	root := t.TempDir()
	shared := filepath.Join(root, ".mar-auth", reviewer.Antigravity)
	if err := os.MkdirAll(shared, 0o700); err != nil {
		t.Fatal(err)
	}
	got, err := sharedJobAuth(reviewer.Antigravity, shared)
	if err != nil || got != shared {
		t.Fatalf("got=%q err=%v", got, err)
	}
}

func TestFindingsArgsOmitsCheckoutAndProductCredentials(t *testing.T) {
	rawArgs := FindingsAgentArgs(FindingsAgentJob{
		Provider:   reviewer.Grok,
		Name:       "mar-norm-abcdefghijklmnop-grok",
		Image:      ImageName(reviewer.Grok),
		Auth:       "/tmp/codex-auth",
		InputDir:   "/tmp/norm-input",
		SchemaDir:  "/tmp/norm-schema",
		OutputDir:  "/tmp/norm-output",
		OutputFile: "normalized-output",
		Model:      "gpt-5.6-luna",
		Reasoning:  "low",
	})
	args := strings.Join(rawArgs, "\n")
	if !strings.Contains(args, "--agent\ngrok") {
		t.Fatal("selected native agent was not passed to the container CLI")
	}
	if !strings.Contains(args, "/tmp/norm-input:/input:ro") {
		t.Fatalf("missing input mount: %s", args)
	}
	if !strings.Contains(args, "/tmp/norm-schema:/schema:ro") {
		t.Fatalf("missing schema mount: %s", args)
	}
	if !strings.Contains(args, "/tmp/codex-auth:/auth") {
		t.Fatalf("missing auth mount: %s", args)
	}
	if strings.Contains(args, "/tmp/codex-auth:/auth:ro") {
		t.Fatal("credential projection must stay writable for refresh persistence")
	}
	if !slices.Contains(rawArgs, "normalize") {
		t.Fatal("missing normalize command")
	}
	if !slices.Contains(rawArgs, "/schema/"+findings.SchemaFileName) {
		t.Fatalf("container default schema file=%s", args)
	}
	if strings.Contains(args, "/checkout") {
		t.Fatal("normalizer received a checkout mount")
	}
	for _, leaked := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "GH_TOKEN", "GITHUB_TOKEN", "/.aws", "ANTIGRAVITY_SECRET_FILE", "MAR_DATABASE_URL", "DATABASE_URL", "PGPASSWORD"} {
		if strings.Contains(args, leaked) {
			t.Fatalf("leaked %s", leaked)
		}
	}
}

func TestRunArgsMountsAntigravitySecretOnlyWhenPresent(t *testing.T) {
	base := Job{
		Provider:   reviewer.Codex,
		Name:       "mar-native-test-codex",
		Image:      ImageName(reviewer.Codex),
		Auth:       "/tmp/auth",
		Checkout:   "/tmp/checkout",
		OutputDir:  "/tmp/output",
		OutputFile: "native-output",
		Base:       "aaa",
		Head:       "bbb",
		Model:      "gpt-5.6-luna",
		Reasoning:  "high",
	}
	codexArgs := strings.Join(RunArgs(base), "\n")
	if !slices.Contains(RunArgs(base), base.Checkout+":/checkout:ro") {
		t.Fatal("review checkout must be mounted read-only")
	}
	if strings.Contains(codexArgs, "/antigravity-secret") {
		t.Fatal("codex received an antigravity secret mount")
	}

	base.Provider = reviewer.Antigravity
	base.Name = "mar-native-test-antigravity"
	base.Image = ImageName(reviewer.Antigravity)
	base.Model = "gemini-3.8-flash-low"
	without := strings.Join(RunArgs(base), "\n")
	if strings.Contains(without, "/antigravity-secret") {
		t.Fatal("antigravity mounted a secret path when none was projected")
	}
	base.SecretFile = "/tmp/mar-agy-secret-test/secret"
	with := strings.Join(RunArgs(base), "\n")
	if !strings.Contains(with, "/tmp/mar-agy-secret-test/secret:/antigravity-secret:ro") {
		t.Fatalf("missing secret mount: %s", with)
	}
	if !strings.Contains(with, "ANTIGRAVITY_SECRET_FILE=/antigravity-secret") {
		t.Fatal("missing projected secret path environment")
	}
	if strings.Contains(with, "/run/user/") || strings.Contains(with, "DBUS_SESSION_BUS_ADDRESS") {
		t.Fatal("host session bus was exposed to the container")
	}
}

func TestStopAndRemoveNamedContainer(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker not available")
	}
	name := "mar-native-test-" + time.Now().UTC().Format("150405") + "xx"
	startCtx, cancelStart := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelStart()
	cmd := exec.CommandContext(startCtx, "docker", "run", "-d", "--init", "--name", name, "--read-only",
		"debian:trixie-slim", "sh", "-c", `trap "" TERM; sleep 60`)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Skipf("could not start test container: %s", out)
	}
	t.Cleanup(func() { _ = StopAndRemove(context.Background(), name) })
	pids := ContainerHostPIDs(context.Background(), name)
	if len(pids) == 0 {
		t.Fatal("container host PIDs were not captured")
	}
	absentBefore, err := ContainerAbsent(context.Background(), name)
	if err != nil {
		t.Fatalf("ContainerAbsent before stop error: %v", err)
	}
	if absentBefore {
		t.Fatal("running container was reported absent")
	}
	if err := StopAndRemove(context.Background(), name); err != nil {
		t.Fatalf("StopAndRemove did not confirm removal: %v", err)
	}
	absentAfter, err := ContainerAbsent(context.Background(), name)
	if err != nil {
		t.Fatalf("ContainerAbsent after stop error: %v", err)
	}
	if !absentAfter {
		t.Fatal("container still present after stop/remove")
	}
	if !HostProcessesGone(pids) {
		t.Fatalf("captured host PIDs still running: %v", pids)
	}
}

func TestContainerAbsentDistinguishesExplicitNotFound(t *testing.T) {
	tests := []struct {
		name       string
		script     string
		container  string
		timeout    time.Duration
		wantAbsent bool
		wantErrSub string
		leak       string
		wantCtxErr error
	}{
		{
			name:       "container present",
			script:     "#!/bin/sh\nif [ \"$1\" = \"inspect\" ]; then\n  echo '[{\"Id\":\"test\"}]'\n  exit 0\nfi\nexit 1\n",
			container:  "running-container",
			wantAbsent: false,
		},
		{
			name:       "explicit no such container",
			script:     "#!/bin/sh\nif [ \"$1\" = \"inspect\" ]; then\n  echo \"Error: No such container: $2\" >&2\n  exit 1\nfi\nexit 1\n",
			container:  "absent-container",
			wantAbsent: true,
		},
		{
			name:       "explicit no such object",
			script:     "#!/bin/sh\nif [ \"$1\" = \"inspect\" ]; then\n  echo \"[]\"\n  echo \"error: no such object: $2\" >&2\n  exit 1\nfi\nexit 1\n",
			container:  "absent-object",
			wantAbsent: true,
		},
		{
			name:       "daemon connection error",
			script:     "#!/bin/sh\nif [ \"$1\" = \"inspect\" ]; then\n  echo \"Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?\" >&2\n  exit 1\nfi\nexit 1\n",
			container:  "any-container",
			wantAbsent: false,
			wantErrSub: "docker inspect of any-container failed (docker exit 1)",
			leak:       "Cannot connect to the Docker daemon",
		},
		{
			name:       "transport connection error",
			script:     "#!/bin/sh\nif [ \"$1\" = \"inspect\" ]; then\n  echo \"error during connect: Get http://docker:2375: dial tcp: connection refused\" >&2\n  exit 1\nfi\nexit 1\n",
			container:  "any-container",
			wantAbsent: false,
			wantErrSub: "docker inspect of any-container failed (docker exit 1)",
			leak:       "connection refused",
		},
		{
			name:       "unrecognized exit error",
			script:     "#!/bin/sh\nif [ \"$1\" = \"inspect\" ]; then\n  echo \"generic failure\" >&2\n  exit 1\nfi\nexit 1\n",
			container:  "any-container",
			wantAbsent: false,
			wantErrSub: "docker inspect of any-container failed (docker exit 1)",
			leak:       "generic failure",
		},
		{
			name:       "proof context timeout",
			script:     "#!/bin/sh\nexec sleep 60\n",
			container:  "any-container",
			timeout:    50 * time.Millisecond,
			wantAbsent: false,
			wantCtxErr: context.DeadlineExceeded,
		},
		{
			name:       "empty container name",
			container:  "",
			wantAbsent: false,
			wantErrSub: "container name is empty",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.script != "" {
				dir := t.TempDir()
				path := filepath.Join(dir, "docker")
				if err := os.WriteFile(path, []byte(tt.script), 0o755); err != nil {
					t.Fatal(err)
				}
				t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			}
			ctx := context.Background()
			if tt.timeout > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, tt.timeout)
				defer cancel()
			}
			absent, err := ContainerAbsent(ctx, tt.container)
			if tt.wantAbsent != absent {
				t.Fatalf("ContainerAbsent=%t, want %t (err=%v)", absent, tt.wantAbsent, err)
			}
			if tt.wantErrSub != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErrSub) {
					t.Fatalf("expected error containing %q, got %v", tt.wantErrSub, err)
				}
				// Docker's own output never reaches the error.
				if tt.leak != "" && strings.Contains(err.Error(), tt.leak) {
					t.Fatalf("docker output leaked: %v", err)
				}
			} else if tt.wantCtxErr != nil {
				if !errors.Is(err, tt.wantCtxErr) {
					t.Fatalf("expected ctx error %v, got %v", tt.wantCtxErr, err)
				}
			} else if tt.wantAbsent {
				if err != nil {
					t.Fatalf("expected nil error on absent container, got %v", err)
				}
			} else if err != nil {
				t.Fatalf("expected nil error on present container, got %v", err)
			}
		})
	}
}

func TestRunReturnsWhenDockerBlocks(t *testing.T) {
	auth := t.TempDir()
	if err := os.WriteFile(filepath.Join(auth, "auth.json"), []byte(`{"auth_mode":"test"}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", blockingDockerDir(t)+string(os.PathListSeparator)+os.Getenv("PATH"))
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, err := Run(ctx, Job{
		Provider: reviewer.Codex,
		Name:     "mar-native-test-block",
		Auth:     auth,
	})
	if elapsed := time.Since(started); elapsed > 8*time.Second {
		t.Fatalf("Run blocked for %s", elapsed)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err=%v", err)
	}
}

func blockingDockerDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	path := dir + "/docker"
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexec sleep 60\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}
