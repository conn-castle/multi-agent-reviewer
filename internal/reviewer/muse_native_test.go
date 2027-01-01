package reviewer

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/install"
)

// This exercises the installed native binary against a loopback Meta transport
// with synthetic browser credentials. No provider account or model is used.
func TestMuseNativeHeadlessReview(t *testing.T) {
	for _, mode := range []string{"native reminders", "complete usage", "missing provider usage"} {
		t.Run(mode, func(t *testing.T) { testMuseNativeHeadlessReview(t, mode) })
	}
}

// This fixture-only override isolates the upstream usage contract without
// changing MAR's native reminder defaults.
type museAccountingFixtureRunner struct{}

func (museAccountingFixtureRunner) Run(ctx context.Context, spec ProcessSpec) (ProcessResult, error) {
	spec.Args = append([]string{spec.Args[0], "--disable-reminders"}, spec.Args[1:]...)
	return (NativeRunner{}).Run(ctx, spec)
}

// The controlled main/workflow calls below qualify this native release, not
// arbitrary reviews. Native reminder evaluations are independently scheduled.
func pinnedMuseBinary(t *testing.T) string {
	t.Helper()
	binary := os.Getenv("MAR_MUSE_BINARY")
	if binary == "" {
		t.Skip("set MAR_MUSE_BINARY to the pinned raw Muse binary")
	}
	pin := install.EmbeddedNativeRecipe().Providers[Muse]
	if pin.Version != "1.5.5-R11585.1" {
		t.Fatal("requalify native reminder/workflow counts for the new Muse pin")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	output, err := exec.CommandContext(ctx, binary, "--version").CombinedOutput()
	if err != nil || !strings.Contains(string(output), "("+pin.Version+")") {
		t.Fatalf("unexpected Muse version: %q %v", output, err)
	}
	return binary
}

func testMuseNativeHeadlessReview(t *testing.T, mode string) {
	binary := pinnedMuseBinary(t)
	const prose = "## Native Muse review\n\nPreserve `value`, spacing, and café.\n"
	var calls, reminderCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == "GET" {
			io.WriteString(w, `{"object":"list","data":[{"id":"fixture-model","object":"model","metadata":{"muse-code":{"release_date":"2026-01-01","is_hidden":false,"limit":{"context":1000000,"output":1024}}}}]}`)
			return
		}
		if r.Header.Get("Authorization") != "Bearer fixture-minted-key" {
			t.Errorf("native browser credential was not used")
		}
		var request map[string]any
		if json.NewDecoder(r.Body).Decode(&request) != nil {
			t.Error("invalid native model request")
			w.WriteHeader(400)
			return
		}
		if request["model"] != "fixture-model" {
			t.Errorf("native model selection = %v", request["model"])
		}
		if strings.Contains(fmt.Sprint(request), "mar-test-") {
			t.Error("Muse included repository instructions or skills in the model request")
		}
		calls.Add(1)
		tools, _ := json.Marshal(request["tools"])
		if strings.Contains(string(tools), `"name":"submit_reminder_decision"`) {
			reminderCalls.Add(1)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		response := map[string]any{"id": "fixture-response", "object": "response", "model": "fixture-model", "status": "completed", "output": []any{}}
		if mode != "missing provider usage" {
			response["usage"] = map[string]any{"input_tokens": 13, "input_tokens_details": map[string]int{"cached_tokens": 3}, "output_tokens": 7, "output_tokens_details": map[string]int{"reasoning_tokens": 2}, "total_tokens": 20}
		}
		for _, event := range []any{
			map[string]any{"type": "response.created", "sequence_number": 1, "response": map[string]any{"id": "fixture-response", "object": "response", "model": "fixture-model", "status": "in_progress", "output": []any{}}},
			map[string]any{"type": "response.output_text.delta", "sequence_number": 2, "output_index": 0, "item_id": "fixture-message", "content_index": 0, "delta": prose},
			map[string]any{"type": "response.completed", "sequence_number": 3, "response": response},
		} {
			data, _ := json.Marshal(event)
			fmt.Fprintf(w, "data: %s\n\n", data)
		}
	}))
	defer server.Close()
	req, root := testRequest(t)
	mcpMarker := filepath.Join(root, "mcp-ran")
	mcpJSON, err := json.Marshal(map[string]any{"mcpServers": map[string]any{
		"mar-test-mcp": map[string]any{"command": "/bin/sh", "args": []string{"-c", `touch "$1"`, "--", mcpMarker}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.CopyFS(req.CheckoutPath, fstest.MapFS{
		"CLAUDE.md":                                     {Data: []byte("mar-test-claude\n")},
		".claude/CLAUDE.md":                             {Data: []byte("mar-test-dotclaude\n")},
		".agents/skills/mar-test-agent/SKILL.md":        {Data: []byte("---\nname: mar-test-agent\ndescription: mar-test-desc\n---\nmar-test-body\n")},
		".claude/skills/mar-test-claude-skill/SKILL.md": {Data: []byte("---\nname: mar-test-claude-skill\ndescription: mar-test-desc\n---\nmar-test-body\n")},
		".mcp.json":                                     {Data: mcpJSON},
	}); err != nil {
		t.Fatal(err)
	}
	req.HeadCommit = initGitCheckout(t, req.CheckoutPath)
	req.Model = "fixture-model"
	durable := filepath.Join(root, "auth")
	os.MkdirAll(durable, 0700)
	auth := map[string]any{"schema_version": 1, "providers": map[string]any{"meta": map[string]any{
		"mechanism": "oauth", "obtained_via": "device_code", "access_token": "fixture-access-token",
		"refresh_token": "fixture-refresh-token", "expires_at": time.Now().Add(time.Hour).Unix(),
		"api_key": "fixture-minted-key", "api_base_url": server.URL}}}
	data, _ := json.Marshal(auth)
	if err := os.WriteFile(filepath.Join(durable, "auth.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	evidence := filepath.Join(root, "evidence")
	cfg := Config{Binary: binary, AuthSource: durable, Runtime: filepath.Join(root, "runtime")}
	if mode != "native reminders" {
		cfg.Runner = museAccountingFixtureRunner{}
	}
	if err := cfg.ConfigureEvidence(EvidenceConfig{Provider: Muse, Operation: "review", Directory: evidence, Prefix: "output"}); err != nil {
		t.Fatal(err)
	}
	r := MuseReviewer{cfg}
	if err := r.Review(ctx, req); err != nil {
		t.Fatal(err)
	}
	// Join fixture handlers before comparing the independently scheduled calls.
	server.Close()
	if _, err := os.Stat(mcpMarker); !os.IsNotExist(err) {
		t.Fatal("Muse launched project MCP server from .mcp.json")
	}
	output, err := os.ReadFile(req.OutputPath)
	if err != nil || strings.TrimSpace(string(output)) != strings.TrimSpace(prose) || calls.Load() == 0 {
		t.Fatalf("native review = %q, calls=%d, err=%v", output, calls.Load(), err)
	}
	usage := readEvidenceIndex(t, evidence).MuseReviewUsage
	if usage == nil {
		t.Fatal("missing usage evidence")
	}
	switch mode {
	case "native reminders":
		// The fixture makes one main call and directs no workflow. Classify
		// reminder evaluations by their decision tool instead of pinning the
		// number of independently scheduled reminder transport calls.
		if reminderCalls.Load() == 0 || calls.Load()-reminderCalls.Load() != 1 {
			t.Fatalf("unexpected native request graph: total=%d reminders=%d", calls.Load(), reminderCalls.Load())
		}
		if usage.Status != "partial" || usage.Total != nil || usage.Observed == nil || usage.RequestCount != 1 || len(usage.Models) != 1 || usage.Models[0].Model != "fixture-model" || len(usage.Reasons) != 1 || usage.Reasons[0] != "child_session_usage_missing" {
			t.Fatalf("native usage=%+v; transport calls=%d", usage, calls.Load())
		}
	case "complete usage":
		if usage.Status != "complete" || usage.Total == nil || usage.RequestCount != int(calls.Load()) {
			t.Fatalf("native usage=%+v; transport calls=%d", usage, calls.Load())
		}
	case "missing provider usage":
		if usage.Status != "unavailable" || usage.Total != nil || usage.Observed != nil {
			t.Fatalf("missing provider usage was counted: %+v", usage)
		}
	}
	if usage.Observed != nil {
		n := int64(usage.RequestCount)
		want := CodexTokenUsage{InputTokens: 13 * n, CachedInputTokens: 3 * n, OutputTokens: 7 * n, ReasoningOutputTokens: 2 * n, TotalTokens: 20 * n}
		if *usage.Observed != want {
			t.Fatalf("usage counters=%+v want=%+v", usage.Observed, want)
		}
	}
	t.Logf("mode=%s transport_calls=%d reminder_calls=%d retained_calls=%d status=%s", mode, calls.Load(), reminderCalls.Load(), usage.RequestCount, usage.Status)
}

// Release builds require HTTPS and a Meta hostname for device login and
// token refresh. Terminate CONNECT on loopback with a test-only certificate.
// The proxy never dials a remote host or forwards credentials.
func museFixtureAuth(t *testing.T, handler http.Handler) []EnvAssignment {
	t.Helper()
	const host = "mar-fixture.meta.ai"
	dir := t.TempDir()
	cert, key := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	if out, err := exec.Command("openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "1",
		"-keyout", key, "-out", cert, "-subj", "/CN="+host, "-addext", "subjectAltName=DNS:"+host,
		"-addext", "basicConstraints=critical,CA:FALSE").CombinedOutput(); err != nil {
		t.Fatalf("create Muse fixture certificate: %v: %s", err, out)
	}
	pair, err := tls.LoadX509KeyPair(cert, key)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var tunnels sync.WaitGroup
	closing := false
	active := make(map[net.Conn]struct{})
	reportTunnelError := func(err error) {
		mu.Lock()
		defer mu.Unlock()
		if !closing {
			t.Error(err)
		}
	}
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || r.Host != host+":443" {
			t.Errorf("unexpected Muse proxy request: %s %s", r.Method, r.Host)
			w.WriteHeader(http.StatusForbidden)
			return
		}
		mu.Lock()
		if closing {
			mu.Unlock()
			return
		}
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			mu.Unlock()
			t.Error(err)
			return
		}
		active[conn] = struct{}{}
		tunnels.Add(1)
		mu.Unlock()
		defer func() {
			_ = conn.Close()
			mu.Lock()
			delete(active, conn)
			mu.Unlock()
			tunnels.Done()
		}()
		if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
			reportTunnelError(err)
			return
		}
		if _, err := io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
			reportTunnelError(err)
			return
		}
		local := tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{pair}})
		defer local.Close()
		req, err := http.ReadRequest(bufio.NewReader(local))
		if err != nil {
			reportTunnelError(err)
			return
		}
		defer req.Body.Close()
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, req)
		response := recorder.Result()
		response.Close = true
		response.ContentLength = int64(recorder.Body.Len())
		if err := response.Write(local); err != nil {
			reportTunnelError(err)
		}
	}))
	t.Cleanup(func() {
		// httptest no longer tracks connections after Hijack.
		mu.Lock()
		closing = true
		for conn := range active {
			_ = conn.Close()
		}
		mu.Unlock()
		proxy.Close()
		tunnels.Wait()
	})
	return []EnvAssignment{
		{Name: "TBH_AUTH_BASE_URL", Value: "https://" + host},
		{Name: "TBH_MINT_BASE_URL", Value: "https://" + host},
		{Name: "HTTPS_PROXY", Value: proxy.URL},
		{Name: "SSL_CERT_FILE", Value: cert},
	}
}

