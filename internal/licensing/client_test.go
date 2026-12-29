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
			start, _ := time.Parse(time.RFC3339Nano, value["started_at"])
			json.NewEncoder(w).Encode(License{AccountID: account, Use: "commercial", Status: "trial_active", TrialStartedAt: value["started_at"], TrialEndsAt: start.Add(14 * 24 * time.Hour).Format(time.RFC3339Nano)})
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

func TestLicenseValidEnforcesSafeIntegerGitHubIDs(t *testing.T) {
	account := "6a1fc394-df15-448f-b9d6-b78cdb0913ba"
	paidThrough := "2026-11-09T12:00:00Z"
	base := License{AccountID: account, Use: "commercial", Status: "paid", PaidThrough: paidThrough}

	valid := base
	valid.GitHubIDs = []int64{1, 49699333, 9007199254740991}
	if !valid.Valid() {
		t.Fatal("max safe integer GitHub ID rejected")
	}

	for _, ids := range [][]int64{
		{0},
		{-1},
		{9007199254740992},
		{42, 42},
	} {
		invalid := base
		invalid.GitHubIDs = ids
		if invalid.Valid() {
			t.Fatalf("invalid GitHubIDs %v accepted", ids)
		}
	}
}

func TestErrorResponsesRequireCacheControlNoStore(t *testing.T) {
	for _, tc := range []struct {
		status int
		code   string
	}{
		{401, "invalid_installation_key"},
		{401, "invalid_credentials"},
		{403, "installation_disconnected"},
		{403, "installation_scope_required"},
		{409, "use_required"},
		{503, "licensing_unavailable"},
	} {
		t.Run(fmt.Sprintf("%d_%s", tc.status, tc.code), func(t *testing.T) {
			client := fixture(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				json.NewEncoder(w).Encode(map[string]string{"error": tc.code, "message": "denied", "request_id": "req_1"})
			})
			_, err := client.License(context.Background(), "synthetic-installation-key-for-test")
			var failure *ClientError
			if !errors.As(err, &failure) || failure.Category != "cache_policy" || failure.Status != tc.status {
				t.Fatalf("expected cache_policy ClientError, got %#v (%v)", failure, err)
			}
			if !IsTransient(err) || IsPermanentRevocation(err) || IsUseRequired(err) {
				t.Fatalf("cacheable error response misclassified: transient=%v revocation=%v use_required=%v",
					IsTransient(err), IsPermanentRevocation(err), IsUseRequired(err))
			}
		})
	}
}

