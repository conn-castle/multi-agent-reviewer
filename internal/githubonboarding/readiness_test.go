package githubonboarding

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/management"
)

func TestCurrentInstallationReadiness(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	private := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	const orgSettings = "https://github.com/organizations/acme/settings/installations/2"
	for _, test := range []struct {
		name, settingsURL                      string
		lookupStatus                           int
		suspended, badPermissions, empty       bool
		personal, missingLogin, invalidAccount bool
		paginated, listError, mismatchedApp    bool
	}{
		{name: "organization", settingsURL: orgSettings},
		{name: "personal", settingsURL: "https://github.com/settings/installations/2", personal: true},
		{name: "invalid display account", settingsURL: orgSettings, invalidAccount: true},
		{name: "organization name unavailable", missingLogin: true},
		{name: "suspended", settingsURL: orgSettings, suspended: true},
		{name: "permissions", settingsURL: orgSettings, badPermissions: true},
		{name: "no repositories", settingsURL: orgSettings, empty: true},
		{name: "GitHub unavailable", lookupStatus: http.StatusServiceUnavailable},
		{name: "app deleted", lookupStatus: http.StatusUnauthorized},
		{name: "installation removed", lookupStatus: http.StatusNotFound},
		{name: "list unavailable", settingsURL: orgSettings, listError: true},
		{name: "wrong App", mismatchedApp: true},
		{name: "second page repository", settingsURL: orgSettings, paginated: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			minted := false
			accountType := "Organization"
			if test.personal {
				accountType = "User"
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if test.lookupStatus != 0 {
					w.WriteHeader(test.lookupStatus)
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
					accountID := 42
					if test.invalidAccount {
						accountID = 0
					}
					login, appID := "acme", 1
					if test.missingLogin {
						login = ""
					}
					if test.mismatchedApp {
						appID = 10
					}
					json.NewEncoder(w).Encode(map[string]any{"id": 2, "app_id": appID, "account": map[string]any{"id": accountID, "login": login, "type": accountType}, "repository_selection": "selected", "permissions": p, "suspended_at": suspended})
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
					if test.listError {
						w.WriteHeader(503)
						return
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
			if out.SettingsURL != test.settingsURL {
				t.Fatalf("installation link: got %q, want %q", out.SettingsURL, test.settingsURL)
			}
			wantAccount := out.Account.ID == 42 && out.Account.Login == "acme" && out.Account.Type == accountType
			if test.lookupStatus != 0 || test.mismatchedApp || test.invalidAccount || test.missingLogin {
				wantAccount = out.Account.ID == 0 && out.Account.Login == "" && out.Account.Type == ""
			}
			disconnected := test.lookupStatus == http.StatusUnauthorized || test.lookupStatus == http.StatusNotFound
			if out.Disconnected != disconnected || !wantAccount {
				t.Fatalf("unexpected installation account state: %+v", out)
			}
			if test.suspended || test.badPermissions || test.lookupStatus != 0 || test.mismatchedApp || test.listError {
				if err == nil || minted != test.listError || len(out.Repositories) != 0 {
					t.Fatalf("invalid installation state: %+v, minted=%v, err=%v", out, minted, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if test.invalidAccount || test.missingLogin {
				if out.Total != 1 || len(out.Repositories) != 1 {
					t.Fatal("display metadata changed verified repository readiness", out)
				}
				return
			}
			if test.empty {
				if out.Total != 0 || len(out.Repositories) != 0 {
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
			if out.Total != 1 || len(out.Repositories) != 1 || out.Repositories[0].ID != 42 || out.Repositories[0].Name != "acme/widget" {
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
			json.NewEncoder(w).Encode(map[string]any{"id": 2, "app_id": 1, "account": map[string]any{"id": 42, "login": "acme", "type": "Organization"}, "repository_selection": "selected", "permissions": permissions(), "suspended_at": nil})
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
		if err != nil || !out.Incomplete || !out.Truncated || out.Total != 11 || len(out.Repositories) != 10 || out.Repositories[9].ID != 10 {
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
		if err != nil || !out.Incomplete || out.Truncated || len(out.Repositories) != 1 || out.Repositories[0].ID != 42 {
			t.Fatalf("deadline: %+v err=%v", out, err)
		}
	})
}

func TestInstallationCheckDistinguishesMissingFromUnreadableCredentials(t *testing.T) {
	for _, test := range []struct {
		name, reason, message, action, level string
		params                               Parameters
		appID                                int64
	}{
		{name: "setup incomplete", reason: "setup_incomplete", level: "DEBUG", message: "GitHub App setup is incomplete", action: "browser installation page", params: &memoryParameters{values: map[string]string{}}},
		{name: "key missing", reason: "credentials_missing", level: "ERROR", message: "private key is missing from Parameter Store", action: "GitHub connection diagnostics", params: &memoryParameters{values: map[string]string{}}, appID: 1},
		{name: "key read throttled", reason: "credentials_unreadable", level: "WARN", message: "could not be read (ThrottlingException)", action: "Retry shortly", params: &failingParameters{memoryParameters: &memoryParameters{values: map[string]string{}}, getSuffix: "/private-key", code: "ThrottlingException"}, appID: 1},
		{name: "key read denied", reason: "credentials_unreadable", level: "ERROR", message: "could not be read (AccessDeniedException)", action: "access to the GitHub App parameters", params: &failingParameters{memoryParameters: &memoryParameters{values: map[string]string{}}, getSuffix: "/private-key", code: "AccessDeniedException"}, appID: 1},
		{name: "key invalid", reason: "credentials_invalid", level: "ERROR", message: "private key is unusable", action: "GitHub connection diagnostics", params: &memoryParameters{values: map[string]string{PrivateKeyParameter: "not a key"}}, appID: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			logs := captureLogs(t)
			status, err := Client{}.InstallationCheck(test.params, test.appID, 2)(context.Background())
			if status.Disconnected != (test.reason == "setup_incomplete") {
				t.Fatalf("unexpected disconnection state: %+v", status)
			}
			if err == nil || !strings.Contains(err.Error(), test.message) || strings.Contains(err.Error(), "raw service text") {
				t.Fatalf("readiness message: %v", err)
			}
			var state management.ReadinessFailure
			if !errors.As(err, &state) || state.ReadinessReason() != test.reason || !strings.Contains(state.ReadinessAction(), test.action) {
				t.Fatalf("readiness state: %v", err)
			}
			if test.reason == "credentials_unreadable" && strings.Contains(state.ReadinessAction(), "browser installation page") {
				t.Fatal("retryable read failure told the operator to reconnect")
			}
			records := logRecords(t, logs, "github_readiness_failed")
			if len(records) != 1 || records[0]["level"] != test.level || records[0]["reason"] != test.reason || records[0]["app_id"] != float64(test.appID) || records[0]["installation_id"] != float64(2) {
				t.Fatalf("readiness record: %v", records)
			}
			if test.reason == "credentials_unreadable" {
				// The SDK failure is recorded once, at the readiness level.
				service := logRecords(t, logs, "service_failure")
				if len(service) != 1 || service[0]["level"] != test.level || !strings.Contains(test.message, service[0]["error_code"].(string)) || records[0]["error_code"] != service[0]["error_code"] {
					t.Fatalf("AWS failure records: readiness %v service %v", records[0], service)
				}
			}
			var call management.GitHubCall
			if errors.As(err, &call) {
				if operation, _, _ := call.GitHubCall(); operation != "" {
					t.Fatalf("credential failure claims GitHub call %s", operation)
				}
			}
		})
	}
}

// Every readiness state has the level of who must act and its own next step:
// setup in progress is INFO, a choice the GitHub owner makes in GitHub is
// WARN, and a broken state that needs the operator is ERROR.
func TestEveryReadinessStateHasItsLevelAndAction(t *testing.T) {
	for _, test := range []struct {
		err    *Error
		level  slog.Level
		action string
	}{
		{&Error{Reason: "setup_incomplete"}, slog.LevelDebug, "browser installation page"},
		{&Error{Reason: "installation_unavailable"}, slog.LevelError, "Unsuspend or reinstall"},
		{&Error{Reason: "installation_scope_invalid"}, slog.LevelInfo, "Only select repositories"},
		{&Error{Reason: "installation_permissions"}, slog.LevelError, "approve any pending permission request; the App requires checks:write, contents:read, pull_requests:write (plus metadata:read, and optional issues:read for PR comment triggers)"},
		{&Error{Reason: "installation_permissions_extra"}, slog.LevelError, "Permissions & events, set the unexpected permissions to No access"},
		{&Error{Reason: "repository_list_changed"}, slog.LevelWarn, "Reload this page"},
		{&Error{Reason: "credentials_missing"}, slog.LevelError, "GitHub connection diagnostics"},
		{&Error{Reason: "credentials_invalid"}, slog.LevelError, "GitHub connection diagnostics"},
		{&Error{Reason: "credentials_unreadable"}, slog.LevelError, "access to the GitHub App parameters"},
		{&Error{Reason: "github_rejected", Operation: "read_installation", HTTPStatus: 404}, slog.LevelError, "deleted or uninstalled"},
		{&Error{Reason: "github_rejected", Operation: "read_installation", HTTPStatus: 403}, slog.LevelError, "GitHub did not answer correctly"},
		{&Error{Reason: "github_unavailable", Operation: "list_repositories"}, slog.LevelWarn, "GitHub is not responding"},
		{&Error{Reason: "github_unavailable", Operation: "list_repositories", HTTPStatus: 502}, slog.LevelWarn, "GitHub is not responding"},
		{&Error{Reason: "github_rate_limited", Operation: "list_repositories", HTTPStatus: 429}, slog.LevelWarn, "rate-limiting this App"},
		{&Error{Reason: "github_request_invalid", Operation: "read_installation"}, slog.LevelError, "could not prepare its GitHub request"},
		{&Error{Reason: "github_response_invalid", Operation: "list_repositories"}, slog.LevelError, "GitHub did not answer correctly"},
		{&Error{Reason: "token_empty"}, slog.LevelError, "GitHub did not answer correctly"},
		{&Error{Reason: "repository_metadata_invalid"}, slog.LevelError, "GitHub did not answer correctly"},
	} {
		if test.err.ReadinessLevel() != test.level || !strings.Contains(test.err.ReadinessAction(), test.action) || test.err.ReadinessReason() != test.err.Reason {
			t.Errorf("%s (HTTP %d): level %v action %q", test.err.Reason, test.err.HTTPStatus, test.err.ReadinessLevel(), test.err.ReadinessAction())
		}
	}
}

func TestInstallationCheckLogsGitHubCallFailure(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	private := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/app/installations/2":
			json.NewEncoder(w).Encode(map[string]any{"id": 2, "app_id": 1, "account": map[string]any{"id": 42, "login": "acme", "type": "Organization"}, "repository_selection": "selected", "permissions": permissions()})
		default:
			w.Header().Set("X-GitHub-Request-Id", "BEEF:7")
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer server.Close()
	logs := captureLogs(t)
	p := &memoryParameters{values: map[string]string{PrivateKeyParameter: private}}
	check := Client{HTTP: server.Client(), APIURL: server.URL}.InstallationCheck(p, 1, 2)
	_, err = check(context.Background())
	if err == nil || !strings.Contains(err.Error(), "BEEF:7") {
		t.Fatalf("token failure: %v", err)
	}
	// Management classifies the settings page's failure through this contract.
	var call management.GitHubCall
	if !errors.As(err, &call) {
		t.Fatalf("GitHub call failure is not a management.GitHubCall: %T", err)
	}
	if operation, status, requestID := call.GitHubCall(); operation != "create_installation_token" || status != 403 || requestID != "BEEF:7" {
		t.Fatalf("GitHub call identity: %s %d %s", operation, status, requestID)
	}
	records := logRecords(t, logs, "github_readiness_failed")
	if len(records) != 1 || records[0]["level"] != "ERROR" || records[0]["reason"] != "github_rejected" || records[0]["github_operation"] != "create_installation_token" || records[0]["github_status"] != float64(403) || records[0]["github_request_id"] != "BEEF:7" {
		t.Fatalf("GitHub readiness record: %v", records)
	}
}

// GitHub failing to answer (5xx, rate limits) is a wait on an external
// service: each has its own reason, logs WARN and tells the administrator to
// retry later, while a plain 403 stays an ERROR rejection.
func TestInstallationCheckLogsGitHubWaitsAsWarnings(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	private := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	for _, test := range []struct {
		name, reason, level, action string
		status                      int
		remaining                   string
	}{
		{"server error", "github_unavailable", "WARN", "not responding", http.StatusBadGateway, ""},
		{"too many requests", "github_rate_limited", "WARN", "rate-limiting", http.StatusTooManyRequests, ""},
		{"primary rate limit", "github_rate_limited", "WARN", "rate-limiting", http.StatusForbidden, "0"},
		{"forbidden", "github_rejected", "ERROR", "did not answer correctly", http.StatusForbidden, "4999"},
	} {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("X-GitHub-Request-Id", "BEEF:8")
				if test.remaining != "" {
					w.Header().Set("X-RateLimit-Remaining", test.remaining)
				}
				w.WriteHeader(test.status)
				w.Write([]byte(`{"message":"raw GitHub text"}`))
			}))
			defer server.Close()
			logs := captureLogs(t)
			p := &memoryParameters{values: map[string]string{PrivateKeyParameter: private}}
			_, err := Client{HTTP: server.Client(), APIURL: server.URL}.InstallationCheck(p, 1, 2)(context.Background())
			var state management.ReadinessFailure
			if !errors.As(err, &state) || state.ReadinessReason() != test.reason || !strings.Contains(state.ReadinessAction(), test.action) || strings.Contains(err.Error(), "raw GitHub text") {
				t.Fatalf("readiness state: %v", err)
			}
			records := logRecords(t, logs, "github_readiness_failed")
			if len(records) != 1 || records[0]["level"] != test.level || records[0]["reason"] != test.reason || records[0]["github_status"] != float64(test.status) || records[0]["github_operation"] != "read_installation" || records[0]["github_request_id"] != "BEEF:8" {
				t.Fatalf("readiness record: %v", records)
			}
			if strings.Contains(logs.String(), "raw GitHub text") {
				t.Fatal("GitHub response text was logged")
			}
		})
	}
}

func TestInstallationCheckLogsActionRequiredOwnerChoices(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	private := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	const installationURL = "https://github.com/organizations/acme/settings/installations/2"
	extraPermissions := map[string]any{"app_slug": "mar-dev", "permissions": map[string]string{"checks": "write", "contents": "read", "pull_requests": "write", "issues": "write", "statuses": "read"}}
	for _, test := range []struct {
		name, reason, settingsURL string
		installation              map[string]any
		appOwner                  Owner
		appStatus                 int
	}{
		{"suspended", "installation_unavailable", installationURL, map[string]any{"suspended_at": "2026-09-08T00:00:00Z"}, Owner{}, 0},
		{"unapproved permission", "installation_permissions", installationURL, map[string]any{"permissions": map[string]string{"metadata": "read"}}, Owner{}, 0},
		{"extra permissions", "installation_permissions_extra", "https://github.com/organizations/acme/settings/apps/mar-dev/permissions", extraPermissions, Owner{Login: "acme", Type: "Organization"}, 0},
		{"personal app installed in organization", "installation_permissions_extra", "https://github.com/settings/apps/mar-dev/permissions", extraPermissions, Owner{Login: "publisher", Type: "User"}, 0},
		{"other organization owns app", "installation_permissions_extra", "https://github.com/organizations/publisher/settings/apps/mar-dev/permissions", extraPermissions, Owner{Login: "publisher", Type: "Organization"}, 0},
		{"app registration unavailable", "installation_permissions_extra", "", extraPermissions, Owner{}, http.StatusServiceUnavailable},
		{"app registration has no valid owner", "installation_permissions_extra", "", extraPermissions, Owner{}, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			body := map[string]any{"id": 2, "app_id": 1, "account": map[string]any{"id": 42, "login": "acme", "type": "Organization"}, "repository_selection": "selected", "permissions": permissions()}
			for k, v := range test.installation {
				body[k] = v
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/app/installations/2":
					json.NewEncoder(w).Encode(body)
				case "/app":
					if test.appStatus != 0 {
						w.WriteHeader(test.appStatus)
						return
					}
					json.NewEncoder(w).Encode(map[string]any{"id": 1, "slug": "mar-dev", "owner": test.appOwner})
				default:
					t.Errorf("unexpected endpoint %s", r.URL.Path)
				}
			}))
			defer server.Close()
			logs := captureLogs(t)
			p := &memoryParameters{values: map[string]string{PrivateKeyParameter: private}}
			status, err := (Client{HTTP: server.Client(), APIURL: server.URL}).InstallationCheck(p, 1, 2)(context.Background())
			if err == nil {
				t.Fatal("unusable installation accepted")
			}
			if status.SettingsURL != installationURL || status.RecoveryURL() != test.settingsURL {
				t.Fatalf("installation link: %q, recovery link: %q", status.SettingsURL, status.RecoveryURL())
			}
			records := logRecords(t, logs, "github_readiness_failed")
			if len(records) != 1 || records[0]["level"] != "ERROR" || records[0]["reason"] != test.reason {
				t.Fatalf("readiness record: %v", records)
			}
		})
	}
}
