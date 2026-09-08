package githubonboarding

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCurrentInstallationReadiness(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	private := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	for _, test := range []struct {
		name                                       string
		suspended, badPermissions, empty, rejected bool
	}{
		{name: "ready"}, {name: "suspended", suspended: true}, {name: "permissions", badPermissions: true}, {name: "no repositories", empty: true}, {name: "GitHub unavailable", rejected: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			minted := false
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if test.rejected {
					w.WriteHeader(503)
					return
				}
				switch r.URL.Path {
				case "/app/installations/2":
					p := permissions()
					if test.badPermissions {
						delete(p, "checks")
					}
					var suspended any
					if test.suspended {
						suspended = "2026-09-08T00:00:00Z"
					}
					json.NewEncoder(w).Encode(map[string]any{"id": 2, "app_id": 1, "account": map[string]any{"login": "acme", "type": "Organization"}, "repository_selection": "selected", "permissions": p, "suspended_at": suspended})
				case "/app/installations/2/access_tokens":
					var in map[string]any
					if json.NewDecoder(r.Body).Decode(&in) != nil {
						t.Error("invalid mint body")
					}
					p, ok := in["permissions"].(map[string]any)
					if !ok || len(p) != 1 || p["metadata"] != "read" {
						t.Error("repository listing minted excessive authority")
					}
					minted = true
					w.WriteHeader(201)
					json.NewEncoder(w).Encode(map[string]string{"token": "synthetic-installation-token"})
				case "/installation/repositories":
					if r.Header.Get("Authorization") != "Bearer synthetic-installation-token" {
						t.Error("wrong repository credential")
					}
					total := 1
					if test.empty {
						total = 0
					}
					json.NewEncoder(w).Encode(map[string]any{"total_count": total, "repositories": []map[string]string{{"full_name": "acme/widget"}}})
				default:
					t.Errorf("unexpected endpoint %s", r.URL.Path)
					w.WriteHeader(404)
				}
			}))
			defer server.Close()
			out, err := (Client{APIURL: server.URL, HTTP: server.Client()}).CheckInstallation(context.Background(), 1, 2, private)
			if test.suspended || test.badPermissions || test.rejected {
				if err == nil || minted {
					t.Fatal("invalid installation accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if test.empty {
				if out.Total != 0 {
					t.Fatal("empty installation accepted as populated")
				}
				return
			}
			if out.Total != 1 || out.Repositories[0].Name != "acme/widget" || out.SettingsURL != "https://github.com/organizations/acme/settings/installations/2" {
				t.Fatal("repository guidance incorrect")
			}
		})
	}
}
