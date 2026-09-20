package githubcli

import (
	"context"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// Exercise actual gh response framing and exit behavior without GitHub access,
// provider credentials, or mocks of the subprocess boundary.
func TestRealGHReadRecoversGatewayFailure(t *testing.T) {
	if os.Getenv("MAR_SERVICE_QUALIFICATION") != "1" {
		t.Skip("service qualification test")
	}
	if _, err := exec.LookPath("gh"); err != nil {
		t.Fatal("qualification requires gh:", err)
	}
	var calls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/api/v3/repos/acme/widget/rulesets" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Github-Request-Id", "local-gateway-123")
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"message":"Service Unavailable"}`))
			return
		}
		_, _ = w.Write([]byte(`[{"id":7}]`))
	}))
	defer server.Close()
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSL_CERT_FILE", ca)
	t.Setenv("GH_HOST", strings.TrimPrefix(server.URL, "https://"))
	t.Setenv("GH_ENTERPRISE_TOKEN", "synthetic-local-test-token")
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("GH_CONFIG_DIR", t.TempDir())
	status, body, err := (Client{}).Slurp(context.Background(), "repos/acme/widget/rulesets")
	if err != nil || status != 200 || calls.Load() != 2 {
		t.Fatalf("status=%d calls=%d err=%v", status, calls.Load(), err)
	}
	items, err := FlattenSlurp(body)
	if err != nil || len(items) != 1 || string(items[0]) != `{"id":7}` {
		t.Fatalf("body=%s err=%v", body, err)
	}
}

func TestRealGHGraphQLReadRecoversGatewayFailure(t *testing.T) {
	if os.Getenv("MAR_SERVICE_QUALIFICATION") != "1" {
		t.Skip("service qualification test")
	}
	if _, err := exec.LookPath("gh"); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/api/graphql" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(400)
			return
		}
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), "viewer") {
			t.Error("query lost")
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Github-Request-Id", "graphql-local-123")
		if calls.Add(1) == 1 {
			w.WriteHeader(503)
			w.Write([]byte(`{"message":"unavailable"}`))
			return
		}
		w.Write([]byte(`{"data":{"viewer":{"login":"local-test"}}}`))
	}))
	defer server.Close()
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSL_CERT_FILE", ca)
	t.Setenv("GH_HOST", strings.TrimPrefix(server.URL, "https://"))
	t.Setenv("GH_ENTERPRISE_TOKEN", "synthetic-local-token")
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("GH_CONFIG_DIR", t.TempDir())
	body, err := (Client{}).GraphQLRead(context.Background(), []byte(`{"query":"query { viewer { login } }"}`))
	if err != nil || calls.Load() != 2 || !strings.Contains(string(body), "local-test") {
		t.Fatalf("calls=%d body=%s err=%v", calls.Load(), body, err)
	}
}
