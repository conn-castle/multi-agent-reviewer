package cloudstage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	ssmtypes "github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/aws/smithy-go"

	"github.com/conn-castle/multi-agent-reviewer/internal/authhandoff"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

type authSSM struct {
	mu     sync.Mutex
	values map[string]string
	putErr error
}

func TestNativeAuthFinishesWithBoundedCleanupEvenAfterCancellation(t *testing.T) {
	for _, authErr := range []error{nil, errors.New("native login failed"), context.DeadlineExceeded} {
		api := &authSSM{values: map[string]string{}}
		h, err := authhandoff.New(api, authhandoff.Binding{Provider: "codex", AttemptID: "testattempt00001", HandoffID: "0123456789abcdef0123456789abcdef", CheckpointParameter: "/multi-agent-reviewer/auth-handoff/ui-codex/test/checkpoint"})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		if err := h.Publish(ctx, authhandoff.Checkpoint{URL: "https://auth.openai.com/codex/device", Code: "ABCD-1234", ResponseShape: "browser-device-approval"}); err != nil {
			t.Fatal(err)
		}
		cancel()
		out, got := finishNativeAuth(ctx, "codex", authErr, func(clean context.Context) error {
			if clean.Err() != nil {
				t.Fatal("cleanup inherited cancelled login context")
			}
			deadline, ok := clean.Deadline()
			if !ok || time.Until(deadline) > 10*time.Second {
				t.Fatal("cleanup is unbounded")
			}
			return h.Cleanup(clean)
		})
		if len(api.values) != 0 {
			t.Fatal("native exit left approval checkpoint behind")
		}
		if authErr == nil {
			if got != nil || out.Status != StatusRecorded {
				t.Fatal("successful cleanup did not complete auth")
			}
		} else if !errors.Is(got, authErr) || out.Status != StatusStageFailed {
			t.Fatal("native error hidden")
		}
	}
	cleanupErr := errors.New("checkpoint cleanup failed")
	out, err := finishNativeAuth(context.Background(), "codex", nil, func(context.Context) error { return cleanupErr })
	if !errors.Is(err, cleanupErr) || out.Status != StatusStageFailed {
		t.Fatal("cleanup failure reported as unqualified success")
	}
}

