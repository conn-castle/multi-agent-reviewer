package licensing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func fixture(t *testing.T, handle http.HandlerFunc) *Client {
	t.Helper()
	server := httptest.NewTLSServer(handle)
	t.Cleanup(server.Close)
	client := NewClient()
	client.origin = server.URL
	client.http = server.Client()
	client.http.CheckRedirect = func(*http.Request, []*http.Request) error { return fmt.Errorf("redirect rejected") }
	return client
}
func TestFourCallBoundaryAndInvalidResponses(t *testing.T) {
	installation := "4b36e858-54bc-44a9-9221-e0b1a51cfe64"
	attempt := "6df485c2-92b6-4e14-8964-bb1b0d3c7c11"
	account := "6a1fc394-df15-448f-b9d6-b78cdb0913ba"
	secret := "synthetic-claim-secret-for-test"
	key := "synthetic-installation-key-for-test"
	var client *Client
	var invalid bool
	client = fixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "private, no-store")
		switch r.URL.Path {
		case "/api/installation-links":
			if r.Method != "POST" || r.Header.Get("Authorization") != "" {
				t.Error("unexpected create authorization or method")
			}
			var value map[string]any
			if json.NewDecoder(r.Body).Decode(&value) != nil || len(value) != 2 || value["installation_id"] != installation || value["label"] != "Sandbox" {
				t.Error("creation sent unsupported metadata")
			}
			w.WriteHeader(201)
			json.NewEncoder(w).Encode(Attempt{ID: attempt, URL: client.origin + "/connect?code=" + strings.Repeat("a", 32), Expires: time.Now().Add(15 * time.Minute).UTC().Format(time.RFC3339Nano), Poll: 2, Secret: secret})
		case "/api/installation-links/" + attempt + "/claim":
			if r.Method != "POST" || r.Header.Get("Authorization") != "Bearer "+secret || r.ContentLength > 0 {
				t.Error("invalid private claim boundary")
			}
			json.NewEncoder(w).Encode(Claim{Status: "approved", Key: key})
		case "/api/license":
			if r.Method != "GET" || r.Header.Get("Authorization") != "Bearer "+key || r.URL.RawQuery != "" {
				t.Error("invalid license boundary")
			}
			if invalid {
				fmt.Fprint(w, `{"account_id":"`+account+`","use":"commercial","status":"paid","paid_through":"invalid-date"}`)
			} else {
				json.NewEncoder(w).Encode(License{AccountID: account, Use: "commercial", Status: "trial_not_started"})
			}
		case "/api/license/trial-start":
			if r.Method != "POST" || r.Header.Get("Authorization") != "Bearer "+key || r.Header.Get("Idempotency-Key") != attempt {
				t.Error("trial authorization or idempotency header is invalid")
			}
			var value map[string]string
			if json.NewDecoder(r.Body).Decode(&value) != nil || len(value) != 1 || value["started_at"] == "" {
				t.Error("trial sent unsupported metadata")
			}
			start, _ := time.Parse(time.RFC3339, value["started_at"])
			json.NewEncoder(w).Encode(License{AccountID: account, Use: "commercial", Status: "trial_active", TrialStartedAt: value["started_at"], TrialEndsAt: start.Add(14 * 24 * time.Hour).Format(time.RFC3339)})
		default:
			t.Errorf("unexpected boundary %s", r.URL.Path)
		}
	})
	a, e := client.Start(context.Background(), installation, "Sandbox")
	if e != nil {
		t.Fatal(e)
	}
	c, e := client.Claim(context.Background(), a)
	if e != nil || c.Key != key {
		t.Fatalf("claim failed: %v", e)
	}
	l, e := client.License(context.Background(), key)
	if e != nil || l.Status != "trial_not_started" {
		t.Fatalf("license failed: %v", e)
	}
	invalid = true
	if _, e = client.License(context.Background(), key); e == nil {
		t.Fatal("invalid date granted licensing")
	}
	if _, e = client.StartTrial(context.Background(), key, attempt, time.Now().Add(-time.Minute)); e != nil {
		t.Fatal(e)
	}
}
func TestCredentialRedirectsAndCachePolicyAreRejected(t *testing.T) {
	leaked := false
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { leaked = true }))
	defer target.Close()
	client := fixture(t, func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, target.URL, 307) })
	if _, e := client.License(context.Background(), "synthetic-installation-secret"); e == nil {
		t.Fatal("credential-bearing redirect accepted")
	}
	if leaked {
		t.Fatal("redirect target received licensing request")
	}
	client = fixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=100")
		fmt.Fprint(w, `{"account_id":"6a1fc394-df15-448f-b9d6-b78cdb0913ba","use":"noncommercial","status":"noncommercial"}`)
	})
	if _, e := client.License(context.Background(), "synthetic-installation-secret"); e == nil {
		t.Fatal("cacheable licensing response accepted")
	}
}

func TestClientFailuresRetainSafeDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name, category, body, cache string
		status                      int
	}{
		{"gateway", "invalid_error_response", "<html>synthetic-private-body</html>", "", 502},
		{"json", "response_json", "synthetic-private-body", "no-store", 200},
		{"cache", "cache_policy", `{}`, "public", 200},
		{"schema", "response_schema", `{}`, "no-store", 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := fixture(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Cache-Control", tc.cache)
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			})
			_, err := client.License(context.Background(), "synthetic-private-key")
			var failure *ClientError
			if !errors.As(err, &failure) || failure.Operation != "license" || failure.Category != tc.category || failure.Status != tc.status {
				t.Fatalf("missing safe diagnostics: %#v", failure)
			}
			if strings.Contains(err.Error(), "synthetic-private") {
				t.Fatal("private response or credential escaped in the error")
			}
		})
	}
	client := NewClient()
	client.http.Transport = clientTestTransport(func(*http.Request) (*http.Response, error) {
		return nil, fmt.Errorf("synthetic-private-transport: %w", context.DeadlineExceeded)
	})
	_, err := client.License(context.Background(), "synthetic-private-key")
	var failure *ClientError
	if !errors.As(err, &failure) || failure.Category != "transport" || failure.Status != 0 || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("transport failure lost its category or wrapped cause")
	}
	if strings.Contains(err.Error(), "synthetic-private") {
		t.Fatal("transport text escaped in the error")
	}
}

type clientTestTransport func(*http.Request) (*http.Response, error)

func (f clientTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestValidLabelMatchesUTF16AndRejectsInvalidText(t *testing.T) {
	for _, tc := range []struct {
		label string
		valid bool
	}{
		{"", true}, {strings.Repeat("a", 80), true}, {strings.Repeat("a", 81), false},
		{strings.Repeat("😀", 40), true}, {strings.Repeat("😀", 40) + "a", false},
		{"line\nbreak", false}, {string([]byte{0xff}), false},
	} {
		if ValidLabel(tc.label) != tc.valid {
			t.Fatalf("label validity mismatch: bytes=%d want=%v", len(tc.label), tc.valid)
		}
	}
}

func TestInstallationDetailsBoundaryExcludesSetupSecretsAndRepositories(t *testing.T) {
	calls := 0
	details := InstallationDetails{Account: InstalledAccount{ID: 42, Login: "installed-org", Type: "Organization"}, DashboardURL: "https://workspace123.lambda-url.us-east-1.on.aws/"}
	client := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		var body map[string]json.RawMessage
		if r.Method != "POST" || r.URL.Path != "/api/license/installation" || r.Header.Get("Authorization") != "Bearer synthetic-installation-key-for-test" || json.NewDecoder(r.Body).Decode(&body) != nil || len(body) != 2 {
			t.Error("incorrect metadata boundary")
		}
		var received InstallationDetails
		raw, _ := json.Marshal(body)
		if json.Unmarshal(raw, &received) != nil || received != details {
			t.Error("incorrect account or dashboard", string(raw))
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.Write([]byte(`{"accepted":true}`))
	})
	for _, target := range []string{details.DashboardURL + "setup?token=secret", details.DashboardURL + "?credential=secret", "https://user:secret@workspace123.lambda-url.us-east-1.on.aws/", "https://untrusted.example/"} {
		invalid := details
		invalid.DashboardURL = target
		if err := client.ReportInstallation(context.Background(), "synthetic-installation-key-for-test", invalid); err == nil {
			t.Error("private or invalid link accepted", target)
		}
	}
	if calls != 0 {
		t.Fatal("invalid metadata crossed the network boundary")
	}
	if err := client.ReportInstallation(context.Background(), "synthetic-installation-key-for-test", details); err != nil || calls != 1 {
		t.Fatal("valid metadata was not reported", err)
	}
}
