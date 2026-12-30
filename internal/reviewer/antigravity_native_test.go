package reviewer

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/install"
)

// Run inside the pinned image with networking disabled. This qualifies the
// production print invocation, credential projection and host deadline when
// native startup cannot reach its service, not a successful model response.
func TestAntigravityNativeOfflineDeadline(t *testing.T) {
	if os.Getenv("MAR_ANTIGRAVITY_NATIVE_TEST") != "1" {
		t.Skip("run in the pinned Antigravity image with networking disabled")
	}
	pin := install.EmbeddedNativeRecipe().Providers[Antigravity]
	if os.Getuid() != 0 || os.Getenv("MAR_NATIVE_VERSION") != "antigravity-"+pin.Version {
		t.Fatal("requires pinned Antigravity image and trusted root parent")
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
	binary := "/opt/providers/antigravity/agy"
	semanticVersion, _, _ := strings.Cut(pin.Version, "-")
	version, err := exec.Command(binary, "--version").CombinedOutput()
	if err != nil || strings.TrimSpace(string(version)) != semanticVersion {
		t.Fatalf("unexpected pinned binary version: %q %v", version, err)
	}
	for _, layout := range []string{"flat", "nested"} {
		t.Run(layout, func(t *testing.T) {
			req, root := testRequest(t)
			req.Model = "gemini-3.8-flash-high"
			req.Reasoning = "high"
			for dir := root; dir != "/tmp" && dir != "/"; dir = filepath.Dir(dir) {
				if err := os.Chmod(dir, 0755); err != nil {
					t.Fatal(err)
				}
			}
			auth := filepath.Join(root, "credentials")
			token := filepath.Join(auth, antigravityOAuthTokenName)
			if layout == "nested" {
				token = filepath.Join(auth, "antigravity-cli", antigravityOAuthTokenName)
			}
			if err := os.MkdirAll(filepath.Dir(token), 0755); err != nil {
				t.Fatal(err)
			}
			// Native print exits immediately unless the saved sign-in is unexpired.
			if err := os.WriteFile(token, []byte(`{"auth_method":"consumer","token":{"access_token":"synthetic-access","refresh_token":"synthetic-refresh","token_type":"Bearer","expiry":"2099-01-01T00:00:00Z"}}`), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chown(token, 65532, 65532); err != nil {
				t.Fatal(err)
			}
			before, err := CredentialDigest(Antigravity, auth)
			if err != nil {
				t.Fatal(err)
			}
			evidence := filepath.Join(root, "evidence")
			adapter := AntigravityReviewer{Config{Binary: binary, AuthSource: auth, Runtime: filepath.Join(root, "runtime"), Credential: &syscall.Credential{Uid: 65532, Gid: 65532}, Evidence: &EvidenceConfig{Directory: evidence, Prefix: "output", Provider: Antigravity, Operation: "review", Secrets: []string{"synthetic-access", "synthetic-refresh"}}}}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			err = adapter.Review(ctx, req)
			if Classify(err) != TimedOut || ctx.Err() != context.DeadlineExceeded {
				t.Fatalf("native startup did not preserve host deadline: %v", err)
			}
			if _, err := os.Stat(req.OutputPath); !os.IsNotExist(err) {
				t.Fatal("offline native startup published a successful review")
			}
			if after, err := CredentialDigest(Antigravity, auth); err != nil || after != before {
				t.Fatalf("native startup changed durable credential: %v", err)
			}
			index := readEvidenceIndex(t, evidence)
			if index.NativeStarted == nil || index.NativeFinished == nil || len(index.Invocations) != 1 || index.Outcome != string(TimedOut) || (index.ExitCode == 0 && index.Signal == "") {
				t.Fatalf("native termination evidence missing: %+v", index)
			}
			// Native may handle termination and exit nonzero rather than
			// retain a signal number; either must have a timed-out outcome.
			if index.NativeElapsedMS == nil || *index.NativeElapsedMS > 6000 {
				t.Fatal("native process exceeded bounded termination allowance")
			}
			for _, chunk := range index.Chunks {
				body, err := os.ReadFile(filepath.Join(evidence, filepath.Base(chunk.Key)))
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(string(body), "synthetic-access") || strings.Contains(string(body), "synthetic-refresh") || !SafeDiagnostic(body) {
					t.Fatal("native evidence leaked synthetic credentials or failed host screening")
				}
			}
			t.Logf("%s: native print startup as UID 65532, host deadline and termination retained without network/model calls", layout)
		})
	}
}