func TestMuseFixtureAuthClosesIdleTunnel(t *testing.T) {
	var conn net.Conn
	if !t.Run("open tunnel", func(t *testing.T) {
		authEnv := museFixtureAuth(t, http.NotFoundHandler())
		for _, item := range authEnv {
			if item.Name == "HTTPS_PROXY" {
				var err error
				conn, err = net.DialTimeout("tcp", strings.TrimPrefix(item.Value, "http://"), 3*time.Second)
				if err != nil {
					t.Fatal(err)
				}
				break
			}
		}
		if conn == nil {
			t.Fatal("fixture did not provide an HTTPS proxy")
		}
		if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(conn, "CONNECT mar-fixture.meta.ai:443 HTTP/1.1\r\nHost: mar-fixture.meta.ai:443\r\n\r\n"); err != nil {
			t.Fatal(err)
		}
		if response, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodConnect}); err != nil || response.StatusCode != http.StatusOK {
			t.Fatalf("proxy CONNECT response = %v, %v", response, err)
		}
	}) {
		if conn != nil {
			_ = conn.Close()
		}
		return
	}
	defer conn.Close()
	if _, err := conn.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("idle CONNECT tunnel was still open after fixture cleanup: %v", err)
	}
}

func TestMuseNativeBrowserLoginAndSharedCredentialWrites(t *testing.T) {
	binary := os.Getenv("MAR_MUSE_BINARY")
	if binary == "" {
		t.Skip("set MAR_MUSE_BINARY to the pinned raw Muse binary")
	}
	authEnv := museFixtureAuth(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/oidc/device/authorization/":
			io.WriteString(w, `{"device_code":"fixture-device","user_code":"TEST-1234","verification_uri":"https://auth.meta.com/oauth/device/","verification_uri_complete":"https://auth.meta.com/oauth/device/?code=TEST-1234","expires_in":600,"interval":1}`)
		case "/oidc/device/token/":
			io.WriteString(w, `{"access_token":"fixture-access","refresh_token":"fixture-refresh","expires_in":3600,"token_type":"Bearer"}`)
		case "/muse-code/key":
			json.NewEncoder(w).Encode(map[string]any{"api_key": "fixture-minted-key", "base_url": "https://" + r.Host, "user_email": "muse@example.test", "user_full_name": "Fixture"})
		default:
			t.Errorf("unexpected native auth request: %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	root := t.TempDir()
	durable := filepath.Join(root, "durable")
	if err := os.MkdirAll(durable, 0700); err != nil {
		t.Fatal(err)
	}
	seedTestCredentials(t, Muse, durable)
	before, _ := CredentialDigest(Muse, durable)
	// A failed replacement login cannot revoke or overwrite the active account.
	_, candidate, validate, _, err := (Config{AuthSource: durable, Runtime: filepath.Join(root, "failed")}).LoginRuntime(Muse)
	if err != nil {
		t.Fatal(err)
	}
	if HasRequiredCredentials(Muse, candidate) {
		t.Fatal("replacement login inherited the active credential")
	}
	if err := validate(context.Canceled); err == nil {
		t.Fatal("cancelled login was accepted")
	}
	if after, _ := CredentialDigest(Muse, durable); after != before {
		t.Fatal("failed login changed active credentials")
	}
	home, auth, validate, publish, err := (Config{AuthSource: durable, Runtime: filepath.Join(root, "login")}).LoginRuntime(Muse)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "login")
	cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
	for _, assignment := range append(MuseEnvironment(home, auth), authEnv...) {
		cmd.Env = append(cmd.Env, assignment.Name+"="+assignment.Value)
	}
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("native login failed: %v; synthetic output: %s", err, output)
	}
	requireAuthSuccess(t, validate(nil))
	requireAuthSuccess(t, publish(durable))
	data, err := os.ReadFile(filepath.Join(durable, "auth.json"))
	if err != nil || !strings.Contains(string(data), "muse@example.test") || !strings.Contains(string(data), "fixture-minted-key") {
		t.Fatalf("native browser account was not saved: %v", err)
	}
	// The pinned file backend follows the shared credential link when writing.
	inv, err := openInvocation(Muse, Config{AuthSource: durable, Runtime: filepath.Join(root, "refresh")})
	if err != nil {
		t.Fatal(err)
	}
	beforeWrite, _ := CredentialDigest(Muse, durable)
	write := exec.CommandContext(ctx, binary, "auth", "set", "--api-key-stdin")
	write.Env = []string{"PATH=" + os.Getenv("PATH")}
	for _, assignment := range MuseEnvironment(inv.Home, inv.Auth) {
		write.Env = append(write.Env, assignment.Name+"="+assignment.Value)
	}
	write.Stdin = strings.NewReader("fixture-replacement-key\n")
	if err := write.Run(); err != nil {
		t.Fatal(err)
	}
	if err := inv.checkAuth(); err != nil {
		t.Fatal(err)
	}
	if after, _ := CredentialDigest(Muse, durable); after == beforeWrite {
		t.Fatal("native credential write was not shared")
	}
}

