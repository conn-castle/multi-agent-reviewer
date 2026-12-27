package cloudstage

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// disconnectSSM is the SSM endpoint the disconnect task talks to: it records
// deleted and written parameter names and can reject either operation.
type disconnectSSM struct {
	mu                  sync.Mutex
	deleted, written    []string
	writtenValues       []string
	deleteCode, putCode string
}

func (s *disconnectSSM) serve(t *testing.T) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Name, Value string }
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &in)
		s.mu.Lock()
		defer s.mu.Unlock()
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		reject := func(code string) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"__type":"` + code + `","message":"synthetic"}`))
		}
		switch r.Header.Get("X-Amz-Target") {
		case "AmazonSSM.DeleteParameter":
			if s.deleteCode != "" {
				reject(s.deleteCode)
				return
			}
			s.deleted = append(s.deleted, in.Name)
			_, _ = w.Write([]byte(`{}`))
		case "AmazonSSM.PutParameter":
			if s.putCode != "" {
				reject(s.putCode)
				return
			}
			s.written, s.writtenValues = append(s.written, in.Name), append(s.writtenValues, in.Value)
			_, _ = w.Write([]byte(`{"Version":1}`))
		default:
			t.Errorf("unexpected SSM operation %s", r.Header.Get("X-Amz-Target"))
			reject("ValidationException")
		}
	}))
	t.Cleanup(server.Close)
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_ACCESS_KEY_ID", "synthetic-test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "synthetic-test")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("AWS_ENDPOINT_URL_SSM", server.URL)
}

func disconnectRequest(provider string) []byte {
	prefix := AuthHandoffPrefix + "/ui-" + provider + "/aaaaaaaaaaaaaaaa"
	request := map[string]string{"operation": "disconnect", "provider": provider, "attempt_id": "aaaaaaaaaaaaaaaa", "handoff_id": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "checkpoint_parameter": prefix + "/checkpoint", "result_parameter": prefix + "/result"}
	if provider == reviewer.Claude || provider == reviewer.Antigravity {
		request["response_parameter"] = prefix + "/response"
	}
	raw, _ := json.Marshal(request)
	return raw
}

// Claude's credential is its SSM setup token, so its removal and receipt run
// without the EFS store.
func TestClaudeDisconnectDeletesSetupTokenBeforePublishingTheReceipt(t *testing.T) {
	for _, tc := range []struct {
		name, deleteCode, putCode string
		recorded                  bool
	}{
		{name: "removed", recorded: true},
		{name: "already absent", deleteCode: "ParameterNotFound", recorded: true},
		{name: "removal denied", deleteCode: "AccessDeniedException"},
		{name: "receipt not saved", putCode: "AccessDeniedException"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ssm := &disconnectSSM{deleteCode: tc.deleteCode, putCode: tc.putCode}
			ssm.serve(t)
			out, err := Authenticate(context.Background(), disconnectRequest(reviewer.Claude), Host{})
			if tc.recorded != (err == nil && out.Status == StatusRecorded) {
				t.Fatalf("outcome %+v err=%v", out, err)
			}
			if tc.deleteCode == "AccessDeniedException" && len(ssm.written) != 0 {
				t.Fatal("a disconnected receipt was published although removal failed")
			}
			if tc.recorded {
				if tc.deleteCode == "" && (len(ssm.deleted) != 1 || ssm.deleted[0] != claudeSetupParameter) {
					t.Fatalf("setup token not deleted: %v", ssm.deleted)
				}
				if len(ssm.writtenValues) != 1 || !strings.Contains(ssm.writtenValues[0], `"disconnected"`) || !strings.HasSuffix(ssm.written[0], "/result") {
					t.Fatalf("disconnected receipt: %v %v", ssm.written, ssm.writtenValues)
				}
			}
		})
	}
}

// An unrecognized operation is neither a sign-in nor a removal.
func TestAuthenticateRejectsAnUnknownOperationBeforeTouchingCredentials(t *testing.T) {
	ssm := &disconnectSSM{}
	ssm.serve(t)
	var request map[string]string
	_ = json.Unmarshal(disconnectRequest(reviewer.Claude), &request)
	request["operation"] = "remove"
	raw, _ := json.Marshal(request)
	out, err := Authenticate(context.Background(), raw, Host{})
	if reviewer.Classify(err) != reviewer.InvalidRequest || out.Message != "authentication operation is invalid" {
		t.Fatalf("unknown operation: %+v %v", out, err)
	}
	if len(ssm.deleted) != 0 || len(ssm.written) != 0 {
		t.Fatalf("unknown operation changed credentials: %v %v", ssm.deleted, ssm.written)
	}
}

// Without an isolated, host-owned store the task removes nothing and publishes
// no receipt, so the dashboard keeps offering a retry.
func TestDisconnectRefusesAnUnisolatedCredentialStore(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("a root-owned temporary directory satisfies the isolation check")
	}
	ssm := &disconnectSSM{}
	ssm.serve(t)
	mount := filepath.Join(t.TempDir(), "credentials")
	if err := os.Mkdir(mount, 0o700); err != nil {
		t.Fatal(err)
	}
	credential := filepath.Join(mount, "auth.json")
	if err := os.WriteFile(credential, []byte(`{"tokens":"saved"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	prev := durableAuthMount
	durableAuthMount = mount
	t.Cleanup(func() { durableAuthMount = prev })
	out, err := Authenticate(context.Background(), disconnectRequest(reviewer.Codex), Host{})
	if err == nil || out.Status == StatusRecorded || !strings.Contains(reviewer.FailureMessage(err), "could not confirm that the saved sign-in was removed") {
		t.Fatalf("unisolated store: %+v %v", out, err)
	}
	if _, statErr := os.Stat(credential); statErr != nil || len(ssm.written) != 0 {
		t.Fatalf("unisolated store was modified or confirmed: %v %v", statErr, ssm.written)
	}
}