func TestStartTrialValidationPrecisionAndClockSkew(t *testing.T) {
	account := "6a1fc394-df15-448f-b9d6-b78cdb0913ba"
	op := "6df485c2-92b6-4e14-8964-bb1b0d3c7c11"
	key := "synthetic-installation-key-for-test"
	var sentStarted string
	calls := 0
	client := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		var body struct {
			StartedAt string `json:"started_at"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		sentStarted = body.StartedAt
		start, err := time.Parse(time.RFC3339Nano, sentStarted)
		if err != nil {
			t.Fatal(err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "private, no-store")
		json.NewEncoder(w).Encode(License{
			AccountID:      account,
			Use:            "commercial",
			Status:         "trial_active",
			TrialStartedAt: sentStarted,
			TrialEndsAt:    start.Add(14 * 24 * time.Hour).UTC().Format(time.RFC3339Nano),
		})
	})

	// Missing or invalid UUID operation rejected before network.
	for _, badOp := range []string{
		"", "not-a-uuid", strings.ToUpper(op), strings.ReplaceAll(op, "-", ""), op + "\n",
		"6df485c2-92b6-1e14-8964-bb1b0d3c7c11", // wrong version
		"6df485c2-92b6-4e14-c964-bb1b0d3c7c11", // wrong variant
	} {
		if _, err := client.StartTrial(context.Background(), key, badOp, time.Now().UTC()); err == nil {
			t.Fatalf("accepted invalid operation %q", badOp)
		}
	}
	// > 5 minutes forward skew rejected before network.
	if _, err := client.StartTrial(context.Background(), key, op, time.Now().Add(6*time.Minute)); err == nil {
		t.Fatal("accepted started_at > 5 minutes ahead")
	}
	if calls != 0 {
		t.Fatalf("invalid StartTrial requests hit network: %d", calls)
	}

	// Within 5 minutes skew (and non-UTC input with sub-ms nanos) sends UTC RFC3339Nano with ms precision.
	loc := time.FixedZone("EST", -5*3600)
	skewed := time.Now().Add(2 * time.Minute).In(loc).Truncate(time.Second).Add(123456789 * time.Nanosecond)
	lic, err := client.StartTrial(context.Background(), key, op, skewed)
	if err != nil {
		t.Fatalf("StartTrial with valid skew failed: %v", err)
	}
	want := skewed.UTC().Truncate(time.Millisecond).Format(time.RFC3339Nano)
	if sentStarted != want || lic.TrialStartedAt != want {
		t.Fatalf("started_at = %q, want %q", sentStarted, want)
	}
}

func TestErrorClassificationHelpers(t *testing.T) {
	for _, tc := range []struct {
		err        error
		revocation bool
		useReq     bool
		commUseReq bool
		idemp      bool
		transient  bool
	}{
		{&Error{Status: 401, Code: "invalid_installation_key"}, true, false, false, false, false},
		{&Error{Status: 401, Code: "invalid_credentials"}, true, false, false, false, false},
		{&Error{Status: 403, Code: "installation_disconnected"}, true, false, false, false, false},
		{&Error{Status: 403, Code: "installation_scope_required"}, true, false, false, false, false},
		{&Error{Status: 409, Code: "use_required"}, false, true, false, false, false},
		{&Error{Status: 409, Code: "commercial_use_required"}, false, false, true, false, false},
		{&Error{Status: 409, Code: "idempotency_conflict"}, false, false, false, true, false},
		{&Error{Status: 429, Code: "request_limit"}, false, false, false, false, true},
		{&Error{Status: 503, Code: "licensing_unavailable"}, false, false, false, false, true},
		{&ClientError{Category: "transport"}, false, false, false, false, true},
		{&ClientError{Category: "cache_policy"}, false, false, false, false, true},
		{&ClientError{Category: "response_json"}, false, false, false, false, true},
		{&ClientError{Category: "response_schema"}, false, false, false, false, true},
		{&ClientError{Category: "invalid_request"}, false, false, false, false, false},
	} {
		if IsPermanentRevocation(tc.err) != tc.revocation ||
			IsUseRequired(tc.err) != tc.useReq ||
			IsCommercialUseRequired(tc.err) != tc.commUseReq ||
			IsIdempotencyConflict(tc.err) != tc.idemp ||
			IsTransient(tc.err) != tc.transient {
			t.Fatalf("classification mismatch for %#v: got (%v,%v,%v,%v,%v)",
				tc.err, IsPermanentRevocation(tc.err), IsUseRequired(tc.err), IsCommercialUseRequired(tc.err), IsIdempotencyConflict(tc.err), IsTransient(tc.err))
		}
	}
}

func TestIsGenuineDependabotAndEvaluate(t *testing.T) {
	if !IsGenuineDependabot(49699333, "Bot", "dependabot[bot]") {
		t.Fatal("genuine dependabot rejected")
	}
	if !IsGenuineDependabot(49699333, "Bot", "Dependabot[bot]") {
		t.Fatal("case-insensitive dependabot login rejected")
	}
	for _, spoof := range []struct {
		id         int64
		typ, login string
	}{
		{49699334, "Bot", "dependabot[bot]"},
		{49699333, "User", "dependabot[bot]"},
		{49699333, "Bot", "dependabot"},
		{49699333, "Bot", "other[bot]"},
		{0, "Bot", "dependabot[bot]"},
	} {
		if IsGenuineDependabot(spoof.id, spoof.typ, spoof.login) {
			t.Fatalf("spoofed dependabot accepted: %+v", spoof)
		}
	}

	acct := "6a1fc394-df15-448f-b9d6-b78cdb0913ba"
	ts := "2026-10-09T17:03:00Z"
	end := "2026-10-23T17:03:00Z"
	licensed := EvaluationInput{AuthorID: 583231, AuthorType: "User", AuthorLogin: "alice"}
	unlicensed := EvaluationInput{AuthorID: 999999, AuthorType: "User", AuthorLogin: "bob"}
	dependabot := EvaluationInput{AuthorID: DependabotID, AuthorType: DependabotType, AuthorLogin: DependabotLogin}

	for _, tc := range []struct {
		name           string
		lic            License
		in             EvaluationInput
		wantAllowed    bool
		wantTrialStart bool
		wantPayWarning bool
		wantDependabot bool
		wantReason     string
	}{
		{"noncommercial", License{AccountID: acct, Use: "noncommercial", Status: "noncommercial"}, unlicensed, true, false, false, false, "allowed"},
		{"trial_not_started", License{AccountID: acct, Use: "commercial", Status: "trial_not_started"}, unlicensed, false, true, false, false, "trial_not_started"},
		{"trial_active", License{AccountID: acct, Use: "commercial", Status: "trial_active", TrialStartedAt: ts, TrialEndsAt: end}, unlicensed, true, false, false, false, "allowed"},
		{"trial_expired_human", License{AccountID: acct, Use: "commercial", Status: "trial_expired", TrialStartedAt: ts, TrialEndsAt: end}, licensed, false, false, false, false, "trial_expired"},
		{"trial_expired_dependabot", License{AccountID: acct, Use: "commercial", Status: "trial_expired", TrialStartedAt: ts, TrialEndsAt: end}, dependabot, false, false, false, true, "trial_expired"},
		{"paid_licensed", License{AccountID: acct, Use: "commercial", Status: "paid", PaidThrough: end, GitHubIDs: []int64{583231}}, licensed, true, false, false, false, "allowed"},
		{"paid_unlicensed", License{AccountID: acct, Use: "commercial", Status: "paid", PaidThrough: end, GitHubIDs: []int64{583231}}, unlicensed, false, false, false, false, "author_not_licensed"},
		{"paid_dependabot", License{AccountID: acct, Use: "commercial", Status: "paid", PaidThrough: end, GitHubIDs: []int64{583231}}, dependabot, true, false, false, true, "allowed"},
		{"payment_recovery_licensed", License{AccountID: acct, Use: "commercial", Status: "payment_recovery", RecoveryEndsAt: end, GitHubIDs: []int64{583231}}, licensed, true, false, true, false, "allowed"},
		{"payment_recovery_unlicensed", License{AccountID: acct, Use: "commercial", Status: "payment_recovery", RecoveryEndsAt: end, GitHubIDs: []int64{583231}}, unlicensed, false, false, true, false, "author_not_licensed"},
		{"payment_recovery_dependabot", License{AccountID: acct, Use: "commercial", Status: "payment_recovery", RecoveryEndsAt: end, GitHubIDs: []int64{583231}}, dependabot, true, false, true, true, "allowed"},
		{"payment_paused_dependabot", License{AccountID: acct, Use: "commercial", Status: "payment_paused", RecoveryEndsAt: end}, dependabot, false, false, false, true, "payment_paused"},
		{"subscription_expired_dependabot", License{AccountID: acct, Use: "commercial", Status: "subscription_expired", PaidThrough: end}, dependabot, false, false, false, true, "subscription_expired"},
		{"invalid_license", License{AccountID: acct, Use: "commercial", Status: "paid"}, licensed, false, false, false, false, "license_invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.lic.Evaluate(tc.in)
			if got.Allowed != tc.wantAllowed || got.NeedsTrialStart != tc.wantTrialStart ||
				got.PaymentWarning != tc.wantPayWarning || got.GenuineDependabot != tc.wantDependabot ||
				got.Reason != tc.wantReason {
				t.Fatalf("got %+v, want allowed=%v trial=%v warn=%v dep=%v reason=%q",
					got, tc.wantAllowed, tc.wantTrialStart, tc.wantPayWarning, tc.wantDependabot, tc.wantReason)
			}
		})
	}
}