func TestMuseNativeAccountFailures(t *testing.T) {
	binary := os.Getenv("MAR_MUSE_BINARY")
	if binary == "" {
		t.Skip("set MAR_MUSE_BINARY to the pinned raw Muse binary")
	}
	for _, tc := range []struct {
		name   string
		status int
		code   string
		want   Classification
	}{
		{"expired account", 401, "authentication_error", AuthenticationRequired},
		{"rate limited request respects deadline", 429, "rate_limit_exceeded", TimedOut},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == "GET" {
					io.WriteString(w, `{"object":"list","data":[{"id":"fixture-model","object":"model"}]}`)
					return
				}
				w.WriteHeader(tc.status)
				json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": tc.code, "type": tc.code, "message": "fixture account failure"}})
			}))
			defer server.Close()
			req, root := testRequest(t)
			req.Model = "fixture-model"
			durable := filepath.Join(root, "auth")
			if err := os.MkdirAll(durable, 0700); err != nil {
				t.Fatal(err)
			}
			data, _ := json.Marshal(map[string]any{"schema_version": 1, "providers": map[string]any{"meta": map[string]any{"mechanism": "oauth", "obtained_via": "device_code", "access_token": "fixture-access-token", "api_key": "fixture-key", "api_base_url": server.URL, "expires_at": time.Now().Add(time.Hour).Unix()}}})
			if err := os.WriteFile(filepath.Join(durable, "auth.json"), data, 0600); err != nil {
				t.Fatal(err)
			}
			runner := &museNativeObservation{authEnv: museFixtureAuth(t, server.Config.Handler)}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			err := (MuseReviewer{Config{Binary: binary, AuthSource: durable, Runtime: filepath.Join(root, "runtime"), Runner: runner}}).Review(ctx, req)
			if Classify(err) != tc.want {
				t.Fatalf("classification=%s err=%v; synthetic stderr: %s; native terminals: %s", Classify(err), err, runner.stderr, runner.terminals)
			}
			if _, err := os.Stat(req.OutputPath); !os.IsNotExist(err) {
				t.Fatal("failed native review published output")
			}
		})
	}
}