func TestAntigravityLoginKeepsGeminiHomePrivateAndObservesSharedToken(t *testing.T) {
	root := t.TempDir()
	shared := filepath.Join(root, "shared")
	if err := os.Mkdir(shared, 0700); err != nil {
		t.Fatal(err)
	}
	home, auth, check, err := (reviewer.Config{AuthSource: shared, Runtime: filepath.Join(root, "private")}).LoginRuntime(reviewer.Antigravity)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	// Cancellation prevents a native process or OAuth request. Exercise the
	// login's actual filesystem wiring before the process boundary.
	_ = runAntigravityAuth(ctx, "/bin/true", nil, nil, auth, home)
	gemini := filepath.Join(home, ".gemini")
	if target, err := os.Readlink(gemini); err != nil || target != auth {
		t.Fatalf("Gemini home target=%q err=%v", target, err)
	}
	if err := os.WriteFile(filepath.Join(gemini, "history"), []byte("private-login-state"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gemini, "antigravity-oauth-token"), []byte("synthetic-token"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := check(nil); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(shared); err != nil || len(entries) != 1 || entries[0].Name() != "antigravity-oauth-token" {
		t.Fatalf("shared entries=%v err=%v", entries, err)
	}
}

func (f *authSSM) GetParameter(_ context.Context, in *ssm.GetParameterInput, _ ...func(*ssm.Options)) (*ssm.GetParameterOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	value, ok := f.values[aws.ToString(in.Name)]
	if !ok {
		return nil, &ssmtypes.ParameterNotFound{}
	}
	return &ssm.GetParameterOutput{Parameter: &ssmtypes.Parameter{Value: aws.String(value)}}, nil
}

func (f *authSSM) PutParameter(_ context.Context, in *ssm.PutParameterInput, _ ...func(*ssm.Options)) (*ssm.PutParameterOutput, error) {
	if f.putErr != nil {
		return nil, f.putErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.values == nil {
		f.values = map[string]string{}
	}
	f.values[aws.ToString(in.Name)] = aws.ToString(in.Value)
	return &ssm.PutParameterOutput{}, nil
}

func (f *authSSM) DeleteParameter(_ context.Context, in *ssm.DeleteParameterInput, _ ...func(*ssm.Options)) (*ssm.DeleteParameterOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.values, aws.ToString(in.Name))
	return &ssm.DeleteParameterOutput{}, nil
}

func TestAntigravityApprovalWaitsForCompleteURLAcrossWrites(t *testing.T) {
	client := &authSSM{values: map[string]string{}}
	handoff, err := authhandoff.New(client, authhandoff.Binding{Provider: reviewer.Antigravity, AttemptID: "agyattempt00001", HandoffID: "0123456789abcdef0123456789abcdef", CheckpointParameter: "/test/checkpoint"})
	if err != nil {
		t.Fatal(err)
	}
	observer := &authObserver{ctx: context.Background(), provider: reviewer.Antigravity, handoff: handoff}
	const url = "https://accounts.google.com/o/oauth2/auth?client_id=synthetic&redirect_uri=https%3A%2F%2Fantigravity.google&state=complete-state"
	for _, b := range []byte(url) {
		if _, err := observer.Write([]byte{b}); err != nil {
			t.Fatal(err)
		}
		if len(client.values) != 0 {
			t.Fatal("unterminated approval URL published before all terminal bytes arrived")
		}
	}
	if _, err := observer.Write([]byte("\n")); err != nil {
		t.Fatal(err)
	}
	checkpoint, found, err := handoff.PeekCheckpoint(context.Background())
	if err != nil || !found || checkpoint.URL != url {
		t.Fatalf("complete approval not published: found=%v err=%v", found, err)
	}
}

func TestAuthObserverPreservesHandoffPublishError(t *testing.T) {
	client := &authSSM{putErr: errors.New("parameter is invalid")}
	handoff, err := authhandoff.New(client, authhandoff.Binding{
		Provider:            reviewer.Codex,
		AttemptID:           "codexattempt0001",
		HandoffID:           "0123456789abcdef0123456789abcdef",
		CheckpointParameter: "/multi-agent-reviewer/auth-handoff/x/checkpoint",
	})
	if err != nil {
		t.Fatal(err)
	}
	observer := &authObserver{ctx: context.Background(), provider: reviewer.Codex, handoff: handoff}
	_, err = observer.Write([]byte("Open https://auth.openai.com/codex/device\nenter this code: ABCD-EFGH\n"))
	if err == nil {
		t.Fatal("publish failure was swallowed")
	}
	if strings.Contains(err.Error(), "Antigravity sign-in did not complete; start the connection again") {
		t.Fatalf("handoff error collapsed: %v", err)
	}
	if !strings.Contains(err.Error(), "could not be published") {
		t.Fatalf("err=%v", err)
	}
}

func TestAuthObserverParsesCodexDeviceInstructionsAcrossWrites(t *testing.T) {
	client := &authSSM{values: map[string]string{}}
	handoff, err := authhandoff.New(client, authhandoff.Binding{Provider: reviewer.Codex, AttemptID: "codexattempt0001", HandoffID: "0123456789abcdef0123456789abcdef", CheckpointParameter: "/test/checkpoint"})
	if err != nil {
		t.Fatal(err)
	}
	observer := &authObserver{ctx: context.Background(), provider: reviewer.Codex, handoff: handoff}
	// Pinned Codex 0.153.0 output, with a synthetic code. The introductory
	// phrase is not a code, and partial writes must not publish a truncated one.
	for _, part := range []string{
		"Follow these steps to sign in with ChatGPT using device code authorization:\n\n1. Open this link in your browser and sign in to your account\n   https://auth.openai.com/codex/device\n\n",
		"2. Enter this one-time code \x1b[90m(expires in 15 minutes)\x1b[0m\n   \x1b[94mABCD",
		"-EFGHI\x1b[0m",
	} {
		if _, err := observer.Write([]byte(part)); err != nil {
			t.Fatal(err)
		}
		if len(client.values) != 0 {
			t.Fatal("published introductory text or incomplete code")
		}
	}
	if _, err := observer.Write([]byte("\n")); err != nil {
		t.Fatal(err)
	}
	checkpoint, found, err := handoff.TakeCheckpoint(context.Background())
	if err != nil || !found || checkpoint.Code != "ABCD-EFGHI" || checkpoint.URL != codexDeviceURL {
		t.Fatalf("checkpoint=%+v found=%v err=%v", checkpoint, found, err)
	}
}

func TestAuthObserverParsesPinnedGrokDeviceInstructions(t *testing.T) {
	client := &authSSM{values: map[string]string{}}
	handoff, err := authhandoff.New(client, authhandoff.Binding{Provider: reviewer.Grok, AttemptID: "grokattempt00001", HandoffID: "0123456789abcdef0123456789abcdef", CheckpointParameter: "/test/checkpoint"})
	if err != nil {
		t.Fatal(err)
	}
	observer := &authObserver{ctx: context.Background(), provider: reviewer.Grok, handoff: handoff}
	_, err = observer.Write([]byte("To sign in, open this URL in your browser:\n\n  https://accounts.x.ai/oauth2/device?user_code=ABCD-EFGH\n\n  (Could not open browser automatically — open the URL above manually.)\n\nConfirm this code in your browser:\n\n  ABCD-EFGH\n\nWaiting for authorization...\n"))
	if err != nil {
		t.Fatal(err)
	}
	checkpoint, found, err := handoff.TakeCheckpoint(context.Background())
	if err != nil || !found || checkpoint.Code != "ABCD-EFGH" || checkpoint.URL != "https://accounts.x.ai/oauth2/device?user_code=ABCD-EFGH" {
		t.Fatalf("checkpoint=%+v found=%v err=%v", checkpoint, found, err)
	}
}

func TestAuthObserverParsesPinnedMuseDeviceInstructions(t *testing.T) {
	client := &authSSM{values: map[string]string{}}
	handoff, err := authhandoff.New(client, authhandoff.Binding{Provider: reviewer.Muse, AttemptID: "museattempt00001", HandoffID: "0123456789abcdef0123456789abcdef", CheckpointParameter: "/test/checkpoint"})
	if err != nil {
		t.Fatal(err)
	}
	observer := &authObserver{ctx: context.Background(), provider: reviewer.Muse, handoff: handoff}
	_, err = observer.Write([]byte("To sign in, open this URL in your browser:\n\n  https://auth.meta.com/oauth/device/?code=ABCD-EFGH\n\n  (Could not open browser automatically — open the URL above manually.)\n\nconfirm this code matches:\n\n  ABCD-EFGH\n\nWaiting for authorization...\n"))
	if err != nil {
		t.Fatal(err)
	}
	checkpoint, found, err := handoff.TakeCheckpoint(context.Background())
	if err != nil || !found || checkpoint.Code != "ABCD-EFGH" || checkpoint.URL != "https://auth.meta.com/oauth/device/?code=ABCD-EFGH" {
		t.Fatalf("checkpoint=%+v found=%v err=%v", checkpoint, found, err)
	}
}

func TestAuthCommandUsesFreshHomeNotDurableMount(t *testing.T) {
	home := filepath.Join(WorkRoot, "home")
	auth := filepath.Join(RuntimeRoot, "auth")
	_, args, env, err := authCommand(reviewer.Codex, home, auth)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(env, "\n")
	if !strings.Contains(joined, "CODEX_HOME="+auth) {
		t.Fatalf("CODEX_HOME missing: %s", joined)
	}
	if strings.Contains(joined, "CODEX_HOME="+AuthMount) {
		t.Fatal("Codex login pointed CODEX_HOME at the durable mount")
	}
	if !strings.Contains(strings.Join(args, " "), `-c cli_auth_credentials_store="file"`) {
		t.Fatal("Codex login must save to its file credential store")
	}
}

func TestGrokLoginCommandWritesOnlyItsPrivateCandidate(t *testing.T) {
	// The command never resolves the durable store again, so an unreadable or
	// changed generation binding cannot redirect the native login writer.
	mount := t.TempDir()
	if err := os.WriteFile(filepath.Join(mount, ".mar-current"), []byte("not-a-generation"), 0o600); err != nil {
		t.Fatal(err)
	}
	prev := durableAuthMount
	durableAuthMount = mount
	t.Cleanup(func() { durableAuthMount = prev })
	home := filepath.Join(WorkRoot, "home")
	auth := filepath.Join(RuntimeRoot, "auth")
	path, args, env, err := authCommand(reviewer.Grok, home, auth)
	if err != nil {
		t.Fatal(err)
	}
	if path != "/opt/providers/grok/grok" || strings.Join(args, " ") != "login --device-auth" {
		t.Fatalf("unexpected Grok login command: %s %v", path, args)
	}
	joined := strings.Join(env, "\n")
	if !strings.Contains(joined, "GROK_AUTH_PATH="+filepath.Join(auth, "auth.json")) || !strings.Contains(joined, "GROK_HOME="+auth) {
		t.Fatalf("Grok login is not confined to its private candidate: %s", joined)
	}
	if strings.Contains(joined, mount) || strings.Contains(joined, AuthMount) {
		t.Fatal("Grok login can write the durable credential store directly")
	}
}

// Run explicitly inside the trusted image with disposable /work and /tmp.
func TestAuthenticateUnprivilegedCredentialHandoff(t *testing.T) {
	if os.Geteuid() != 0 || os.Getenv("MAR_CONTAINER_AUTH_TEST") != "1" {
		t.Skip("requires the isolated root container authentication test")
	}
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_ACCESS_KEY_ID", "synthetic-test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "synthetic-test")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	ssmServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Amz-Target") != "AmazonSSM.DeleteParameter" {
			t.Errorf("unexpected SSM operation: %s", r.Header.Get("X-Amz-Target"))
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer ssmServer.Close()
	t.Setenv("AWS_ENDPOINT_URL_SSM", ssmServer.URL)
	parent := t.TempDir()
	if err := os.Chmod(parent, 0711); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(parent, "credentials")
	if err := os.Mkdir(source, 0700); err != nil {
		t.Fatal(err)
	}
	oldMount, oldRun := durableAuthMount, runAuthProcess
	durableAuthMount = source
	t.Cleanup(func() { durableAuthMount, runAuthProcess = oldMount, oldRun })
	runAuthProcess = func(ctx context.Context, provider, home, auth string, _ *authhandoff.Handoff) error {
		cmd := exec.CommandContext(ctx, "/bin/sh", "-c", `test ! -e "$AUTH/auth.json" && test ! -L "$AUTH/auth.json" && test -w "$HOME" && printf synthetic-login > "$AUTH/auth.json"`)
		cmd.Env = []string{"HOME=" + home, "AUTH=" + auth, "STORE=" + source}
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: NativeCredential()}
		return cmd.Run()
	}
	for _, provider := range []string{reviewer.Codex, reviewer.Grok} {
		t.Run(provider, func(t *testing.T) {
			testCredentialHandoff(t, provider, source)
		})
	}
}

