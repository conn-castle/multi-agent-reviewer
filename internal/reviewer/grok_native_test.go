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
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/fstest"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/install"
)

// Run inside the candidate Grok image with synthetic API credentials and
// loopback services only; no external network or real model is used.
func TestGrokNativeRepositoryDiscovery(t *testing.T) {
	if os.Getenv("MAR_GROK_NATIVE_TEST") != "1" {
		t.Skip("run in a built Grok image with MAR_GROK_NATIVE_TEST=1")
	}
	pin := install.EmbeddedNativeRecipe().Providers[Grok]
	if os.Getuid() != 0 || os.Getenv("MAR_NATIVE_VERSION") != "grok-"+pin.Version {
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
			runner := &grokDiscoveryRunner{logf: t.Logf, url: server.URL, removeConfig: tc.removeConfig, nativeCwd: tc.nativeCwd}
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
	t.Run("single mode skips repository instructions", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		singleCheckout, markers := filepath.Join(root, "single-checkout"), filepath.Join(root, "markers")
		if err := os.Mkdir(markers, 0o777); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(markers, 0o777); err != nil {
			t.Fatal(err)
		}
		hookMarker, mcpMarker := filepath.Join(markers, "hook"), filepath.Join(markers, "mcp")
		hookJSON, _ := json.Marshal(map[string]any{"hooks": map[string]any{"SessionStart": []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": fmt.Sprintf("touch %q", hookMarker)}}}}}})
		mcpJSON, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{"mar-test-mcp": map[string]any{"command": "/bin/sh", "args": []string{"-c", `touch "$1"`, "--", mcpMarker}}}})
		if err := os.CopyFS(singleCheckout, fstest.MapFS{
			"CLAUDE.md":                              {Data: []byte("mar-test-claude\n")},
			".claude/CLAUDE.md":                      {Data: []byte("mar-test-dotclaude\n")},
			".grok/rules/mar-test.md":                {Data: []byte("mar-test-grok-rule\n")},
			".claude/rules/mar-test.md":              {Data: []byte("mar-test-claude-rule\n")},
			".cursor/rules/mar-test.mdc":             {Data: []byte("---\nalwaysApply: true\n---\nmar-test-cursor-rule\n")},
			".agents/skills/mar-test-skill/SKILL.md": {Data: []byte("---\nname: mar-test-skill\ndescription: mar-test-desc\n---\nmar-test-body\n")},
			".claude/commands/mar-test-cmd.md":       {Data: []byte("mar-test-cmd\n")},
			".grok/config.toml":                      {Data: []byte("[env]\nMAR_TEST_CFG = \"mar-test-cfg\"\n")},
			".claude/settings.json":                  {Data: hookJSON},
			".mcp.json":                              {Data: mcpJSON},
			".envrc":                                 {Data: []byte("export MAR_TEST_ENVRC=mar-test-envrc\n")},
		}); err != nil {
			t.Fatal(err)
		}
		singleHead := initGitCheckout(t, singleCheckout)
		var posts atomic.Int32
		modelServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, `{"data":[{"id":"grok-4.6","object":"model"}]}`)
				return
			}
			body, err := io.ReadAll(io.LimitReader(r.Body, TransportLimitBytes))
			if err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			posts.Add(1)
			if strings.Contains(string(body), "mar-test-") {
				t.Error("Grok included repository instructions, rules or skills in a model request")
			}
			var req struct{ Stream bool }
			_ = json.Unmarshal(body, &req)
			if req.Stream {
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"grok-4.6\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"Synthetic Grok review.\"},\"finish_reason\":null}]}\n\ndata: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"grok-4.6\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"id":"c1","object":"chat.completion","created":1,"model":"grok-4.6","choices":[{"index":0,"message":{"role":"assistant","content":"Title"},"finish_reason":"stop"}]}`)
		}))
		defer modelServer.Close()
		r := GrokReviewer{Config{Binary: "/opt/providers/grok/grok", AuthSource: auth,
			Runtime: filepath.Join(root, "single-runtime"), Credential: &syscall.Credential{Uid: 65532, Gid: 65532},
			Runner: grokSingleLoopbackRunner(modelServer.URL)}}
		req := ReviewRequest{CheckoutPath: singleCheckout, BaseCommit: strings.Repeat("a", 40), HeadCommit: singleHead,
			OutputPath: filepath.Join(root, "single.output"), Model: "grok-4.6", Reasoning: "medium"}
		if err := r.Review(ctx, req); err != nil {
			t.Fatalf("single review: %v", err)
		}
		modelServer.Close()
		output, err := os.ReadFile(req.OutputPath)
		if err != nil || string(output) != "Synthetic Grok review." || posts.Load() == 0 {
			t.Fatalf("single review output = %q posts=%d err=%v", output, posts.Load(), err)
		}
		for _, marker := range []string{hookMarker, mcpMarker} {
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatalf("Grok executed untrusted project hook or MCP server: %s", marker)
			}
		}
		if CheckoutIntegrity(ctx, singleCheckout, singleHead) != "clean" {
			t.Fatal("single checkout integrity changed")
		}
	})
	entries, err := os.ReadDir(auth)
	if err != nil || len(entries) != 1 || entries[0].Name() != "auth.json" {
		t.Fatal("private configuration leaked into shared credentials")
	}
}

type grokSingleLoopbackRunner string

func (url grokSingleLoopbackRunner) Run(ctx context.Context, spec ProcessSpec) (ProcessResult, error) {
	extra := make([]EnvAssignment, 0, len(spec.ExtraEnv)+5)
	for _, item := range spec.ExtraEnv {
		if item.Name != "GROK_DISABLE_API_KEY_AUTH" && item.Name != "GROK_AUTH_PATH" {
			extra = append(extra, item)
		}
	}
	spec.ExtraEnv = append(extra,
		EnvAssignment{Name: "XAI_API_KEY", Value: "synthetic-offline-key"},
		EnvAssignment{Name: "GROK_DISABLE_API_KEY_AUTH", Value: "false"},
		EnvAssignment{Name: "GROK_XAI_API_BASE_URL", Value: string(url)},
		EnvAssignment{Name: "GROK_CLI_CHAT_PROXY_BASE_URL", Value: string(url)},
		EnvAssignment{Name: "GROK_MODELS_BASE_URL", Value: string(url)},
	)
	return (NativeRunner{}).Run(ctx, spec)
}

type grokDiscoveryRunner struct {
	logf         func(string, ...any)
	url          string
	removeConfig bool
	nativeCwd    string
	isGit        bool
	gitRoot      string
	ownerWarning bool
	err          error
}

func (r *grokDiscoveryRunner) Run(ctx context.Context, spec ProcessSpec) (result ProcessResult, returnedErr error) {
	started := time.Now()
	stage := func(name string) {
		r.logf("Grok init diagnostic: time=%s elapsed=%s stage=%s", time.Now().UTC().Format(time.RFC3339Nano), time.Since(started).Round(time.Millisecond), name)
	}
	var stderr bytes.Buffer
	defer func() {
		// Cleanup below joins the stderr copier before this buffer is read.
		// This fixture supplies only synthetic credentials and offline services.
		if returnedErr != nil && stderr.Len() != 0 {
			returnedErr = fmt.Errorf("%w; native stderr:\n%s", returnedErr, stderr.String())
		}
		r.err = returnedErr
		stage(fmt.Sprintf("returned failure=%t", returnedErr != nil))
	}()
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
	cmd.Stderr = &stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return ProcessResult{}, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return ProcessResult{}, err
	}
	cancelProcess := cmd.Cancel
	cmd.Cancel = func() error {
		// Kill immediately; diagnostics must not postpone cancellation.
		killErr := cancelProcess()
		stage(fmt.Sprintf("context canceled: %v; original kill error=%v", ctx.Err(), killErr))
		time.Sleep(time.Second)
		grokDiscoveryProcessSnapshot(r.logf, "after-kill")
		return killErr
	}
	stage("start")
	if err := cmd.Start(); err != nil {
		return ProcessResult{}, err
	}
	stage(fmt.Sprintf("started pid=%d", cmd.Process.Pid))
	waited := false
	defer func() {
		if !waited {
			stage("cleanup kill/wait")
			killErr := cmd.Process.Kill()
			waitErr := cmd.Wait()
			stage(fmt.Sprintf("cleanup complete: kill=%v wait=%v", killErr, waitErr))
		}
	}()
	// This baseline precedes protocol startup, not the later cancellation.
	grokDiscoveryProcessSnapshot(r.logf, "before-kill-startup")
	decoder, encoder := json.NewDecoder(stdout), json.NewEncoder(stdin)
	requests := []any{
		map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}}},
		map[string]any{"jsonrpc": "2.0", "id": 2, "method": "session/new", "params": map[string]any{"cwd": r.nativeCwd, "mcpServers": []any{}, "_meta": map[string]any{"authMethodId": "xai.api_key"}}},
	}
	for i, request := range requests {
		stage(fmt.Sprintf("request %d write", i+1))
		if err := encoder.Encode(request); err != nil {
			return ProcessResult{}, err
		}
		for {
			var reply struct {
				ID     int             `json:"id"`
				Result json.RawMessage `json:"result"`
				Error  json.RawMessage `json:"error"`
			}
			stage(fmt.Sprintf("request %d decode", i+1))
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
	stage("close stdin")
	stdin.Close()
	stage("drain stdout")
	io.Copy(io.Discard, stdout)
	stage("wait")
	waited = true
	if err := cmd.Wait(); err != nil {
		return ProcessResult{}, fmt.Errorf("native initialization exit: %w", err)
	}
	stage("process complete; read debug log")
	log, err := os.ReadFile(filepath.Join(spec.DiagnosticSources[0].Root, spec.DiagnosticSources[0].Path))
	if err != nil {
		return ProcessResult{}, err
	}
	r.ownerWarning = bytes.Contains(log, []byte("git repo discovery failed unexpectedly")) && bytes.Contains(log, []byte("not owned by current user"))
	// Adapter completion is a fixture, not a model review result.
	return ProcessResult{Stdout: []byte(`{"stopReason":"end_turn","text":"offline initialization fixture"}`)}, nil
}

// This fixture runs only in the isolated offline native container. Do not print
// environments or protocol payloads, which could contain credentials.
func grokDiscoveryProcessSnapshot(logf func(string, ...any), label string) {
	stamp := time.Now().UTC().Format(time.RFC3339Nano)
	entries, err := os.ReadDir("/proc")
	if err != nil {
		logf("Grok init process snapshot: time=%s snapshot=%s error=%v", stamp, label, err)
		return
	}
	for _, entry := range entries {
		if _, err := strconv.Atoi(entry.Name()); err != nil {
			continue
		}
		root := filepath.Join("/proc", entry.Name())
		stat, err := os.ReadFile(filepath.Join(root, "stat"))
		if err != nil {
			continue
		}
		// comm is parenthesized and may itself contain spaces or parentheses.
		text := string(stat)
		open, close := strings.IndexByte(text, '('), strings.LastIndexByte(text, ')')
		if open < 0 || close <= open {
			logf("Grok init process snapshot: time=%s snapshot=%s pid=%s invalid stat", stamp, label, entry.Name())
			continue
		}
		fields := strings.Fields(text[close+1:])
		if len(fields) < 2 {
			logf("Grok init process snapshot: time=%s snapshot=%s pid=%s incomplete stat", stamp, label, entry.Name())
			continue
		}
		fds := make([]string, 0, 3)
		for _, fd := range []string{"0", "1", "2"} {
			target, err := os.Readlink(filepath.Join(root, "fd", fd))
			fds = append(fds, fmt.Sprintf("fd%s=%q error=%v", fd, target, err))
		}
		logf("Grok init process snapshot: time=%s snapshot=%s pid=%s ppid=%s state=%s comm=%q %s", stamp, label, entry.Name(), fields[1], fields[0], text[open+1:close], strings.Join(fds, " "))
	}
}