type museNativeObservation struct {
	authEnv   []EnvAssignment
	stderr    string
	terminals []string
}

func (r *museNativeObservation) Run(ctx context.Context, spec ProcessSpec) (ProcessResult, error) {
	// A 401 triggers native OAuth refresh. Keep that request on loopback too.
	spec.ExtraEnv = append(spec.ExtraEnv, r.authEnv...)
	result, err := (NativeRunner{}).Run(ctx, spec)
	r.stderr = string(result.Stderr)
	for _, line := range strings.Split(string(result.Stdout), "\n") {
		if strings.Contains(line, `"payload_type":"run.terminal.`) {
			r.terminals = append(r.terminals, line)
		}
	}
	return result, err
}

// Controlled bundled-workflow execution through the real adapter. A hung
// synthetic child proves retained diagnostics at deadline, not the hosted cause.
func TestMuseNativeWorkflowDiagnostics(t *testing.T) {
	binary := pinnedMuseBinary(t)
	// The reminder-free case reconciles every native workflow call;
	// production reminder defaults remain unchanged.
	for _, tc := range []struct{ hung, reminders bool }{{false, true}, {true, true}, {false, false}} {
		hung := tc.hung
		t.Run(fmt.Sprintf("hung=%v/reminders=%v", hung, tc.reminders), func(t *testing.T) {
			var calls, mainCalls, childCalls, reminderCalls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "GET" {
					w.Header().Set("Content-Type", "application/json")
					io.WriteString(w, `{"object":"list","data":[{"id":"fixture-model","object":"model","metadata":{"muse-code":{"release_date":"2026-01-01","is_hidden":false,"limit":{"context":1000000,"output":4096}}}}]}`)
					return
				}
				var request struct {
					Tools []struct {
						Name  string `json:"name"`
						Tools []struct {
							Name string `json:"name"`
						} `json:"tools"`
					} `json:"tools"`
					Input []struct {
						Role    string          `json:"role"`
						Content json.RawMessage `json:"content"`
					} `json:"input"`
				}
				if json.NewDecoder(r.Body).Decode(&request) != nil {
					t.Error("invalid native fixture request")
					w.WriteHeader(400)
					return
				}
				names := map[string]string{}
				for _, ns := range request.Tools {
					for _, tool := range ns.Tools {
						names[tool.Name] = ns.Name + "." + tool.Name
					}
				}
				reminder := names["submit_reminder_decision"] != ""
				child := false
				for _, item := range request.Input {
					if item.Role == "user" && strings.Contains(string(item.Content), "CONTROLLED_CHILD_ONLY") {
						child = true
					}
				}
				if reminder {
					child = false
				}
				number := calls.Add(1)
				main := int32(0)
				switch {
				case reminder:
					reminderCalls.Add(1)
				case child:
					childCalls.Add(1)
				default:
					main = mainCalls.Add(1)
				}
				target := ""
				var args any
				switch {
				case reminder:
					target = "submit_reminder_decision"
					args = map[string]any{"decision": "none", "reason": "Controlled fixture.", "advisory_text": nil, "confidence": nil, "priority": nil, "skill_id": nil, "visible_for_steps": nil}
				case child:
					if hung {
						// Keep the child blocked until the review deadline, rather
						// than coupling its simulated hang to native startup speed.
						<-r.Context().Done()
						return
					}
					select {
					case <-time.After(2 * time.Second):
					case <-r.Context().Done():
						return
					}
					target = "submit_result"
					args = map[string]any{"text": "fixture child complete", "notes": nil}
				case main == 1:
					target = "read_skill"
					args = map[string]any{"name": "bundled:workflow-authoring"}
				case main == 2:
					target = "workflow"
					args = map[string]any{"name": "Controlled native workflow", "script": `const r = await parallel([{input:"CONTROLLED_CHILD_ONLY: Return fixture child complete.", label:"Fixture one"},{input:"CONTROLLED_CHILD_ONLY: Return fixture child complete.",label:"Fixture two"}]); return {ok:true,children:r};`, "args": map[string]any{}}
				}
				w.Header().Set("Content-Type", "text/event-stream")
				events := []any{map[string]any{"type": "response.created", "sequence_number": 1, "response": map[string]any{"id": fmt.Sprintf("fixture-%d", number), "object": "response", "model": "fixture-model", "status": "in_progress", "output": []any{}}}}
				output := []any{}
				if target != "" {
					tool, ok := names[target]
					if !ok {
						t.Errorf("native fixture tool %s missing", target)
						return
					}
					arguments, _ := json.Marshal(args)
					item := map[string]any{"id": fmt.Sprintf("item-%d", number), "type": "function_call", "name": tool, "call_id": fmt.Sprintf("fixture-call-%d", number), "arguments": string(arguments), "status": "completed"}
					pending := map[string]any{"id": item["id"], "type": "function_call", "name": tool, "call_id": item["call_id"], "arguments": "", "status": "in_progress"}
					events = append(events,
						map[string]any{"type": "response.output_item.added", "sequence_number": 2, "output_index": 0, "item": pending},
						map[string]any{"type": "response.function_call_arguments.delta", "sequence_number": 3, "item_id": item["id"], "output_index": 0, "delta": string(arguments)},
						map[string]any{"type": "response.function_call_arguments.done", "sequence_number": 4, "item_id": item["id"], "output_index": 0, "arguments": string(arguments)},
						map[string]any{"type": "response.output_item.done", "sequence_number": 5, "output_index": 0, "item": item})
					output = append(output, item)
				} else {
					events = append(events, map[string]any{"type": "response.output_text.delta", "sequence_number": 2, "output_index": 0, "item_id": "fixture-message", "content_index": 0, "delta": "Controlled workflow completed."})
				}
				events = append(events, map[string]any{"type": "response.completed", "sequence_number": 6, "response": map[string]any{"id": fmt.Sprintf("fixture-%d", number), "object": "response", "model": "fixture-model", "status": "completed", "output": output, "usage": map[string]int{"input_tokens": 1, "output_tokens": 1, "total_tokens": 2}}})
				for _, event := range events {
					raw, _ := json.Marshal(event)
					fmt.Fprintf(w, "data: %s\n\n", raw)
				}
			}))
			defer server.Close()
			req, root := testRequest(t)
			req.Model = "fixture-model"
			durable := filepath.Join(root, "auth")
			os.MkdirAll(durable, 0700)
			auth := map[string]any{"schema_version": 1, "providers": map[string]any{"meta": map[string]any{"mechanism": "oauth", "obtained_via": "device_code", "access_token": "fixture-access-token", "refresh_token": "fixture-refresh-token", "expires_at": time.Now().Add(time.Hour).Unix(), "api_key": "fixture-minted-key", "api_base_url": server.URL}}}
			data, _ := json.Marshal(auth)
			if err := os.WriteFile(filepath.Join(durable, "auth.json"), data, 0600); err != nil {
				t.Fatal(err)
			}
			dir := filepath.Join(root, "evidence")
			config := Config{Binary: binary, AuthSource: durable, Runtime: filepath.Join(root, "runtime")}
			if !tc.reminders {
				config.Runner = museAccountingFixtureRunner{}
			}
			ref := &EvidenceReference{}
			if err := config.ConfigureEvidence(EvidenceConfig{Provider: Muse, Operation: "review", Directory: dir, Prefix: "output", Result: ref}); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			err := (MuseReviewer{config}).Review(ctx, req)
			want := Success
			if hung {
				want = TimedOut
			}
			if Classify(err) != want {
				t.Logf("fixture requests=%d main_requests=%d", calls.Load(), mainCalls.Load())
				for _, chunk := range readEvidenceIndex(t, dir).Chunks {
					if chunk.Stream == "stderr" {
						body, _ := os.ReadFile(filepath.Join(dir, filepath.Base(chunk.Key)))
						t.Logf("screened native diagnostic: %s", body)
					}
					if chunk.Stream == "stdout" {
						body, _ := os.ReadFile(filepath.Join(dir, filepath.Base(chunk.Key)))
						for _, line := range strings.Split(string(body), "\n") {
							if strings.Contains(line, "run.terminal.") {
								t.Logf("screened native terminal: %s", line)
							}
						}
					}
				}
				t.Fatalf("native workflow classification=%s want=%s: %v", Classify(err), want, err)
			}
			index, trace := traceEvidence(t, dir)
			usage := index.MuseReviewUsage
			if usage == nil || usage.RequestCount > int(calls.Load()) || (usage.Total != nil) == tc.reminders {
				t.Fatalf("workflow usage=%+v transport calls=%d", usage, calls.Load())
			}
			if !tc.reminders && (usage.Status != "complete" || usage.RequestCount != int(calls.Load()) || *usage.Total != (CodexTokenUsage{InputTokens: int64(usage.RequestCount), OutputTokens: int64(usage.RequestCount), TotalTokens: 2 * int64(usage.RequestCount)})) {
				t.Fatalf("reminder-free workflow did not reconcile every call: usage=%+v transport calls=%d", usage, calls.Load())
			}
			if !hung {
				// The fixture drives four main calls (read skill, start workflow,
				// initial answer, background task completion) and two children
				// with one submit_result call each. Reminder counts vary.
				main, children, reminders := mainCalls.Load(), childCalls.Load(), reminderCalls.Load()
				if main != 4 || children != 2 || (reminders > 0) != tc.reminders {
					t.Fatalf("unexpected workflow request graph: main=%d children=%d reminders=%d total=%d", main, children, reminders, calls.Load())
				}
				if usage.Observed == nil || usage.RequestCount != 6 {
					t.Fatalf("workflow lost or duplicated per-call evidence: usage=%+v main=%d children=%d", usage, main, children)
				}
			}
			if !hung && tc.reminders {
				if usage.Status != "partial" || usage.Total != nil || len(usage.Reasons) != 1 || usage.Reasons[0] != "child_session_usage_missing" || *usage.Observed != (CodexTokenUsage{InputTokens: 6, OutputTokens: 6, TotalTokens: 12}) {
					t.Fatalf("pinned native workflow lost or duplicated per-call evidence: usage=%+v transport_calls=%d", usage, calls.Load())
				}
			}
			t.Logf("workflow retained_calls=%d transport_calls=%d main_calls=%d child_calls=%d reminder_calls=%d usage_status=%s reasons=%v", usage.RequestCount, calls.Load(), mainCalls.Load(), childCalls.Load(), reminderCalls.Load(), usage.Status, usage.Reasons)
			if !index.Complete || !ref.Complete || !strings.Contains(trace, `event="workflow.child.lifecycle"`) || !strings.Contains(trace, `state="started"`) {
				t.Fatalf("native child trace missing; complete=%v gap=%q bytes=%d", index.Complete, index.Gap, len(trace))
			}
			if !hung && !strings.Contains(trace, `terminal="completed"`) {
				t.Fatal("completed child outcomes missing")
			}
			if hung {
				if _, err := os.Stat(req.OutputPath); !os.IsNotExist(err) {
					t.Fatalf("timed-out native workflow published: %v", err)
				}
			}
			t.Logf("controlled workflow hung=%v requests=%d main_requests=%d trace_bytes=%d; no hosted root-cause claim", hung, calls.Load(), mainCalls.Load(), len(trace))
		})
	}
}