func testCredentialHandoff(t *testing.T, provider, source string) {
	writeCandidate := runAuthProcess
	t.Cleanup(func() { runAuthProcess = writeCandidate })
	request := []byte(`{"provider":"` + provider + `","attempt_id":"aaaaaaaaaaaaaaaa","handoff_id":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","checkpoint_parameter":"/multi-agent-reviewer/auth-handoff/test/checkpoint"}`)
	_ = os.Remove(filepath.Join(source, "auth.json"))
	result, err := Authenticate(context.Background(), request, Host{})
	if err != nil || result.Status != StatusRecorded {
		t.Fatalf("authentication failed: outcome=%+v err=%v", result, err)
	}
	body, err := os.ReadFile(filepath.Join(source, "auth.json"))
	if err != nil || string(body) != "synthetic-login" {
		t.Fatalf("native credential was not persisted: %v", err)
	}
	for _, nativeErr := range []error{errors.New("native login failed"), context.Canceled, context.DeadlineExceeded} {
		t.Run(nativeErr.Error(), func(t *testing.T) {
			if err := os.WriteFile(filepath.Join(source, "auth.json"), []byte("existing-synthetic"), 0600); err != nil {
				t.Fatal(err)
			}
			runAuthProcess = func(ctx context.Context, provider, home, auth string, h *authhandoff.Handoff) error {
				if err := writeCandidate(ctx, provider, home, auth, h); err != nil {
					t.Errorf("native candidate setup failed: %v", err)
					return err
				}
				return nativeErr
			}
			result, err := Authenticate(context.Background(), request, Host{})
			if !errors.Is(err, nativeErr) || result.Status != "auth_failed" || result.Stage != "auth" {
				t.Fatalf("native failure lost: outcome=%+v err=%v", result, err)
			}
			body, err := os.ReadFile(filepath.Join(source, "auth.json"))
			if err != nil || string(body) != "existing-synthetic" {
				t.Fatal("failed native login published its private candidate")
			}
		})
	}
}

