package reviewer

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/install"
)

// Opt in inside the pinned Codex image with --network none. The real native
// device flow talks only to a loopback fake issuer, never an account or model.
func TestPinnedCodexDeviceLoginStorage(t *testing.T) {
	if os.Getenv("MAR_CODEX_NATIVE_TEST") != "1" {
		t.Skip("run in a built Codex image with MAR_CODEX_NATIVE_TEST=1")
	}
	pin := install.EmbeddedNativeRecipe().Providers[Codex]
	if os.Getuid() != 0 || os.Getenv("MAR_NATIVE_VERSION") != "codex-"+pin.Version {
		t.Fatal("requires pinned Codex image and trusted root parent")
	}
	interfaces, err := net.Interfaces()
	if err != nil {
		t.Fatal(err)
	}
	for _, iface := range interfaces {
		if iface.Flags&net.FlagLoopback == 0 {
			t.Fatal("native qualification requires --network none")
		}
	}
	const binary = "/opt/providers/codex/codex"
	verCtx, cancelVer := context.WithTimeout(context.Background(), 10*time.Second)
	version, err := exec.CommandContext(verCtx, binary, "--version").Output()
	cancelVer()
	if err != nil || strings.TrimSpace(string(version)) != "codex-cli "+pin.Version {
		t.Fatalf("unexpected pinned Codex version: %q %v", version, err)
	}
	for _, mode := range []string{"first-login", "reconnect"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			for dir := root; dir != "/tmp" && dir != "/"; dir = filepath.Dir(dir) {
				if err := os.Chmod(dir, 0711); err != nil {
					t.Fatal(err)
				}
			}
			cred := &syscall.Credential{Uid: NativeUID, Gid: NativeUID}
			shared := filepath.Join(root, "shared")
			if err := os.Mkdir(shared, 0700); err != nil {
				t.Fatal(err)
			}
			if err := applyCredential(shared, cred); err != nil {
				t.Fatal(err)
			}
			if mode == "reconnect" {
				writeLoginTestFile(t, filepath.Join(shared, "auth.json"), "existing-synthetic")
				if err := applyCredential(filepath.Join(shared, "auth.json"), cred); err != nil {
					t.Fatal(err)
				}
			}
			home, auth, complete, err := (Config{AuthSource: shared, Runtime: filepath.Join(root, "runtime"), Credential: cred}).LoginRuntime(Codex)
			if err != nil {
				t.Fatal(err)
			}
			var requests atomic.Int32
			issuer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/accounts/deviceauth/usercode":
					if _, err := os.Lstat(filepath.Join(auth, "auth.json")); !os.IsNotExist(err) {
						t.Error("native login did not clear its private credential path")
					}
					if mode == "reconnect" {
						assertLoginTestFile(t, filepath.Join(shared, "auth.json"), "existing-synthetic")
					}
					_ = json.NewEncoder(w).Encode(map[string]string{"device_auth_id": "synthetic-device", "user_code": "DEMO-1234", "interval": "0"})
				case "/api/accounts/deviceauth/token":
					_ = json.NewEncoder(w).Encode(map[string]string{"authorization_code": "synthetic-code", "code_challenge": "synthetic-challenge", "code_verifier": "synthetic-verifier"})
				case "/oauth/token":
					claims := `{"email":"synthetic@example.invalid","https://api.openai.com/auth":{"chatgpt_account_id":"synthetic-account","chatgpt_plan_type":"plus","chatgpt_user_id":"synthetic-user"}}`
					jwt := "eyJhbGciOiJub25lIn0." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".synthetic"
					// An expired access token forces the next native command to refresh.
					access := "eyJhbGciOiJub25lIn0." + base64.RawURLEncoding.EncodeToString([]byte(`{"exp":1577836800}`)) + ".synthetic"
					refresh := "synthetic-refresh"
					if requests.Load() > 3 {
						access, refresh = "synthetic-access", "rotated-refresh"
					}
					_ = json.NewEncoder(w).Encode(map[string]string{"id_token": jwt, "access_token": access, "refresh_token": refresh})
				default:
					t.Errorf("unexpected native auth endpoint: %s", r.URL.Path)
					http.Error(w, "unexpected endpoint", http.StatusNotFound)
				}
			}))
			defer issuer.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, binary, "login", "--device-auth", "--experimental_issuer", issuer.URL, "-c", `cli_auth_credentials_store="file"`)
			cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + home, "CODEX_HOME=" + auth, "CODEX_DISABLE_AUTO_UPDATE=1"}
			cmd.Dir = home
			cmd.SysProcAttr = &syscall.SysProcAttr{Credential: cred}
			output, runErr := cmd.CombinedOutput()
			if runErr != nil {
				t.Fatalf("synthetic native device login failed: %v %s", runErr, output)
			}
			if requests.Load() != 3 {
				t.Fatalf("device protocol not exercised: %d requests", requests.Load())
			}
			if err := complete(runErr); err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(filepath.Join(shared, "auth.json"))
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm() != 0600 {
				t.Fatal("published credential mode is not private")
			}
			if cred != nil && info.Sys().(*syscall.Stat_t).Uid != cred.Uid {
				t.Fatal("published credential is not owned by the native uid")
			}
			if entries, err := os.ReadDir(shared); err != nil || len(entries) != 1 || entries[0].Name() != "auth.json" {
				t.Fatal("native non-auth state was published")
			}
			nextHome, nextAuth, _, check, err := (Config{AuthSource: shared, Runtime: filepath.Join(root, "next"), Credential: cred}).IsolatedInvocationRuntime(Codex)
			if err != nil {
				t.Fatal(err)
			}
			status := exec.CommandContext(ctx, binary, "login", "status")
			status.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + nextHome, "CODEX_HOME=" + nextAuth}
			status.SysProcAttr = &syscall.SysProcAttr{Credential: cred}
			if err := status.Run(); err != nil {
				t.Fatalf("independent native process could not read saved auth: %v", err)
			}
			// Force a native refresh and check the shared file while Codex is running.
			saved := filepath.Join(shared, "auth.json")
			refresh := exec.CommandContext(ctx, binary, "exec", "--skip-git-repo-check", "-c", `cli_auth_credentials_store="file"`, "synthetic")
			refresh.Env = append(status.Env, "CODEX_REFRESH_TOKEN_URL_OVERRIDE="+issuer.URL+"/oauth/token")
			refresh.Dir, refresh.SysProcAttr = nextHome, status.SysProcAttr
			requireAuthSuccess(t, refresh.Start())
			var body []byte
			for ctx.Err() == nil && !strings.Contains(string(body), "rotated-refresh") {
				time.Sleep(50 * time.Millisecond)
				body, _ = os.ReadFile(saved)
			}
			_ = refresh.Process.Kill() // The offline model request cannot finish.
			_ = refresh.Wait()
			if ctx.Err() != nil {
				t.Fatalf("native refresh did not reach the shared credential after %d requests", requests.Load())
			}
			if err := check(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
