package browserinstall

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/install"
	"github.com/conn-castle/multi-agent-reviewer/internal/management"
)

func TestAWSBootstrapResolvesAdministratorByIDBeforeSavingApproval(t *testing.T) {
	reset := time.Now().Add(time.Hour).Truncate(time.Second)
	type response struct {
		status  int
		headers http.Header
	}
	retryAfter := func(value string) http.Header { return http.Header{"Retry-After": {value}} }
	for _, tc := range []struct {
		name, body string
		status     int
		accept     bool
		firstError int
		headers    http.Header
		wait       time.Duration
		retryAt    time.Time
		// responses overrides status/headers per lookup; the last one repeats.
		responses     []response
		calls         int
		parentTimeout time.Duration
		unsupported   bool
		cancelAfter   time.Duration
	}{
		{name: "renamed personal account", body: `{"id":77,"login":"renamed-admin","type":"User"}`, status: 200, accept: true},
		{name: "temporary failure recovers", body: `{"id":77,"login":"renamed-admin","type":"User"}`, status: 200, accept: true, firstError: 503},
		{name: "rate limit delay honored", body: `{"id":77,"login":"renamed-admin","type":"User"}`, status: 200, accept: true, firstError: 429, headers: http.Header{"Retry-After": {"1"}}},
		{name: "different numeric account", body: `{"id":88,"login":"renamed-admin","type":"User"}`, status: 200},
		{name: "organization", body: `{"id":77,"login":"example-org","type":"Organization"}`, status: 200},
		{name: "bot", body: `{"id":77,"login":"example-bot","type":"Bot"}`, status: 200},
		{name: "invalid username", body: `{"id":77,"login":"not/a/user","type":"User"}`, status: 200},
		{name: "deleted account", body: `{}`, status: 404},
		{name: "rate limited", body: `{}`, status: 429, wait: time.Minute},
		{name: "secondary rate limit without headers", body: `{}`, status: 403, wait: time.Minute},
		{name: "invalid retry header does not become milliseconds", body: `{}`, status: 429, headers: http.Header{"Retry-After": {"1m"}}, wait: time.Minute},
		{name: "GitHub unavailable", body: `{}`, status: 503},
		{name: "invalid response", body: `{`, status: 200},
		{name: "long Retry-After does not retry early", body: `{}`, status: 429, headers: http.Header{"Retry-After": {"120"}}, wait: 2 * time.Minute},
		{name: "final rate limit reports its required wait", body: `{}`, status: 429, responses: []response{{status: 503}, {status: 503}, {status: 429, headers: retryAfter("120")}}, calls: 3, wait: 2 * time.Minute},
		{name: "earlier required wait is not reported after a later failure", body: `{}`, status: 503, responses: []response{{status: 429, headers: retryAfter("1")}, {status: 503}}, calls: 3},
		{name: "local backoff beyond the budget is not reported as a required wait", body: `{}`, status: 503, calls: 1, parentTimeout: 800 * time.Millisecond},
		{name: "cancelled wait reports the required retry time", body: `{}`, status: 429, headers: retryAfter("5"), calls: 1, cancelAfter: 300 * time.Millisecond, wait: 5 * time.Second},
		{name: "Retry-After beyond 32 bits is honored", body: `{}`, status: 429, headers: retryAfter("4294967296"), wait: 4294967296 * time.Second},
		{name: "Retry-After beyond the representable range fails without a retry time", body: `{}`, status: 429, headers: retryAfter("99999999999999999999"), calls: 1, unsupported: true},
		{name: "Retry-After date beyond the representable range fails without a retry time", body: `{}`, status: 429, headers: retryAfter("Fri, 31 Dec 9999 23:59:59 GMT"), calls: 1, unsupported: true},
		{name: "rate reset does not retry early", body: `{}`, status: 403, headers: http.Header{"X-Ratelimit-Remaining": {"0"}, "X-Ratelimit-Reset": {fmt.Sprint(reset.Unix())}}, wait: time.Hour, retryAt: reset},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writes := map[string]string{}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				target := r.Header.Get("X-Amz-Target")
				if strings.HasSuffix(target, ".GetParameter") {
					w.Header().Set("Content-Type", "application/x-amz-json-1.1")
					w.WriteHeader(400)
					fmt.Fprint(w, `{"__type":"ParameterNotFound"}`)
					return
				}
				if strings.HasSuffix(target, ".PutParameter") {
					var input struct{ Name, Value string }
					json.NewDecoder(r.Body).Decode(&input)
					writes[input.Name] = input.Value
					w.Header().Set("Content-Type", "application/x-amz-json-1.1")
					if input.Name == "/multi-agent-reviewer/setup/identity" {
						fmt.Fprint(w, `{"Version":1}`)
					} else {
						// Stop at the next persistence boundary; no download or deployment.
						w.WriteHeader(400)
						fmt.Fprint(w, `{"__type":"AccessDeniedException"}`)
					}
					return
				}
				r.ParseForm()
				w.Header().Set("Content-Type", "text/xml")
				if r.Form.Get("Action") == "DescribeStacks" {
					w.WriteHeader(400)
					fmt.Fprint(w, `<ErrorResponse><Error><Type>Sender</Type><Code>ValidationError</Code><Message>Stack does not exist</Message></Error></ErrorResponse>`)
					return
				}
				fmt.Fprint(w, `<GetCallerIdentityResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><GetCallerIdentityResult><Arn>arn:aws:iam::123456789012:role/customer-deployer</Arn><UserId>fake</UserId><Account>123456789012</Account></GetCallerIdentityResult></GetCallerIdentityResponse>`)
			}))
			defer server.Close()
			t.Setenv("AWS_ACCESS_KEY_ID", "synthetic")
			t.Setenv("AWS_SECRET_ACCESS_KEY", "synthetic")
			t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
			t.Setenv("AWS_ENDPOINT_URL", server.URL)
			t.Setenv("AWS_MAX_ATTEMPTS", "1")
			t.Setenv("MAR_INSTALL_EXECUTION", "")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.parentTimeout > 0 {
				var stop context.CancelFunc
				ctx, stop = context.WithTimeout(ctx, tc.parentTimeout)
				defer stop()
			}
			calls := 0
			var lookupTimes []time.Time
			original := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = original })
			http.DefaultTransport = releaseTransport(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host != "api.github.com" {
					return original.RoundTrip(r)
				}
				calls++
				lookupTimes = append(lookupTimes, time.Now())
				if r.URL.Path != "/user/77" {
					t.Errorf("expected a lookup of the approved ID, got %s", r.URL.Path)
				}
				if r.Header.Get("Authorization") != "" {
					t.Error("expected a public lookup without an Authorization header")
				}
				status, headers := tc.status, tc.headers
				if calls == 1 && tc.firstError != 0 {
					status = tc.firstError
				}
				if len(tc.responses) > 0 {
					next := tc.responses[min(calls, len(tc.responses))-1]
					status, headers = next.status, next.headers
				}
				if calls == 1 && tc.cancelAfter > 0 {
					time.AfterFunc(tc.cancelAfter, cancel)
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(tc.body)), Header: headers}, nil
			})
			err := Run(ctx, Options{Account: "123456789012", Region: "us-east-1", AdminID: 77, ReleaseID: strings.Repeat("a", 64), Installation: "c39b4041-1eb8-4811-9654-23ebd3e24a43", Phase: "bootstrap"})
			expectedCalls := 1
			transient := tc.status == 429 || tc.status == 503 || tc.status == 403 || tc.body == "{"
			if tc.calls != 0 {
				expectedCalls = tc.calls
			} else if tc.firstError != 0 {
				expectedCalls = 2
			} else if transient && len(tc.headers) == 0 && tc.status != 429 && tc.status != 403 {
				expectedCalls = 3
			}
			if err == nil || calls != expectedCalls {
				t.Fatalf("expected %d GitHub calls and the bounded fixture failure: calls=%d err=%v", expectedCalls, calls, err)
			}
			if tc.firstError == 429 && lookupTimes[1].Sub(lookupTimes[0]) < time.Second {
				t.Fatal("retried before the server's Retry-After delay")
			}
			if !tc.accept {
				message := "administrator could not be verified"
				if transient {
					message = "GitHub is temporarily unavailable"
				}
				if len(writes) != 0 || !strings.Contains(err.Error(), message) {
					t.Fatalf("unverified administrator changed setup: writes=%v err=%v", writes, err)
				}
				if tc.unsupported != strings.Contains(err.Error(), "beyond the supported range") {
					t.Fatalf("unsupported retry timing was not reported exactly when expected: %v", err)
				}
				// An unmet required wait tells the customer when a retry is allowed.
				match := regexp.MustCompile(`retry installation no earlier than (\S+) without`).FindStringSubmatch(err.Error())
				if tc.wait == 0 {
					if match != nil || transient && !strings.Contains(err.Error(), "retry installation later") {
						t.Fatalf("reported a required wait that the latest failure did not set: %v", err)
					}
					return
				}
				if match == nil {
					t.Fatalf("required wait was not reported: %v", err)
				}
				expected := tc.retryAt
				if expected.IsZero() {
					expected = lookupTimes[len(lookupTimes)-1].Add(tc.wait)
				}
				when, parseErr := time.Parse(time.RFC3339, match[1])
				if parseErr != nil || when.Before(expected) || when.Sub(expected) > 2*time.Second {
					t.Fatalf("reported retry time %q does not match the required wait ending at %s: %v", match[1], expected.UTC().Format(time.RFC3339), err)
				}
				return
			}
			var identity struct{ Admin management.User }
			if json.Unmarshal([]byte(writes["/multi-agent-reviewer/setup/identity"]), &identity) != nil || identity.Admin.ID != 77 || identity.Admin.Login != "renamed-admin" {
				t.Fatalf("approval did not use the current account returned for numeric ID77: %+v", identity)
			}
		})
	}
}