func TestAntigravityAuthUsesInteractivePTYCommand(t *testing.T) {
	path, args, env, err := authCommand(reviewer.Antigravity, filepath.Join(WorkRoot, "home"), filepath.Join(RuntimeRoot, "auth"))
	if err != nil {
		t.Fatal(err)
	}
	if path != "/opt/providers/antigravity/agy" || len(args) != 0 {
		t.Fatalf("path=%q args=%v", path, args)
	}
	joined := strings.Join(env, "\n")
	for _, want := range []string{"JETSKI_APP_DATA_DIR=" + filepath.Join(RuntimeRoot, "auth"), "HOME=" + filepath.Join(WorkRoot, "home"), "TERM=xterm-256color", "SSH_TTY=/dev/pts/0"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("environment omitted %q", want)
		}
	}
}

func TestAuthExtractionUsesPackageRegexes(t *testing.T) {
	plain := stripANSI([]byte("\x1b[31menter this code: ABCD-EFGH\nhttps://accounts.x.ai/oauth2/device?user_code=ABCD-EFGH\x1b[0m"))
	if got := firstDeviceCode(plain); got != "ABCD-EFGH" {
		t.Fatalf("device code=%q", got)
	}
	if got := firstProviderURL(reviewer.Grok, plain); got != "https://accounts.x.ai/oauth2/device?user_code=ABCD-EFGH" {
		t.Fatalf("url=%q", got)
	}
}

