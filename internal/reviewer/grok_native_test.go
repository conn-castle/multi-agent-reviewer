package reviewer

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Run inside the candidate Grok image. Only local protocol initialization is
// performed; synthetic API credentials and loopback metadata replace auth/model
// services. There is no prompt or model request.
func TestGrokNativeRepositoryDiscovery(t *testing.T) {
	if os.Getenv("MAR_GROK_NATIVE_TEST") != "1" {
		t.Skip("run in a built Grok image with MAR_GROK_NATIVE_TEST=1")
	}
	if os.Getuid() != 0 || os.Getenv("MAR_NATIVE_VERSION") != "grok-1.0.46" {
		t.Fatal("requires the pinned Grok image's trusted root parent")
	}
	root := t.TempDir()
	for _, dir := range []string{filepath.Dir(root), root} {
		if err := os.Chmod(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	// Exercise Git's own config quoting, including whitespace and backslashes.
	checkout := filepath.Join(root, "checkout with \"quotes\" \\ and\nnewline")
	head := initGitCheckout(t, checkout)
	other := filepath.Join(root, "other-checkout")
	initGitCheckout(t, other)
	auth := filepath.Join(root, "credentials")
	if err := os.Mkdir(auth, 0755); err != nil {
		t.Fatal(err)
	}
	seedTestCredentials(t, Grok, auth)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("unexpected native service request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"data":[{"id":"grok-4.6","object":"model"}]}`)
	}))
	defer server.Close()
	for _, tc := range []struct {
		name         string
		removeConfig bool
		nativeCwd    string
		wantGit      bool
	}{
		{"command environment alone", true, checkout, false},
		{"private home config", false, checkout, true},
		{"another checkout stays untrusted", false, other, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			runner := &grokDiscoveryRunner{url: server.URL, removeConfig: tc.removeConfig, nativeCwd: tc.nativeCwd}
			r := GrokReviewer{Config{Binary: "/opt/providers/grok/grok", AuthSource: auth,
				Runtime: filepath.Join(root, tc.name), Credential: &syscall.Credential{Uid: 65532, Gid: 65532}, Runner: runner}}
			req := ReviewRequest{CheckoutPath: checkout, BaseCommit: strings.Repeat("a", 40), HeadCommit: head,
				OutputPath: filepath.Join(root, tc.name+".output"), Model: "grok-4.6", Reasoning: "medium"}
			if err := r.Review(ctx, req); err != nil {
				t.Fatalf("adapter: %v; native initialization: %v", err, runner.err)
			}
			if runner.isGit != tc.wantGit || (tc.wantGit && runner.gitRoot != checkout) {
				t.Fatalf("native context: isGitRepo=%t gitRoot=%q, want isGitRepo=%t", runner.isGit, runner.gitRoot, tc.wantGit)
			}
			if runner.ownerWarning == tc.wantGit {
				t.Fatalf("ownership warning=%t, want %t", runner.ownerWarning, !tc.wantGit)
			}
			t.Logf("native isGitRepo=%t, correct gitRoot=%t, ownership warning=%t", runner.isGit, runner.gitRoot == checkout, runner.ownerWarning)
			info, err := os.Stat(checkout)
			if err != nil || info.Sys().(*syscall.Stat_t).Uid != 0 || CheckoutIntegrity(ctx, checkout, head) != "clean" {
				t.Fatal("trusted checkout ownership or integrity changed")
			}
		})
	}
	entries, err := os.ReadDir(auth)
	if err != nil || len(entries) != 1 || entries[0].Name() != "auth.json" {
		t.Fatal("private configuration leaked into shared credentials")
	}
}

type grokDiscoveryRunner struct {
	url          string
	removeConfig bool
	nativeCwd    string
	isGit        bool
	gitRoot      string
	ownerWarning bool
	err          error
}

func (r *grokDiscoveryRunner) Run(ctx context.Context, spec ProcessSpec) (result ProcessResult, returnedErr error) {
	defer func() { r.err = returnedErr }()
	config := filepath.Join(envValue(spec, "HOME"), ".gitconfig")
	if r.removeConfig {
		// Reproduce the previous command-scoped environment with no home config.
		if err := os.Remove(config); err != nil && !os.IsNotExist(err) {
			return ProcessResult{}, err
		}
	}
	env, err := childEnv(spec)
	if err != nil {
		return ProcessResult{}, err
	}
	filtered := make([]string, 0, len(env))
	for _, value := range env {
		if !strings.HasPrefix(value, "GROK_DISABLE_API_KEY_AUTH=") && !strings.HasPrefix(value, "GROK_AUTH_PATH=") {
			filtered = append(filtered, value)
		}
	}
	// Test-only synthetic authentication. External networking is disabled by
	// the enclosing container; every service URL override is loopback.
	env = append(filtered, "XAI_API_KEY=synthetic-offline-key", "GROK_DISABLE_API_KEY_AUTH=false")
	cmd := exec.CommandContext(ctx, spec.Path, "--debug-file", filepath.Join(spec.DiagnosticSources[0].Root, spec.DiagnosticSources[0].Path), "agent", "--no-leader",
		"--cli-chat-proxy-base-url", r.url, "--xai-api-base-url", r.url, "stdio")
	cmd.Dir, cmd.Env = spec.Dir, env
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: spec.Credential}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return ProcessResult{}, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return ProcessResult{}, err
	}
	if err := cmd.Start(); err != nil {
		return ProcessResult{}, err
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()
	decoder, encoder := json.NewDecoder(stdout), json.NewEncoder(stdin)
	requests := []any{
		map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}}},
		map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": r.nativeCwd, "mcpServers": []any{}, "_meta": map[string]any{"authMethodId": "xai.api_key"}}},
	}
	for i, request := range requests {
		if err := encoder.Encode(request); err != nil {
			return ProcessResult{}, err
		}
		for {
			var reply struct {
				ID     int             `json:"id"`
				Result json.RawMessage `json:"result"`
				Error  json.RawMessage `json:"error"`
			}
			if err := decoder.Decode(&reply); err != nil {
				return ProcessResult{}, fmt.Errorf("native initialization response: %w", err)
			}
			if reply.ID != i+1 {
				continue
			}
			if len(reply.Error) != 0 {
				return ProcessResult{}, fmt.Errorf("native initialization rejected request %d", reply.ID)
			}
			if reply.ID == 2 {
				var result struct {
					SessionID string `json:"sessionId"`
					Meta      struct {
						IsGit bool   `json:"isGitRepo"`
						Root  string `json:"gitRoot"`
					} `json:"_meta"`
				}
				if err := json.Unmarshal(reply.Result, &result); err != nil || result.SessionID == "" {
					return ProcessResult{}, fmt.Errorf("native session result missing or invalid")
				}
				r.isGit, r.gitRoot = result.Meta.IsGit, result.Meta.Root
			}
			break
		}
	}
	stdin.Close()
	io.Copy(io.Discard, stdout)
	if err := cmd.Wait(); err != nil {
		return ProcessResult{}, fmt.Errorf("native initialization exit: %w", err)
	}
	log, err := os.ReadFile(filepath.Join(spec.DiagnosticSources[0].Root, spec.DiagnosticSources[0].Path))
	if err != nil {
		return ProcessResult{}, err
	}
	r.ownerWarning = bytes.Contains(log, []byte("git repo discovery failed unexpectedly")) && bytes.Contains(log, []byte("not owned by current user"))
	// Adapter completion is a fixture, not a model review result.
	return ProcessResult{Stdout: []byte(`{"stopReason":"end_turn","text":"offline initialization fixture"}`)}, nil
}