func TestAWSWorkerRejectsDifferentApprovedOwnerWithoutChangingSetup(t *testing.T) {
	writes := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		target := r.Header.Get("X-Amz-Target")
		if strings.HasSuffix(target, ".GetParameter") {
			var request map[string]string
			json.NewDecoder(r.Body).Decode(&request)
			if request["Name"] != "/multi-agent-reviewer/setup/identity" {
				t.Errorf("read unrelated setup before checking ownership: %s", request["Name"])
			}
			w.Header().Set("Content-Type", "application/x-amz-json-1.1")
			json.NewEncoder(w).Encode(map[string]any{"Parameter": map[string]any{"Name": request["Name"], "Value": `{"admin":{"id":77,"login":"approved-admin","type":"User"},"release":"` + strings.Repeat("a", 64) + `"}`}})
			return
		}
		if strings.HasSuffix(target, ".PutParameter") {
			writes++
			http.Error(w, "must not write", 500)
			return
		}
		w.Header().Set("Content-Type", "text/xml")
		fmt.Fprint(w, `<GetCallerIdentityResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><GetCallerIdentityResult><Arn>arn:aws:iam::123456789012:role/customer-deployer</Arn><UserId>fake</UserId><Account>123456789012</Account></GetCallerIdentityResult><ResponseMetadata><RequestId>fake</RequestId></ResponseMetadata></GetCallerIdentityResponse>`)
	}))
	defer server.Close()
	t.Setenv("AWS_ACCESS_KEY_ID", "test-only-key")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test-only-secret")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("AWS_ENDPOINT_URL", server.URL)
	err := Run(context.Background(), Options{Account: "123456789012", Region: "us-east-1", AdminID: 99, ReleaseID: strings.Repeat("a", 64), Phase: "complete"})
	if err == nil || !strings.Contains(err.Error(), "another administrator") {
		t.Fatalf("wrong owner was not rejected explicitly: %v", err)
	}
	if writes != 0 {
		t.Fatalf("wrong owner changed setup/progress: %d writes", writes)
	}
}

