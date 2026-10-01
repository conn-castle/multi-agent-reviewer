package reviewer

import (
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
	"sync/atomic"
	"testing"
	"time"
)

// This exercises the installed native binary against a loopback Meta transport
// with synthetic browser credentials. No provider account or model is used.
func TestMuseNativeHeadlessReview(t *testing.T) {
	binary := os.Getenv("MAR_MUSE_BINARY")
	if binary == "" {
		t.Skip("set MAR_MUSE_BINARY to the pinned raw Muse binary")
	}
	const prose = "## Native Muse review\n\nPreserve `value`, spacing, and café.\n"
	var calls atomic.Int32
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
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		for _, event := range []any{
			map[string]any{"type": "response.created", "sequence_number": 1, "response": map[string]any{"id": "fixture-response", "object": "response", "model": "fixture-model", "status": "in_progress", "output": []any{}}},
			map[string]any{"type": "response.output_text.delta", "sequence_number": 2, "output_index": 0, "item_id": "fixture-message", "content_index": 0, "delta": prose},
			map[string]any{"type": "response.completed", "sequence_number": 3, "response": map[string]any{"id": "fixture-response", "object": "response", "model": "fixture-model", "status": "completed", "output": []any{}, "usage": map[string]int{"input_tokens": 1, "output_tokens": 1, "total_tokens": 2}}},
		} {
			data, _ := json.Marshal(event)
			fmt.Fprintf(w, "data: %s\n\n", data)
		}
	}))
	defer server.Close()
	req, root := testRequest(t)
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
	r := MuseReviewer{Config{Binary: binary, AuthSource: durable, Runtime: filepath.Join(root, "runtime")}}
	if err := r.Review(ctx, req); err != nil {
		t.Fatal(err)
	}
	output, err := os.ReadFile(req.OutputPath)
	if err != nil || strings.TrimSpace(string(output)) != strings.TrimSpace(prose) || calls.Load() == 0 {
		t.Fatalf("native review = %q, calls=%d, err=%v", output, calls.Load(), err)
	}
}

func TestMuseNativeBrowserLoginAndSharedCredentialWrites(t *testing.T) {
	binary := os.Getenv("MAR_MUSE_BINARY")
	if binary == "" {
		t.Skip("set MAR_MUSE_BINARY to the pinned raw Muse binary")
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/oidc/device/authorization/":
			io.WriteString(w, `{"device_code":"fixture-device","user_code":"TEST-1234","verification_uri":"https://auth.meta.com/oauth/device/","verification_uri_complete":"https://auth.meta.com/oauth/device/?code=TEST-1234","expires_in":600,"interval":1}`)
		case "/oidc/device/token/":
			io.WriteString(w, `{"access_token":"fixture-access","refresh_token":"fixture-refresh","expires_in":3600,"token_type":"Bearer"}`)
		case "/muse-code/key":
			json.NewEncoder(w).Encode(map[string]any{"api_key": "fixture-minted-key", "base_url": "http://" + r.Host, "user_email": "muse@example.test", "user_full_name": "Fixture"})
		default:
			t.Errorf("unexpected native auth request: %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	root := t.TempDir()
	durable := filepath.Join(root, "durable")
	if err := os.MkdirAll(durable, 0700); err != nil {
		t.Fatal(err)
	}
	seedTestCredentials(t, Muse, durable)
	before, _ := CredentialDigest(Muse, durable)
	// A failed replacement login cannot revoke or overwrite the active account.
	_, candidate, complete, err := (Config{AuthSource: durable, Runtime: filepath.Join(root, "failed")}).LoginRuntime(Muse)
	if err != nil {
		t.Fatal(err)
	}
	if HasRequiredCredentials(Muse, candidate) {
		t.Fatal("replacement login inherited the active credential")
	}
	if err := complete(context.Canceled); err == nil {
		t.Fatal("cancelled login was accepted")
	}
	if after, _ := CredentialDigest(Muse, durable); after != before {
		t.Fatal("failed login changed active credentials")
	}
	home, auth, complete, err := (Config{AuthSource: durable, Runtime: filepath.Join(root, "login")}).LoginRuntime(Muse)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "login")
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "TBH_AUTH_BASE_URL=" + server.URL, "TBH_MINT_BASE_URL=" + server.URL}
	for _, assignment := range MuseEnvironment(home, auth) {
		cmd.Env = append(cmd.Env, assignment.Name+"="+assignment.Value)
	}
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("native login failed: %v; synthetic output: %s", err, output)
	}
	if err := complete(nil); err != nil {
		t.Fatal(err)
	}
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
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			runner := &museNativeObservation{authURL: server.URL}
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
	authURL   string
	stderr    string
	terminals []string
}

func (r *museNativeObservation) Run(ctx context.Context, spec ProcessSpec) (ProcessResult, error) {
	// A 401 triggers native OAuth refresh. Keep that request on loopback too.
	spec.ExtraEnv = append(spec.ExtraEnv, EnvAssignment{Name: "TBH_AUTH_BASE_URL", Value: r.authURL}, EnvAssignment{Name: "TBH_MINT_BASE_URL", Value: r.authURL})
	result, err := (NativeRunner{}).Run(ctx, spec)
	r.stderr = string(result.Stderr)
	for _, line := range strings.Split(string(result.Stdout), "\n") {
		if strings.Contains(line, `"payload_type":"run.terminal.`) {
			r.terminals = append(r.terminals, line)
		}
	}
	return result, err
}
