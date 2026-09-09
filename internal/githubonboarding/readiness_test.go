package githubonboarding

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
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
		paginated                                  bool
	}{
		{name: "ready"}, {name: "suspended", suspended: true}, {name: "permissions", badPermissions: true}, {name: "no repositories", empty: true}, {name: "GitHub unavailable", rejected: true}, {name: "second page repository", paginated: true},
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
					repos := []map[string]any{}
					if total > 0 {
						repos = append(repos, map[string]any{"id": 42, "full_name": "acme/widget"})
					}
					if test.paginated {
						total = 101
						repos = nil
						start, end := 1, 100
						if r.URL.Query().Get("page") == "2" {
							start, end = 101, 101
						}
						for id := start; id <= end; id++ {
							repos = append(repos, map[string]any{"id": id, "full_name": fmt.Sprintf("acme/repo%d", id)})
						}
					}
					json.NewEncoder(w).Encode(map[string]any{"total_count": total, "repositories": repos})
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
			if test.paginated {
				if out.Total != 101 || len(out.Repositories) != 101 || out.Repositories[100].ID != 101 {
					t.Fatal("repository pagination lost identity", out)
				}
				return
			}
			if out.Total != 1 || out.Repositories[0].ID != 42 || out.Repositories[0].Name != "acme/widget" || out.SettingsURL != "https://github.com/organizations/acme/settings/installations/2" {
				t.Fatal("repository guidance incorrect")
			}
		})
	}
}

func TestCheckInstallationBoundsIncompleteRepositoryLists(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	private := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	serveApp := func(w http.ResponseWriter, r *http.Request, repos http.HandlerFunc) {
		switch r.URL.Path {
		case "/app/installations/2":
			json.NewEncoder(w).Encode(map[string]any{"id": 2, "app_id": 1, "account": map[string]any{"login": "acme", "type": "Organization"}, "repository_selection": "selected", "permissions": permissions(), "suspended_at": nil})
		case "/app/installations/2/access_tokens":
			w.WriteHeader(201)
			json.NewEncoder(w).Encode(map[string]string{"token": "synthetic-installation-token"})
		case "/installation/repositories":
			repos(w, r)
		default:
			t.Errorf("unexpected endpoint %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}
	t.Run("page cap", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			serveApp(w, r, func(w http.ResponseWriter, r *http.Request) {
				page := 1
				fmt.Sscanf(r.URL.Query().Get("page"), "%d", &page)
				json.NewEncoder(w).Encode(map[string]any{"total_count": 11, "repositories": []map[string]any{{"id": page, "full_name": fmt.Sprintf("acme/repo%d", page)}}})
			})
		}))
		defer server.Close()
		out, err := (Client{APIURL: server.URL, HTTP: server.Client()}).CheckInstallation(context.Background(), 1, 2, private)
		if err != nil || !out.Incomplete || out.Total != 11 || len(out.Repositories) != 10 || out.Repositories[9].ID != 10 {
			t.Fatalf("page cap: %+v err=%v", out, err)
		}
	})
	t.Run("deadline after first page", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			serveApp(w, r, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("page") == "2" {
					time.Sleep(time.Second)
				}
				json.NewEncoder(w).Encode(map[string]any{"total_count": 2, "repositories": []map[string]any{{"id": 42, "full_name": "acme/widget"}}})
			})
		}))
		defer server.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
		defer cancel()
		out, err := (Client{APIURL: server.URL, HTTP: server.Client()}).CheckInstallation(ctx, 1, 2, private)
		if err != nil || !out.Incomplete || len(out.Repositories) != 1 || out.Repositories[0].ID != 42 {
			t.Fatalf("deadline: %+v err=%v", out, err)
		}
	})
}