func TestAuthURLsAreProviderBound(t *testing.T) {
	cases := []struct {
		provider string
		url      string
		want     bool
	}{
		{reviewer.Codex, codexDeviceURL, true},
		{reviewer.Codex, "https://evil.example/codex/device", false},
		{reviewer.Grok, "https://accounts.x.ai/oauth2/device?user_code=ABCD", true},
		{reviewer.Grok, "https://accounts.x.ai.evil.example/oauth2/device", false},
		{reviewer.Antigravity, "https://accounts.google.com/o/oauth2/auth?state=x", true},
		{reviewer.Antigravity, "https://accounts.google.com:444/o/oauth2/auth?state=x", false},
	}
	for _, tc := range cases {
		if got := validProviderURL(tc.provider, tc.url); got != tc.want {
			t.Errorf("validProviderURL(%q, %q)=%v want %v", tc.provider, tc.url, got, tc.want)
		}
	}
}

func TestAntigravityResponseValidation(t *testing.T) {
	if !validAntigravityResponse("code-part#state-part") {
		t.Fatal("valid authorization response was rejected")
	}
	for _, invalid := range []string{"", "abc", "has space", "AIza-secret", "GOOGLE_API_KEY=value"} {
		if validAntigravityResponse(invalid) {
			t.Fatalf("invalid response %q was accepted", invalid)
		}
	}
}

func TestAntigravityTokenDigestTreatsEmptyFileAsUnwritten(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "antigravity-oauth-token"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	digest, err := antigravityTokenDigest(root)
	if err != nil || digest != "" {
		t.Fatalf("digest=%q err=%v", digest, err)
	}
}