func TestAWSBootstrapRenewalUsesSavedApprovalAndCache(t *testing.T) {
	release := strings.Repeat("a", 64)
	installation := "c39b4041-1eb8-4811-9654-23ebd3e24a43"
	token := strings.Repeat("s", 43)
	identity := `{"admin":{"id":77,"login":"approved-admin","type":"User"},"release":"` + release + `"}`
	cache := `{"Bucket":"customer-cache","Release":"` + release + `","WorkerSHA":"` + strings.Repeat("b", 64) + `","WorkerKey":"worker","ManifestKey":"release.json"}`
	values := map[string]string{
		"/multi-agent-reviewer/setup/identity":         identity,
		"/multi-agent-reviewer/setup/cache":            cache,
		"/multi-agent-reviewer/setup/progress":         `{"phase":"failed","message":"Installation stopped","release":"` + release + `"}`,
		"/multi-agent-reviewer/license/installation":   installation,
		"/multi-agent-reviewer/github-app/private-key": "synthetic-retained-credential",
		"/multi-agent-reviewer/setup/selection":        `{"id":9,"login":"approved-org","type":"Organization"}`,
		"/multi-agent-reviewer/setup/complete":         `"` + release + `"`,
	}
	describeFailure, progressReadFailure := false, false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		target := r.Header.Get("X-Amz-Target")
		if strings.HasSuffix(target, ".GetParameter") || strings.HasSuffix(target, ".PutParameter") {
			var request struct {
				Name, Value string
				Overwrite   bool
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
				return
			}
			w.Header().Set("Content-Type", "application/x-amz-json-1.1")
			if strings.HasSuffix(target, ".GetParameter") {
				if progressReadFailure && request.Name == "/multi-agent-reviewer/setup/progress" {
					w.WriteHeader(400)
					fmt.Fprint(w, `{"__type":"AccessDeniedException"}`)
					return
				}
				value, ok := values[request.Name]
				if !ok {
					w.WriteHeader(400)
					fmt.Fprint(w, `{"__type":"ParameterNotFound"}`)
					return
				}
				json.NewEncoder(w).Encode(map[string]any{"Parameter": map[string]any{"Name": request.Name, "Value": value, "Type": "SecureString"}})
				return
			}
			if _, ok := values[request.Name]; ok && !request.Overwrite {
				w.WriteHeader(400)
				fmt.Fprint(w, `{"__type":"ParameterAlreadyExists"}`)
				return
			}
			values[request.Name] = request.Value
			fmt.Fprint(w, `{"Version":1}`)
			return
		}
		r.ParseForm()
		w.Header().Set("Content-Type", "text/xml")
		switch r.Form.Get("Action") {
		case "GetCallerIdentity":
			fmt.Fprint(w, `<GetCallerIdentityResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><GetCallerIdentityResult><Arn>arn:aws:iam::123456789012:role/customer-deployer</Arn><UserId>fake</UserId><Account>123456789012</Account></GetCallerIdentityResult></GetCallerIdentityResponse>`)
		case "DescribeStacks":
			if describeFailure {
				w.WriteHeader(500)
				fmt.Fprint(w, `<ErrorResponse><Error><Type>Receiver</Type><Code>InternalFailure</Code><Message>Temporary synthetic failure</Message></Error></ErrorResponse>`)
				return
			}
			fmt.Fprint(w, `<DescribeStacksResponse xmlns="http://cloudformation.amazonaws.com/doc/2010-05-15/"><DescribeStacksResult><Stacks><member><StackName>MultiAgentReviewer</StackName><StackStatus>CREATE_COMPLETE</StackStatus><CreationTime>2026-10-16T00:00:00Z</CreationTime><Outputs><member><OutputKey>ManagementUrl</OutputKey><OutputValue>https://customer.example/</OutputValue></member><member><OutputKey>WebhookUrl</OutputKey><OutputValue>https://webhook.example/</OutputValue></member></Outputs></member></Stacks></DescribeStacksResult></DescribeStacksResponse>`)
		default:
			t.Errorf("renewal unexpectedly required %s", r.Form.Get("Action"))
			w.WriteHeader(400)
		}
	}))
	defer server.Close()
	t.Setenv("AWS_ACCESS_KEY_ID", "synthetic")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "synthetic")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("AWS_ENDPOINT_URL", server.URL)
	t.Setenv("MAR_INSTALL_EXECUTION", "")
	t.Setenv("AWS_MAX_ATTEMPTS", "1")
	start := time.Now()
	err := Run(context.Background(), Options{Account: "123456789012", Region: "us-east-1", AdminID: 77, ReleaseID: release, Installation: installation, Phase: "bootstrap", Token: strings.Repeat("d", 43), SetupToken: token, BundleSHA: strings.Repeat("c", 64), WorkerSHA: strings.Repeat("b", 64), Callback: Callback{RequestID: "setup-link-renewal"}})
	if err != nil {
		t.Fatal(err)
	}
	var progress struct{ Phase, Message string }
	if err := json.Unmarshal([]byte(values["/multi-agent-reviewer/setup/progress"]), &progress); err != nil {
		t.Fatal(err)
	}
	if progress.Phase != "connect_github" || strings.Contains(progress.Message, "stopped") {
		t.Fatalf("successful retry still reports failure: %+v", progress)
	}
	for _, phase := range []string{"connecting_github", "confirm_installation", "completing", "complete"} {
		values["/multi-agent-reviewer/setup/progress"] = `{"phase":"` + phase + `","message":"Retained progress","release":"` + release + `"}`
		if err := Run(context.Background(), Options{Account: "123456789012", Region: "us-east-1", AdminID: 77, ReleaseID: release, Installation: installation, Phase: "bootstrap", Token: strings.Repeat("d", 43), SetupToken: token, BundleSHA: strings.Repeat("c", 64), WorkerSHA: strings.Repeat("b", 64), Callback: Callback{RequestID: "setup-link-renewal"}}); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(values["/multi-agent-reviewer/setup/progress"]), &progress); err != nil {
			t.Fatal(err)
		}
		if progress.Phase != phase {
			t.Fatalf("renewal reset surviving %s progress: %+v", phase, progress)
		}
	}
	values["/multi-agent-reviewer/setup/progress"] = `{"phase":"failed","message":"Installation stopped","release":"` + release + `"}`
	values["/multi-agent-reviewer/setup/github-connected"] = `"` + release + `"`
	if err := Run(context.Background(), Options{Account: "123456789012", Region: "us-east-1", AdminID: 77, ReleaseID: release, Installation: installation, Phase: "bootstrap", Token: strings.Repeat("d", 43), SetupToken: token, BundleSHA: strings.Repeat("c", 64), WorkerSHA: strings.Repeat("b", 64), Callback: Callback{RequestID: "setup-link-renewal"}}); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(values["/multi-agent-reviewer/setup/progress"]), &progress); err != nil {
		t.Fatal(err)
	}
	if progress.Phase != "confirm_installation" {
		t.Fatalf("renewal lost completed GitHub setup: %+v", progress)
	}
	var attempt struct {
		Digest  string
		Expires int64
	}
	if err := json.Unmarshal([]byte(values["/multi-agent-reviewer/setup/attempt"]), &attempt); err != nil {
		t.Fatal(err)
	}
	if attempt.Expires < start.Add(23*time.Hour).Unix() {
		t.Fatal("renewal did not extend the setup link")
	}
	var result map[string]string
	json.Unmarshal([]byte(values["/multi-agent-reviewer/setup/bootstrap-result/setup-link-renewal"]), &result)
	if result["SetupURL"] != "https://customer.example/setup?token="+token {
		t.Fatal("renewal changed the original setup link")
	}
	if values["/multi-agent-reviewer/setup/identity"] != identity || values["/multi-agent-reviewer/setup/cache"] != cache || values["/multi-agent-reviewer/license/installation"] != installation || values["/multi-agent-reviewer/github-app/private-key"] != "synthetic-retained-credential" {
		t.Fatal("renewal replaced surviving approval, identity, cache or credentials")
	}
	approved := Options{Account: "123456789012", Region: "us-east-1", AdminID: 77, ReleaseID: release, Installation: installation, Phase: "bootstrap", Token: strings.Repeat("d", 43), SetupToken: token, BundleSHA: strings.Repeat("c", 64), WorkerSHA: strings.Repeat("b", 64), Callback: Callback{RequestID: "setup-link-renewal"}}
	retained := map[string]string{}
	for key, value := range values {
		if !strings.HasSuffix(key, "/progress") && !strings.HasSuffix(key, "/attempt") && !strings.Contains(key, "/bootstrap-result/") {
			retained[key] = value
		}
	}
	var logs bytes.Buffer
	originalLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(originalLogger) })
	for _, phase := range []string{"connect_github", "connecting_github", "confirm_installation", "completing", "complete"} {
		for _, failure := range []string{"seed_mismatch", "describe_unavailable", "progress_unavailable", "progress_invalid"} {
			t.Run(phase+"/"+failure, func(t *testing.T) {
				savedProgress := `{"phase":"` + phase + `","message":"Retained later progress","release":"` + release + `"}`
				if failure == "progress_invalid" {
					savedProgress = `{unreadable saved progress`
				}
				values["/multi-agent-reviewer/setup/progress"] = savedProgress
				opts := approved
				describeFailure = failure == "describe_unavailable"
				progressReadFailure = failure == "progress_unavailable"
				if failure == "seed_mismatch" || failure == "progress_unavailable" {
					opts.Installation = "8a9683eb-20a2-4004-8db1-6ce6e098f980"
				}
				logs.Reset()
				err := Run(context.Background(), opts)
				if err == nil {
					t.Fatal("failed renewal reported success")
				}
				if failure == "seed_mismatch" && !strings.Contains(err.Error(), "install?installation="+installation) {
					t.Fatalf("original identity recovery missing: %v", err)
				}
				if values["/multi-agent-reviewer/setup/progress"] != savedProgress {
					t.Fatalf("failed renewal overwrote later/unknown progress: %s", values["/multi-agent-reviewer/setup/progress"])
				}
				reason := "later_progress_preserved"
				if failure == "progress_unavailable" || failure == "progress_invalid" {
					reason = "progress_read_failed"
				}
				if !strings.Contains(logs.String(), `"level":"ERROR"`) || !strings.Contains(logs.String(), `"reason":"`+reason+`"`) || !strings.Contains(logs.String(), "Inspect") {
					t.Fatalf("failure lacked actionable progress-preservation log: %s", logs.String())
				}
				for key, value := range retained {
					if values[key] != value {
						t.Fatalf("failed renewal changed retained setup: %s", key)
					}
				}
				describeFailure, progressReadFailure = false, false
				if failure != "progress_invalid" {
					if err := Run(context.Background(), approved); err != nil {
						t.Fatal(err)
					}
					if values["/multi-agent-reviewer/setup/progress"] != savedProgress {
						t.Fatal("successful renewal after failure rolled progress back")
					}
				}
			})
		}
	}
	for _, phase := range []string{"missing", "downloading", "installing", "failed"} {
		t.Run("initial_failure/"+phase, func(t *testing.T) {
			values = map[string]string{
				"/multi-agent-reviewer/setup/identity":       identity,
				"/multi-agent-reviewer/license/installation": installation,
			}
			if phase != "missing" {
				values["/multi-agent-reviewer/setup/progress"] = `{"phase":"` + phase + `","release":"` + release + `"}`
			}
			opts := approved
			opts.Token = "invalid"
			if err := Run(context.Background(), opts); err == nil {
				t.Fatal("initial bootstrap failure reported success")
			}
			var progress struct{ Phase, Message string }
			if err := json.Unmarshal([]byte(values["/multi-agent-reviewer/setup/progress"]), &progress); err != nil {
				t.Fatal(err)
			}
			if progress.Phase != "failed" || !strings.Contains(progress.Message, "Installation stopped") {
				t.Fatalf("true bootstrap failure hidden: %+v", progress)
			}
			if values["/multi-agent-reviewer/setup/identity"] != identity || values["/multi-agent-reviewer/license/installation"] != installation {
				t.Fatal("initial failure changed approved identity")
			}
		})
	}

}

