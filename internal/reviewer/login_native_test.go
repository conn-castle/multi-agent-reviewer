package reviewer

import (
	"context"
	"encoding/base64"
	"encoding/json"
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
)

// Opt in inside the pinned Codex image with --network none. The real native
// device flow talks only to a loopback fake issuer, never an account or model.
func TestPinnedCodexDeviceLoginStorage(t *testing.T) {
	if os.Getenv("MAR_CODEX_NATIVE_TEST") != "1" {
		t.Skip("requires isolated pinned Codex image; see COMMANDS.md")
	}
	const binary = "/opt/providers/codex/codex"
	version, err := exec.Command(binary, "--version").Output()
	pin := strings.TrimPrefix(os.Getenv("MAR_NATIVE_VERSION"), "codex-")
	if pin == "" || pin == os.Getenv("MAR_NATIVE_VERSION") {
		t.Fatal("Codex image must declare MAR_NATIVE_VERSION=codex-<version>")
	}
	if err != nil || strings.TrimSpace(string(version)) != "codex-cli "+pin {
		t.Fatalf("unexpected pinned Codex version: %q %v", version, err)
	}
	for _, mode := range []string{"legacy-link", "first-login", "reconnect"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			for _, dir := range []string{filepath.Dir(root), root} {
				if err := os.Chmod(dir, 0711); err != nil {
					t.Fatal(err)
				}
			}
			var cred *syscall.Credential
			if os.Geteuid() == 0 {
				cred = &syscall.Credential{Uid: 65532, Gid: 65532}
			}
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
			if mode == "legacy-link" {
				// Recreate the exact original defect with a dangling shared link.
				if err := os.Symlink(filepath.Join(shared, "auth.json"), filepath.Join(auth, "auth.json")); err != nil {
					t.Fatal(err)
				}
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
					_ = json.NewEncoder(w).Encode(map[string]string{"id_token": jwt, "access_token": "synthetic-access", "refresh_token": "synthetic-refresh"})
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
			if mode == "legacy-link" {
				if _, err := os.Readlink(filepath.Join(auth, "auth.json")); err == nil {
					t.Fatal("native login unexpectedly preserved the old symlink")
				}
				if _, err := os.Stat(filepath.Join(shared, "auth.json")); !os.IsNotExist(err) {
					t.Fatal("legacy login unexpectedly saved durable credentials")
				}
				return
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
			nextHome, nextAuth, _, check, err := (Config{AuthSource: shared, Runtime: filepath.Join(root, "next"), Credential: cred}).InvocationRuntime(Codex)
			if err != nil {
				t.Fatal(err)
			}
			status := exec.CommandContext(ctx, binary, "login", "status")
			status.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + nextHome, "CODEX_HOME=" + nextAuth}
			status.SysProcAttr = &syscall.SysProcAttr{Credential: cred}
			if err := status.Run(); err != nil {
				t.Fatalf("independent native process could not read saved auth: %v", err)
			}
			if err := check(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