func TestAntigravityAuthRunsInteractivePTYAndPublishesAtomicToken(t *testing.T) {
	root := t.TempDir()
	shared := t.TempDir()
	_, authRoot, complete, err := (reviewer.Config{AuthSource: shared, Runtime: filepath.Join(root, "login")}).LoginRuntime(reviewer.Antigravity)
	if err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(root, "fake-antigravity")
	body := "#!/bin/sh\n" +
		"printf 'Select login method:\\n > 1. Google OAuth\\n'\n" +
		"IFS= read -r menu\n" +
		"printf 'https://accounts.google.com/o/oauth2/auth?state=test\\n'\n" +
		"IFS= read -r response\n" +
		"test \"$response\" = 'code-part#state-part'\n" +
		"printf 'durable-token' > \"$TEST_AUTH_ROOT/native.tmp\"\n" +
		"mv \"$TEST_AUTH_ROOT/native.tmp\" \"$TEST_AUTH_ROOT/antigravity-oauth-token\"\n" +
		"sleep 30\n"
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	client := &authSSM{values: map[string]string{}}
	handoff, err := authhandoff.New(client, authhandoff.Binding{
		Provider:            reviewer.Antigravity,
		AttemptID:           "antigravity00001",
		HandoffID:           "0123456789abcdef0123456789abcdef",
		CheckpointParameter: "/auth/checkpoint",
		ResponseParameter:   "/auth/response",
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	go func() {
		for ctx.Err() == nil {
			if _, found, _ := handoff.TakeCheckpoint(ctx); found {
				_ = handoff.PutResponse(ctx, "code-part#state-part")
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	env := []string{"PATH=" + os.Getenv("PATH"), "TEST_AUTH_ROOT=" + authRoot, "TERM=xterm-256color"}
	if err := runAntigravityAuthProcess(ctx, script, env, handoff, nil, authRoot, root); err != nil {
		t.Fatal(err)
	}
	if err := complete(nil); err != nil {
		t.Fatal(err)
	}
	if digest, err := antigravityTokenDigest(shared); err != nil || digest == "" {
		t.Fatalf("digest=%q err=%v", digest, err)
	}
}

// captureAuthLogs installs the production JSON handler into a buffer and
// returns a function that decodes the emitted records.
func captureAuthLogs(t *testing.T) func() []map[string]any {
	t.Helper()
	var logs bytes.Buffer
	previous := slog.Default()
	logctx.Start(&logs, "cloudstage")
	t.Cleanup(func() { slog.SetDefault(previous) })
	return func() []map[string]any {
		var records []map[string]any
		for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
			if line == "" {
				continue
			}
			var record map[string]any
			if err := json.Unmarshal([]byte(line), &record); err != nil {
				t.Fatalf("log line is not JSON: %q", line)
			}
			records = append(records, record)
		}
		return records
	}
}

func authEvent(records []map[string]any, event string) map[string]any {
	for _, record := range records {
		if record["event"] == event {
			return record
		}
	}
	return nil
}

func TestAuthenticateFailureReportsClassifiedOutcomeAndErrorLog(t *testing.T) {
	records := captureAuthLogs(t)
	oldMount := durableAuthMount
	durableAuthMount = filepath.Join(t.TempDir(), "missing")
	t.Cleanup(func() { durableAuthMount = oldMount })
	request := []byte(`{"provider":"grok","attempt_id":"grokattempt00001","handoff_id":"0123456789abcdef0123456789abcdef","checkpoint_parameter":"/multi-agent-reviewer/auth-handoff/grokattempt00001/checkpoint"}`)
	out, err := Authenticate(context.Background(), request, Host{})
	if err == nil {
		t.Fatal("missing durable auth source was accepted")
	}
	want := Outcome{Status: "auth_failed", Stage: "auth", Provider: "grok", Classification: "authentication_required", Phase: "auth-source", Message: "provider sign-in storage is not available; check the provider sign-in storage mount in AWS"}
	if out.Status != want.Status || out.Stage != want.Stage || out.Provider != want.Provider || out.Classification != want.Classification || out.Phase != want.Phase || out.Message != want.Message {
		t.Fatalf("outcome=%+v", out)
	}
	var encoded map[string]any
	if json.Unmarshal(EncodeOutcome(out), &encoded) != nil || encoded["classification"] != "authentication_required" || encoded["stage"] != "auth" {
		t.Fatalf("stdout outcome lost the classification: %s", EncodeOutcome(out))
	}
	logs := records()
	// The validated attempt's correlation is bound to the task context, so
	// every record logged with it (including SSM service failures) carries it.
	entered := authEvent(logs, "task_entered")
	if entered == nil || entered["level"] != "INFO" || entered["provider"] != "grok" || entered["attempt_id"] != "grokattempt00001" {
		t.Fatalf("task_entered=%v", entered)
	}
	finished := authEvent(logs, "task_finished")
	if finished == nil {
		t.Fatalf("task_finished missing: %v", logs)
	}
	for key, value := range map[string]any{
		"level": "ERROR", "msg": "provider_auth_progress", "provider": "grok", "attempt_id": "grokattempt00001",
		"success": false, "deadline_exceeded": false, "status": "auth_failed",
		"classification": "authentication_required", "phase": "auth-source", "message": want.Message,
	} {
		if finished[key] != value {
			t.Fatalf("task_finished %s=%v want %v: %v", key, finished[key], value, finished)
		}
	}
	if strings.Contains(fmt.Sprint(logs), "0123456789abcdef0123456789abcdef") {
		t.Fatal("handoff id was logged")
	}
}

func TestAuthenticateRejectsInvalidRequestWithStructuredEvent(t *testing.T) {
	records := captureAuthLogs(t)
	request := []byte(`{"provider":"grok","attempt_id":"grokattempt00001","handoff_id":"not-a-private-handoff","checkpoint_parameter":"/multi-agent-reviewer/auth-handoff/grokattempt00001/checkpoint"}`)
	out, err := Authenticate(context.Background(), request, Host{})
	if reviewer.Classify(err) != reviewer.InvalidRequest {
		t.Fatalf("err=%v", err)
	}
	// The specific MAR-authored validation reason survives to the outcome.
	if out.Status != "auth_failed" || out.Stage != "auth" || out.Classification != "invalid_request" || out.Phase != "request" || out.Message != "handoff id is invalid" || out.Provider != "" {
		t.Fatalf("outcome=%+v", out)
	}
	logs := records()
	if len(logs) != 1 {
		t.Fatalf("records=%v", logs)
	}
	record := logs[0]
	if record["level"] != "ERROR" || record["msg"] != "provider_auth_failed" || record["reason"] != "invalid_request" ||
		record["classification"] != "invalid_request" || record["phase"] != "request" || record["message"] != "handoff id is invalid" || record["status"] != "auth_failed" {
		t.Fatalf("record=%v", record)
	}
	// Identity from a rejected request is untrusted and is not logged.
	if _, ok := record["provider"]; ok {
		t.Fatalf("untrusted provider was logged: %v", record)
	}
	if _, ok := record["attempt_id"]; ok {
		t.Fatalf("untrusted attempt id was logged: %v", record)
	}
	if strings.Contains(fmt.Sprint(logs), "not-a-private-handoff") || strings.Contains(out.Message, "not-a-private-handoff") {
		t.Fatal("raw request content was reported")
	}

	// An unknown provider is reported specifically, without repeating the raw input.
	records = captureAuthLogs(t)
	out, _ = Authenticate(context.Background(), []byte(`{"provider":"raw-provider-text","attempt_id":"grokattempt00001","handoff_id":"0123456789abcdef0123456789abcdef","checkpoint_parameter":"/multi-agent-reviewer/auth-handoff/grokattempt00001/checkpoint"}`), Host{})
	if out.Classification != "invalid_request" || out.Message != "provider selection names an unknown provider; use codex, claude, antigravity, grok, muse" || strings.Contains(out.Message, "raw-provider-text") {
		t.Fatalf("outcome=%+v", out)
	}
	if strings.Contains(fmt.Sprint(records()), "raw-provider-text") {
		t.Fatal("raw provider text was logged")
	}
}

func TestFinishAuthTaskReportsHandoffServiceFailure(t *testing.T) {
	records := captureAuthLogs(t)
	const sdkText = "User arn:aws:iam::123456789012:user/private is not authorized"
	h, err := authhandoff.New(&authSSM{putErr: &smithy.GenericAPIError{Code: "AccessDeniedException", Message: sdkText}}, authhandoff.Binding{
		Provider: "codex", AttemptID: "codexattempt0001", HandoffID: "0123456789abcdef0123456789abcdef",
		CheckpointParameter: "/multi-agent-reviewer/auth-handoff/codexattempt0001/checkpoint",
		ResultParameter:     "/multi-agent-reviewer/auth-handoff/codexattempt0001/result",
	})
	if err != nil {
		t.Fatal(err)
	}
	publishErr := h.PublishConnected(context.Background())
	if publishErr == nil {
		t.Fatal("denied result publication succeeded")
	}
	req := AuthRequest{Provider: "codex", AttemptID: "codexattempt0001"}
	out, err := finishAuthTask(context.Background(), req, time.Now(), Outcome{Status: StatusStageFailed, Provider: "codex"}, publishErr)
	if !errors.Is(err, publishErr) || out.Status != "auth_failed" || out.Classification != "artifact_transfer_failed" || out.Phase != "auth-handoff" || out.Message != "saved connection could not be confirmed" {
		t.Fatalf("outcome=%+v err=%v", out, err)
	}
	finished := authEvent(records(), "task_finished")
	for key, value := range map[string]any{
		"level": "ERROR", "provider": "codex", "attempt_id": "codexattempt0001", "classification": "artifact_transfer_failed",
		"phase": "auth-handoff", "message": "saved connection could not be confirmed",
		"aws_service": "SSM", "aws_operation": "PutParameter", "error_code": "AccessDeniedException", "transport": "service",
	} {
		if finished[key] != value {
			t.Fatalf("task_finished %s=%v want %v: %v", key, finished[key], value, finished)
		}
	}
	if _, ok := finished["service_request_id"]; ok {
		t.Fatalf("unavailable service_request_id was logged: %v", finished)
	}
	if strings.Contains(fmt.Sprint(finished), "not authorized") {
		t.Fatal("SDK error text was logged")
	}
}

func TestFinishAuthTaskClassifiesDeadlineAndSuccess(t *testing.T) {
	records := captureAuthLogs(t)
	req := AuthRequest{Provider: "codex", AttemptID: "codexattempt0001"}
	out, err := finishAuthTask(context.Background(), req, time.Now(), Outcome{}, context.DeadlineExceeded)
	if !errors.Is(err, context.DeadlineExceeded) || out.Classification != "timed_out" || out.Message != "sign-in was not completed in time; start the connection again" {
		t.Fatalf("outcome=%+v err=%v", out, err)
	}
	if finished := authEvent(records(), "task_finished"); finished["level"] != "ERROR" || finished["deadline_exceeded"] != true || finished["classification"] != "timed_out" {
		t.Fatalf("task_finished=%v", finished)
	}
	records = captureAuthLogs(t)
	success := Outcome{Status: StatusRecorded, Provider: "codex", Classification: "success"}
	out, err = finishAuthTask(context.Background(), req, time.Now(), success, nil)
	if err != nil || out != success {
		t.Fatalf("outcome=%+v err=%v", out, err)
	}
	finished := authEvent(records(), "task_finished")
	if finished["level"] != "INFO" || finished["success"] != true {
		t.Fatalf("task_finished=%v", finished)
	}
	if _, ok := finished["classification"]; ok {
		t.Fatalf("successful task logged failure fields: %v", finished)
	}
}

type authStopStream struct {
	mu     sync.Mutex
	logs   bytes.Buffer
	marker string
}

func (w *authStopStream) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if bytes.Contains(p, []byte(`"msg":"stop_requested"`)) {
		if err := os.WriteFile(w.marker, []byte("logged"), 0600); err != nil {
			return 0, err
		}
	}
	return w.logs.Write(p)
}

func TestSignInStopWarningPrecedesTerm(t *testing.T) {
	for _, provider := range []string{reviewer.Codex, reviewer.Antigravity} {
		t.Run(provider, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "login")
			script := `#!/bin/sh
trap '' HUP
trap 'if [ -s "$HOME/stop-log" ]; then : > "$HOME/term-after-log"; fi; exit 42' TERM
: > "$HOME/ready"
while :; do /bin/sleep 1; done
`
			if err := os.WriteFile(path, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			logs := &authStopStream{marker: filepath.Join(root, "stop-log")}
			old := slog.Default()
			slog.SetDefault(logctx.New(logs, "auth"))
			defer slog.SetDefault(old)
			ctx, cancel := context.WithTimeout(logctx.With(context.Background(), logctx.Provider, provider), 5*time.Second)
			defer cancel()
			h, err := authhandoff.New(&authSSM{values: map[string]string{}}, authhandoff.Binding{
				Provider: provider, AttemptID: "synthetic", HandoffID: "synthetic",
				CheckpointParameter: "/test/checkpoint", ResponseParameter: "/test/response",
			})
			if err != nil {
				t.Fatal(err)
			}
			// The trap verifies actual signal delivery after the logger has
			// written. PTY closure can occur before the subprocess is reaped.
			done := make(chan error, 1)
			go func() {
				env := []string{"HOME=" + root, "PATH=/usr/bin:/bin"}
				if provider == reviewer.Antigravity {
					done <- runAntigravityAuthProcess(ctx, path, env, h, nil, root, root)
					return
				}
				done <- runDeviceAuth(ctx, provider, path, nil, env, root, nil, h)
			}()
			waitFile := func(name string) {
				t.Helper()
				deadline := time.Now().Add(3 * time.Second)
				for {
					if _, err := os.Stat(filepath.Join(root, name)); err == nil {
						return
					}
					if time.Now().After(deadline) {
						t.Fatalf("sign-in never reached %s", name)
					}
					time.Sleep(5 * time.Millisecond)
				}
			}
			waitFile("ready")
			cancel()
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Fatalf("sign-in cancellation changed: %v", err)
			}
			waitFile("term-after-log")
			logs.mu.Lock()
			defer logs.mu.Unlock()
			var stops []map[string]any
			for _, line := range logctxtest.Lines(t, logs.logs.Bytes()) {
				if line["msg"] == "stop_requested" {
					stops = append(stops, line)
				}
			}
			if len(stops) != 1 || stops[0]["level"] != "WARN" || stops[0]["reason"] != "sign_in_ended" ||
				stops[0]["target"] != "native_process" || stops[0]["provider"] != provider || stops[0]["output_saved"] != nil {
				t.Fatalf("sign-in stop diagnostics: %v", stops)
			}
		})
	}
}