type releaseTransport func(*http.Request) (*http.Response, error)

func (f releaseTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestBootstrapReleasesArchiveBeforeDeploymentAndReclaimsStorageOnFailure(t *testing.T) {
	directory := t.TempDir()
	t.Setenv("TMPDIR", directory)
	var archive bytes.Buffer
	writer := tar.NewWriter(&archive)
	parameters := map[string]any{}
	for _, key := range []string{"ArtifactsBucket", "ImageRepositoryName", "GitHubAppId", "GitHubInstallationId"} {
		parameters[key] = map[string]string{"Type": "String"}
	}
	images := map[string]string{}
	for _, target := range install.Targets {
		images[target] = "ghcr.io/example/" + target + "@sha256:" + strings.Repeat("b", 64)
		parts := strings.Split(target, "-")
		for i, p := range parts {
			parts[i] = strings.ToUpper(p[:1]) + p[1:]
		}
		parameters[strings.Join(parts, "")+"Digest"] = map[string]string{"Type": "String"}
	}
	template, _ := json.Marshal(map[string]any{"Resources": map[string]any{"Endpoint": map[string]string{"Type": "AWS::Lambda::Function"}}, "Parameters": parameters})
	bundle := install.Bundle{Version: "v1.2.3", Images: images, AssetsTemplate: template, ApplicationTemplate: template}
	body, _ := json.Marshal(bundle)
	writer.WriteHeader(&tar.Header{Name: "release.json", Mode: 0600, Size: int64(len(body)), Typeflag: tar.TypeReg})
	writer.Write(body)
	writer.Close()
	sum := sha256.Sum256(archive.Bytes())
	checksum := hex.EncodeToString(sum[:])
	release := bundle.ID()
	installation := "c39b4041-1eb8-4811-9654-23ebd3e24a43"
	values := map[string]string{
		"/multi-agent-reviewer/setup/identity":       `{"admin":{"id":77,"login":"approved-admin","type":"User"},"release":"` + release + `"}`,
		"/multi-agent-reviewer/license/installation": installation,
	}
	attempted := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		target := r.Header.Get("X-Amz-Target")
		if strings.HasSuffix(target, ".GetParameter") || strings.HasSuffix(target, ".PutParameter") {
			var input struct{ Name, Value string }
			json.NewDecoder(r.Body).Decode(&input)
			w.Header().Set("Content-Type", "application/x-amz-json-1.1")
			if strings.HasSuffix(target, ".GetParameter") {
				v, ok := values[input.Name]
				if !ok {
					w.WriteHeader(400)
					fmt.Fprint(w, `{"__type":"ParameterNotFound"}`)
					return
				}
				json.NewEncoder(w).Encode(map[string]any{"Parameter": map[string]string{"Value": v}})
				return
			}
			if input.Name == "/multi-agent-reviewer/setup/attempt" {
				attempted = true
				archives, _ := filepath.Glob(filepath.Join(directory, "mar-browser-*", "bundle.tar"))
				if len(archives) != 0 {
					t.Errorf("large archive still occupies disk after extraction: %v", archives)
				}
				w.WriteHeader(400)
				fmt.Fprint(w, `{"__type":"AccessDeniedException"}`)
				return
			}
			values[input.Name] = input.Value
			fmt.Fprint(w, `{"Version":1}`)
			return
		}
		w.Header().Set("Content-Type", "text/xml")
		fmt.Fprint(w, `<GetCallerIdentityResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><GetCallerIdentityResult><Arn>arn:aws:iam::123456789012:role/customer-deployer</Arn><UserId>fake</UserId><Account>123456789012</Account></GetCallerIdentityResult></GetCallerIdentityResponse>`)
	}))
	defer server.Close()
	t.Setenv("AWS_ACCESS_KEY_ID", "synthetic")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "synthetic")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("AWS_ENDPOINT_URL", server.URL)
	t.Setenv("MAR_INSTALL_EXECUTION", "")
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	http.DefaultTransport = releaseTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "multiagentreviewer.com" {
			raw, _ := json.Marshal(downloadGrant{URL: "https://release.s3.amazonaws.com/bundle.tar", SHA256: checksum, Bytes: int64(archive.Len())})
			return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(raw)), Header: make(http.Header)}, nil
		}
		if r.URL.Host == "release.s3.amazonaws.com" {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(archive.Bytes())), Header: make(http.Header)}, nil
		}
		return original.RoundTrip(r)
	})
	err := Run(context.Background(), Options{Account: "123456789012", Region: "us-east-1", AdminID: 77, ReleaseID: release, Installation: installation, Phase: "bootstrap", Token: strings.Repeat("d", 43), SetupToken: strings.Repeat("s", 43), BundleSHA: checksum, WorkerSHA: strings.Repeat("b", 64)})
	if err == nil || !attempted {
		t.Fatalf("did not reach expected post-extraction failure: %v", err)
	}
	files, _ := filepath.Glob(filepath.Join(directory, "mar-browser-*"))
	if len(files) != 0 {
		t.Fatalf("failed bootstrap retained private archive/extraction: %v", files)
	}
	if values["/multi-agent-reviewer/license/installation"] != installation {
		t.Fatal("failure changed frozen identity")
	}
}