// Run explicitly inside the trusted image as root, like the login handoff test.
func TestDisconnectRemovesCredentialsUnderTheStoreLock(t *testing.T) {
	if os.Geteuid() != 0 || os.Getenv("MAR_CONTAINER_AUTH_TEST") != "1" {
		t.Skip("requires the isolated root container authentication test")
	}
	parent := t.TempDir()
	if err := os.Chmod(parent, 0o711); err != nil {
		t.Fatal(err)
	}
	mount := filepath.Join(parent, "credentials")
	if err := os.Mkdir(mount, 0o700); err != nil {
		t.Fatal(err)
	}
	prev := durableAuthMount
	durableAuthMount = mount
	t.Cleanup(func() { durableAuthMount = prev })
	write := func() string {
		current, err := reviewer.ResolveCredentials(mount)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(current, "auth.json")
		if err := os.WriteFile(path, []byte(`{"tokens":"saved"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	t.Run("lock held", func(t *testing.T) {
		ssm := &disconnectSSM{}
		ssm.serve(t)
		credential := write()
		lock, err := os.OpenFile(filepath.Join(mount, ".mar-lock"), os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Close()
		if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		out, err := Authenticate(ctx, disconnectRequest(reviewer.Codex), Host{})
		_ = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
		if err == nil || out.Status == StatusRecorded || len(ssm.written) != 0 {
			t.Fatalf("disconnect proceeded without the lock: %+v %v", out, err)
		}
		if _, err := os.Stat(credential); err != nil {
			t.Fatal("credentials changed without the lock")
		}
	})
	t.Run("receipt not saved", func(t *testing.T) {
		ssm := &disconnectSSM{putCode: "AccessDeniedException"}
		ssm.serve(t)
		write()
		out, err := Authenticate(context.Background(), disconnectRequest(reviewer.Codex), Host{})
		if err == nil || out.Status == StatusRecorded {
			t.Fatalf("unconfirmed removal reported success: %+v", out)
		}
	})
	t.Run("removed", func(t *testing.T) {
		ssm := &disconnectSSM{}
		ssm.serve(t)
		credential := write()
		out, err := Authenticate(context.Background(), disconnectRequest(reviewer.Codex), Host{})
		if err != nil || out.Status != StatusRecorded {
			t.Fatalf("disconnect: %+v %v", out, err)
		}
		current, err := reviewer.ResolveCredentials(mount)
		if err != nil || reviewer.HasRequiredCredentials(reviewer.Codex, current) {
			t.Fatalf("credentials still active: %v", err)
		}
		if _, err := os.Stat(credential); !os.IsNotExist(err) {
			t.Fatalf("retired credential remains: %v", err)
		}
		if len(ssm.writtenValues) != 1 || !strings.Contains(ssm.writtenValues[0], `"disconnected"`) {
			t.Fatalf("disconnected receipt: %v", ssm.writtenValues)
		}
	})
}