func TestDownloadAuthorizationFailuresClassifyHTTPStatus(t *testing.T) {
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusInternalServerError, http.StatusServiceUnavailable, http.StatusFound} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			token := strings.Repeat("d", 43)
			calls := 0
			http.DefaultTransport = releaseTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.URL.String() != vendorOrigin+"/api/installation-downloads/bundle" || r.Header.Get("Authorization") != "Bearer "+token {
					t.Fatal("unexpected authorization request")
				}
				return &http.Response{StatusCode: status, Header: http.Header{"Location": {"https://attacker.invalid/"}}, Body: io.NopCloser(strings.NewReader("secret-bearing upstream exception " + token))}, nil
			})
			err := downloadBundle(context.Background(), token, strings.Repeat("a", 64), filepath.Join(t.TempDir(), "bundle.tar"))
			if err == nil {
				t.Fatal("failed authorization accepted")
			}
			message := err.Error()
			recovery := strings.Contains(message, "invalid or expired")
			if recovery != (status == http.StatusUnauthorized) {
				t.Fatalf("wrong recovery for HTTP %d: %s", status, message)
			}
			if !strings.Contains(message, "Retry installation") {
				t.Fatal("download failure has no saved-installation retry path")
			}
			if !strings.Contains(message, fmt.Sprintf("HTTP %d", status)) {
				t.Fatal("status missing from error")
			}
			if calls != 1 || strings.Contains(message, token) || strings.Contains(message, "secret-bearing") || strings.Contains(message, "attacker.invalid") {
				t.Fatal("failure followed a redirect or leaked an upstream body")
			}
		})
	}
}
