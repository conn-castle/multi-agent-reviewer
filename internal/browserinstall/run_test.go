package browserinstall

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"hash/crc32"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/conn-castle/multi-agent-reviewer/internal/awsbody"
	"github.com/conn-castle/multi-agent-reviewer/internal/install"
	"github.com/conn-castle/multi-agent-reviewer/internal/lifecycle"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

func TestAWSBootstrapResolvesAdministratorByIDBeforeSavingApproval(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
		accept     bool
	}{
		{"renamed personal account", `{"id":77,"login":"renamed-admin","type":"User"}`, 200, true},
		{"wrong ID", `{"id":88,"login":"renamed-admin","type":"User"}`, 200, false},
		{"organization", `{"id":77,"login":"org","type":"Organization"}`, 200, false},
		{"bot", `{"id":77,"login":"bot","type":"Bot"}`, 200, false},
		{"bad login", `{"id":77,"login":"not/a/user","type":"User"}`, 200, false},
		{"malformed", `{`, 200, false}, {"expired", `{}`, 401, false}, {"unavailable", `{}`, 503, false}, {"rate limited", `{}`, 429, false}, {"redirect", `{}`, 302, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			release := strings.Repeat("a", 64)
			installation := "c39b4041-1eb8-4811-9654-23ebd3e24a43"
			values := map[string]string{}
			var mu sync.Mutex
			const authorization = "/multi-agent-reviewer/setup/download-authorization"
			renewal := fmt.Sprintf(`{"token":%q,"installation_id":%q,"release_id":%q,"expires_at":%d}`, strings.Repeat("n", 43), installation, release, time.Now().Add(8*time.Hour).Unix())
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				target := r.Header.Get("X-Amz-Target")
				if strings.HasSuffix(target, ".GetParameter") {
					w.Header().Set("Content-Type", "application/x-amz-json-1.1")
					w.WriteHeader(400)
					fmt.Fprint(w, `{"__type":"ParameterNotFound"}`)
					return
				}
				if strings.HasSuffix(target, ".PutParameter") {
					var in struct {
						Name, Value string
						Overwrite   bool
					}
					json.NewDecoder(r.Body).Decode(&in)
					w.Header().Set("Content-Type", "application/x-amz-json-1.1")
					if strings.Contains(in.Name, "/license/") && !strings.Contains(in.Name, "/setup-link/") {
						w.WriteHeader(400)
						fmt.Fprint(w, `{"__type":"AccessDeniedException"}`)
						return
					}
					if _, exists := values[in.Name]; exists && !in.Overwrite {
						w.WriteHeader(400)
						fmt.Fprint(w, `{"__type":"ParameterAlreadyExists"}`)
						return
					}
					values[in.Name] = in.Value
					fmt.Fprint(w, `{"Version":1}`)
					return
				}
				r.ParseForm()
				w.Header().Set("Content-Type", "text/xml")
				if r.Form.Get("Action") == "DescribeStacks" {
					w.WriteHeader(400)
					fmt.Fprint(w, `<ErrorResponse><Error><Code>ValidationError</Code><Message>Stack does not exist</Message></Error></ErrorResponse>`)
					return
				}
				fmt.Fprint(w, `<GetCallerIdentityResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><GetCallerIdentityResult><Arn>arn:aws:iam::123456789012:role/customer</Arn><UserId>fake</UserId><Account>123456789012</Account></GetCallerIdentityResult></GetCallerIdentityResponse>`)
			}))
			defer server.Close()
			t.Setenv("AWS_ACCESS_KEY_ID", "synthetic")
			t.Setenv("AWS_SECRET_ACCESS_KEY", "synthetic")
			t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
			t.Setenv("AWS_ENDPOINT_URL", server.URL)
			t.Setenv("AWS_MAX_ATTEMPTS", "1")
			t.Setenv("MAR_INSTALL_EXECUTION", "")
			original := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = original })
			calls := 0
			http.DefaultTransport = releaseTransport(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host != "multiagentreviewer.com" {
					if r.URL.Host == "api.github.com" {
						t.Fatal("unauthenticated GitHub fallback")
					}
					return original.RoundTrip(r)
				}
				calls++
				if r.URL.Path != "/api/installation-downloads/profile" || r.Method != "POST" || r.Header.Get("Authorization") != "Bearer "+strings.Repeat("d", 43) {
					t.Fatal("unexpected profile boundary")
				}
				var request map[string]any
				json.NewDecoder(r.Body).Decode(&request)
				if request["admin_id"] != float64(77) || request["installation_id"] != installation || request["release_id"] != release || len(request) != 5 || request["connection_hash"] == nil {
					t.Fatal("wrong profile binding")
				}
				body := tc.body
				if tc.status == 200 && body != "{" {
					var profile map[string]any
					json.Unmarshal([]byte(body), &profile)
					profile["installation_id"] = installation
					profile["release_id"] = release
					profile["expires_at"] = time.Now().Add(time.Hour).Unix()
					raw, _ := json.Marshal(profile)
					body = string(raw)
					// An owner-approved renewal is published while this older
					// token's verification is in flight.
					mu.Lock()
					values[authorization] = renewal
					mu.Unlock()
				}
				return &http.Response{StatusCode: tc.status, Header: http.Header{"Location": {"https://attacker.invalid"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			err := Run(context.Background(), Options{Account: "123456789012", Region: "us-east-1", AdminID: 77, ReleaseID: release, Installation: installation, Token: strings.Repeat("d", 43), Phase: "bootstrap", CacheBucket: "control-cache"})
			if err == nil || calls != 1 {
				t.Fatalf("expected one bounded call and fixture stop: %v calls=%d", err, calls)
			}
			mu.Lock()
			defer mu.Unlock()
			_, saved := values["/multi-agent-reviewer/setup/identity"]
			if saved != tc.accept {
				t.Fatalf("identity acceptance=%v want=%v", saved, tc.accept)
			}
			if tc.accept && values[authorization] != renewal {
				t.Fatalf("verification replaced the renewed grant: %s", values[authorization])
			}
			if !tc.accept {
				var progress struct{ Phase string }
				json.Unmarshal([]byte(values["/multi-agent-reviewer/setup/progress"]), &progress)
				if progress.Phase != "failed" {
					t.Fatalf("failure before identity invisible: %+v", values)
				}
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
			json.NewEncoder(w).Encode(map[string]any{"Parameter": map[string]any{"Name": request["Name"], "Value": `{"account":"123456789012","region":"us-east-1","admin":{"id":77,"login":"approved-admin","type":"User"},"release":"` + strings.Repeat("a", 64) + `"}`}})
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
	err := Run(context.Background(), Options{Account: "123456789012", Region: "us-east-1", AdminID: 99, ReleaseID: strings.Repeat("a", 64), Phase: "complete", CacheBucket: "control-cache"})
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
	identity := `{"account":"123456789012","region":"us-east-1","admin":{"id":77,"login":"approved-admin","type":"User"},"release":"` + release + `"}`
	cache := `{"InstallerInterface":5,"Bucket":"control-cache","Release":"` + release + `","WorkerSHA":"` + strings.Repeat("b", 64) + `","WorkerKey":"worker","ManifestKey":"release.json","ReleaseSHA":"` + strings.Repeat("c", 64) + `"}`
	values := map[string]string{
		"/multi-agent-reviewer/setup/identity":         identity,
		"/multi-agent-reviewer/setup/control":          `{"installation":"` + installation + `","release":"` + release + `"}`,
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
	err := Run(context.Background(), Options{Account: "123456789012", Region: "us-east-1", AdminID: 77, ReleaseID: release, Installation: installation, Phase: "bootstrap", Token: strings.Repeat("d", 43), SetupToken: token, ReleaseSHA: strings.Repeat("c", 64), WorkerSHA: strings.Repeat("b", 64), CacheBucket: "control-cache", Callback: Callback{RequestID: "setup-link-renewal"}})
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
		if err := Run(context.Background(), Options{Account: "123456789012", Region: "us-east-1", AdminID: 77, ReleaseID: release, Installation: installation, Phase: "bootstrap", Token: strings.Repeat("d", 43), SetupToken: token, ReleaseSHA: strings.Repeat("c", 64), WorkerSHA: strings.Repeat("b", 64), CacheBucket: "control-cache", Callback: Callback{RequestID: "setup-link-renewal"}}); err != nil {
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
	if err := Run(context.Background(), Options{Account: "123456789012", Region: "us-east-1", AdminID: 77, ReleaseID: release, Installation: installation, Phase: "bootstrap", Token: strings.Repeat("d", 43), SetupToken: token, ReleaseSHA: strings.Repeat("c", 64), WorkerSHA: strings.Repeat("b", 64), CacheBucket: "control-cache", Callback: Callback{RequestID: "setup-link-renewal"}}); err != nil {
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
	// A bootstrap retry may reuse cache and identity but
	// cannot revive even an expired setup attempt through the worker.
	originalAttempt := values["/multi-agent-reviewer/setup/attempt"]
	expiredAttempt := fmt.Sprintf(`{"digest":%q,"expires":1}`, attempt.Digest)
	values["/multi-agent-reviewer/setup/attempt"] = expiredAttempt
	// A hard-stopped build cannot run Go's deferred failure handler. The
	// workflow records paused; a successful cached Resume must repair that
	// status while retaining completed GitHub setup and the original approval.
	values["/multi-agent-reviewer/setup/progress"] = `{"phase":"paused","message":"Build stopped; resume setup","release":"` + release + `"}`
	if err := Run(context.Background(), Options{Account: "123456789012", Region: "us-east-1", AdminID: 77, ReleaseID: release, Installation: installation, Phase: "bootstrap", Token: strings.Repeat("d", 43), SetupToken: token, ReleaseSHA: strings.Repeat("c", 64), WorkerSHA: strings.Repeat("b", 64), CacheBucket: "control-cache", Callback: Callback{RequestID: "resume-frozen"}}); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(values["/multi-agent-reviewer/setup/progress"]), &progress); err != nil {
		t.Fatal(err)
	}
	if progress.Phase != "confirm_installation" {
		t.Fatalf("successful Resume left stale paused status or lost completed GitHub setup: %+v", progress)
	}
	if values["/multi-agent-reviewer/setup/attempt"] != expiredAttempt {
		t.Fatal("public cache resume renewed expired 24-hour setup authority")
	}
	values["/multi-agent-reviewer/setup/attempt"] = originalAttempt
	approved := Options{Account: "123456789012", Region: "us-east-1", AdminID: 77, ReleaseID: release, Installation: installation, Phase: "bootstrap", Token: strings.Repeat("d", 43), SetupToken: token, ReleaseSHA: strings.Repeat("c", 64), WorkerSHA: strings.Repeat("b", 64), CacheBucket: "control-cache", Callback: Callback{RequestID: "setup-link-renewal"}}
	for _, old := range []string{
		strings.Replace(cache, `"InstallerInterface":5,`, "", 1),
		strings.Replace(cache, `"InstallerInterface":5`, `"InstallerInterface":4`, 1),
		strings.TrimSuffix(cache, "}") + `,"BundleKey":"historical/bundle.tar"}`,
	} {
		values["/multi-agent-reviewer/setup/cache"] = old
		err := Run(context.Background(), approved)
		if err == nil || !strings.Contains(err.Error(), "unsupported saved installation cache") {
			t.Fatalf("old cache silently adopted: %v", err)
		}
		if values["/multi-agent-reviewer/setup/cache"] != old || values["/multi-agent-reviewer/setup/identity"] != identity {
			t.Fatal("unsupported saved state was rewritten")
		}
	}
	values["/multi-agent-reviewer/setup/cache"] = cache
	retained := map[string]string{}
	for key, value := range values {
		if !strings.HasSuffix(key, "/progress") && !strings.HasSuffix(key, "/attempt") && !strings.Contains(key, "/bootstrap-result/") && !strings.HasSuffix(key, "/bootstrap-outcome") {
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
	for _, phase := range []string{"missing", "waiting_github", "downloading", "installing", "failed"} {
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

func TestBootstrapCachesOnlyMetadataAndResumesWithoutVendorDownload(t *testing.T) {
	directory := t.TempDir()
	t.Setenv("TMPDIR", directory)
	parameters := map[string]any{"LogLevel": map[string]string{"Type": "String", "Default": "INFO"}}
	for _, key := range []string{"ArtifactsBucket", "ImageRepositoryName", "GitHubAppId", "GitHubInstallationId", "CatalogURL"} {
		parameters[key] = map[string]string{"Type": "String"}
	}
	parameters["ReleaseID"] = map[string]string{"Type": "String", "AllowedPattern": "[a-f0-9]{64}"}
	images := map[string]string{}
	for _, target := range install.Targets {
		images[target] = "public.ecr.aws/example/mar/" + target + "@sha256:" + strings.Repeat("b", 64)
		parts := strings.Split(target, "-")
		for i, p := range parts {
			parts[i] = strings.ToUpper(p[:1]) + p[1:]
		}
		parameters[strings.Join(parts, "")+"Digest"] = map[string]string{"Type": "String"}
	}
	lambdaCode, archives := lambdaFixture(parameters)
	template, _ := json.Marshal(map[string]any{"Resources": map[string]any{"Endpoint": map[string]string{"Type": "AWS::Lambda::Function"}}, "Parameters": parameters, "Outputs": map[string]any{"ReleaseID": map[string]any{"Value": map[string]string{"Ref": "ReleaseID"}}}})
	bundle := install.Bundle{Schema: strings.Repeat("a", 64), NativeWorkerSHA: strings.Repeat("b", 64), NativeTools: install.EmbeddedNativeRecipe(), NativeRecipe: install.EmbeddedNativeRecipe().ID(), PreparedImages: map[string]string{}, Version: "v1.2.3", Images: images, LambdaCode: lambdaCode, AssetsTemplate: template, ApplicationTemplate: template, BootstrapTemplate: template, LifecycleTemplate: template}
	for _, p := range install.NativeTargets {
		bundle.PreparedImages[p] = "sha256:" + strings.Repeat("a", 64)
	}
	body, _ := json.Marshal(bundle)
	sum := sha256.Sum256(body)
	checksum := hex.EncodeToString(sum[:])
	release := bundle.ID()
	installation := "c39b4041-1eb8-4811-9654-23ebd3e24a43"
	values := map[string]string{
		"/multi-agent-reviewer/setup/identity":       `{"account":"123456789012","region":"us-east-1","admin":{"id":77,"login":"approved-admin","type":"User"},"release":"` + release + `"}`,
		"/multi-agent-reviewer/license/installation": installation,
	}
	attempted := false
	allowAttempt, deploy := false, false
	const repository = "123456789012.dkr.ecr.us-east-1.amazonaws.com"
	created := map[string]map[string]string{}
	uploads, cachedGets, downloads := 0, 0, 0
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
			if input.Name == "/multi-agent-reviewer/setup/attempt" && !allowAttempt {
				attempted = true
				manifests, _ := filepath.Glob(filepath.Join(directory, "mar-browser-*", "release.json"))
				if len(manifests) != 1 {
					t.Errorf("expected verified metadata before saving setup checkpoint, got %v", manifests)
				} else if raw, err := os.ReadFile(manifests[0]); err != nil || !bytes.Equal(raw, body) {
					t.Error("setup checkpoint preceded verified release metadata")
				}
				w.WriteHeader(400)
				fmt.Fprint(w, `{"__type":"AccessDeniedException"}`)
				return
			}
			values[input.Name] = input.Value
			fmt.Fprint(w, `{"Version":1}`)
			return
		}
		if target == "AmazonEC2ContainerRegistry_V20150921.GetAuthorizationToken" {
			w.Header().Set("Content-Type", "application/x-amz-json-1.1")
			fmt.Fprintf(w, `{"authorizationData":[{"authorizationToken":%q}]}`, base64.StdEncoding.EncodeToString([]byte("AWS:fixture")))
			return
		}
		if r.Method == "PUT" {
			uploads++
			io.Copy(io.Discard, r.Body)
			w.WriteHeader(200)
			return
		}
		if r.URL.Path == "/2016-08-19/account-settings" {
			w.Header().Set("Content-Type", "application/json")
			available := 0
			if deploy {
				available = 10
			}
			fmt.Fprintf(w, `{"AccountLimit":{"UnreservedConcurrentExecutions":%d}}`, available)
			return
		}
		if r.Method == "GET" {
			cachedGets++
			w.Write(body)
			return
		}
		_ = r.ParseForm()
		name := r.Form.Get("StackName")
		switch r.Form.Get("Action") {
		case "CreateStack":
			if !deploy {
				t.Errorf("unexpected CreateStack for %s", name)
				http.Error(w, "unexpected stack creation", http.StatusBadRequest)
				return
			}
			params := map[string]string{}
			for i := 1; ; i++ {
				key := r.Form.Get(fmt.Sprintf("Parameters.member.%d.ParameterKey", i))
				if key == "" {
					break
				}
				params[key] = r.Form.Get(fmt.Sprintf("Parameters.member.%d.ParameterValue", i))
			}
			created[name] = params
			fmt.Fprint(w, "<CreateStackResponse><CreateStackResult/></CreateStackResponse>")
			return
		case "DescribeStacks":
			w.Header().Set("Content-Type", "text/xml")
			if params := created[name]; params != nil {
				outputs := map[string]string{"ReleaseID": params["ReleaseID"]}
				switch name {
				case "MarAssets":
					outputs["Bucket"], outputs["RepositoryName"], outputs["RepositoryUri"] = "assets-bucket", "images", repository+"/images"
				case "MultiAgentReviewer":
					outputs["ManagementUrl"], outputs["WebhookUrl"], outputs["InstallPhase"] = "https://dashboard.example", "https://webhook.example", "bootstrap"
				}
				fmt.Fprintf(w, `<DescribeStacksResponse><DescribeStacksResult><Stacks><member><StackName>%s</StackName><StackId>arn:aws:cloudformation:us-east-1:123456789012:stack/%s/id</StackId><StackStatus>CREATE_COMPLETE</StackStatus><Tags><member><Key>mar:managed-by</Key><Value>mar</Value></member></Tags><Parameters><member><ParameterKey>ReleaseID</ParameterKey><ParameterValue>%s</ParameterValue></member>`, name, name, params["ReleaseID"])
				if name == "MultiAgentReviewerLifecycle" {
					fmt.Fprint(w, "<member><ParameterKey>CatalogURL</ParameterKey><ParameterValue>https://multiagentreviewer.com/api/releases</ParameterValue></member>")
				}
				fmt.Fprint(w, "</Parameters><Outputs>")
				for key, value := range outputs {
					fmt.Fprintf(w, "<member><OutputKey>%s</OutputKey><OutputValue>%s</OutputValue></member>", key, value)
				}
				fmt.Fprint(w, "</Outputs></member></Stacks></DescribeStacksResult></DescribeStacksResponse>")
				return
			}
			w.WriteHeader(400)
			fmt.Fprint(w, `<ErrorResponse><Error><Code>ValidationError</Code><Message>Stack does not exist</Message></Error></ErrorResponse>`)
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
	t.Setenv("AWS_ENDPOINT_URL_ECR", server.URL)
	t.Setenv("AWS_ENDPOINT_URL_ECR_PUBLIC", server.URL)
	t.Setenv("MAR_INSTALL_EXECUTION", "")
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	http.DefaultTransport = releaseTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "multiagentreviewer.com" {
			downloads++
			raw, _ := json.Marshal(downloadGrant{URL: "https://release.s3.amazonaws.com/release.json", SHA256: checksum, Bytes: int64(len(body))})
			return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(raw)), Header: make(http.Header)}, nil
		}
		if r.URL.Host == "release.s3.amazonaws.com" {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(body)), Header: make(http.Header)}, nil
		}
		return original.RoundTrip(r)
	})
	err := Run(context.Background(), Options{LambdaArchives: archives, Account: "123456789012", Region: "us-east-1", AdminID: 77, ReleaseID: release, Installation: installation, Phase: "bootstrap", Token: strings.Repeat("d", 43), SetupToken: strings.Repeat("s", 43), ReleaseSHA: checksum, WorkerSHA: strings.Repeat("b", 64), CacheBucket: "control-cache"})
	if uploads != 2 {
		t.Fatalf("worker and manifest not cached before endpoint deployment: uploads=%d", uploads)
	}
	var early Cache
	if json.Unmarshal([]byte(values["/multi-agent-reviewer/setup/cache"]), &early) != nil || early.ReleaseSHA != checksum || early.ManifestKey == "" || early.InstallerInterface != 5 {
		t.Fatal("early verified cache missing")
	}
	if err == nil || !attempted {
		t.Fatalf("first bootstrap did not reach the expected checkpoint failure: %v", err)
	}
	attempted = false
	err = Run(context.Background(), Options{LambdaArchives: archives, Account: "123456789012", Region: "us-east-1", AdminID: 77, ReleaseID: release, Installation: installation, Phase: "bootstrap", Token: strings.Repeat("d", 43), SetupToken: strings.Repeat("s", 43), ReleaseSHA: checksum, WorkerSHA: strings.Repeat("b", 64), CacheBucket: "control-cache"})
	if cachedGets != 1 || downloads != 1 || uploads != 2 {
		t.Fatalf("pre-app cache resume redownloaded or replaced material: cachegets=%d downloads=%d uploads=%d", cachedGets, downloads, uploads)
	}
	if err == nil || !attempted {
		t.Fatalf("did not reach expected post-metadata checkpoint failure: %v", err)
	}
	files, _ := filepath.Glob(filepath.Join(directory, "mar-browser-*"))
	if len(files) != 0 {
		t.Fatalf("failed bootstrap retained temporary release metadata: %v", files)
	}
	if values["/multi-agent-reviewer/license/installation"] != installation {
		t.Fatal("failure changed frozen identity")
	}
	allowAttempt = true
	t.Setenv("MAR_INSTALL_EXECUTION", "arn:aws:states:us-east-1:123456789012:execution:MultiAgentReviewerInstaller:bootstrap-request-id")
	err = Run(context.Background(), Options{LambdaArchives: archives, Account: "123456789012", Region: "us-east-1", AdminID: 77, ReleaseID: release, Installation: installation, Phase: "bootstrap", Token: strings.Repeat("d", 43), SetupToken: strings.Repeat("s", 43), ReleaseSHA: checksum, WorkerSHA: strings.Repeat("b", 64), CacheBucket: "control-cache"})
	if err == nil || !strings.Contains(err.Error(), "10 available") {
		t.Fatalf("fixture did not reach quota rejection: %v", err)
	}
	authored := values["/multi-agent-reviewer/setup/progress"]
	if !strings.Contains(authored, "10 available unreserved Lambda concurrency slots") {
		t.Fatal("worker lost quota guidance")
	}
	command := exec.CommandContext(context.Background(), "python3", "-B", "-c", `
import json,os,sys
sys.path.insert(0,'assets')
from start_test import Controls
os.environ['MAR_LOG_LEVEL']='WARN'
progress=json.load(sys.stdin)
fixture=Controls();fixture.setUp()
try:
    os.environ['MAR_RELEASE_ID']=progress['release']
    fixture.event['ResourceProperties']['Release']=progress['release']
    fixture.create();mod=fixture.modules['preflight']
    mod.write('progress',progress,True)
    result=mod.handler({'operation':'failure','state':{'phase':'bootstrap','execution':progress['execution']}},None)
    assert result['status']=='paused'
    print(json.dumps(mod.read('progress')))
finally:
    fixture.doCleanups()
`)
	command.Stdin = strings.NewReader(authored)
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("actual workflow failure handler: %v %s", err, output)
	}
	var before, after map[string]any
	json.Unmarshal([]byte(authored), &before)
	if json.Unmarshal(output, &after) != nil || before["message"] != after["message"] {
		t.Fatalf("workflow overwrote authored quota guidance: %s", output)
	}

	t.Run("seeds both new stacks with the configured log level", func(t *testing.T) {
		// A saved installation can already have all immutable images in ECR.
		registry := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v2/" {
				w.WriteHeader(http.StatusOK)
				return
			}
			target, ok := strings.CutPrefix(r.URL.Path, "/v2/images/manifests/"+bundle.Version+"-")
			if !ok || r.Method != http.MethodHead || bundle.DeploymentDigest(target) == "" {
				t.Errorf("unexpected registry request: %s %s", r.Method, r.URL.Path)
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Docker-Content-Digest", bundle.DeploymentDigest(target))
			w.Header().Set("Content-Type", "application/vnd.docker.distribution.manifest.v2+json")
			w.Header().Set("Content-Length", "2")
			w.WriteHeader(http.StatusOK)
		}))
		defer registry.Close()
		transport := remote.DefaultTransport.(*http.Transport)
		proxy, dialTLS, dial := transport.Proxy, transport.DialTLSContext, transport.DialContext
		transport.CloseIdleConnections()
		t.Cleanup(func() {
			transport.CloseIdleConnections()
			transport.Proxy, transport.DialTLSContext, transport.DialContext = proxy, dialTLS, dial
		})
		transport.Proxy = nil
		transport.DialContext = func(_ context.Context, _, address string) (net.Conn, error) {
			return nil, fmt.Errorf("unexpected plaintext registry connection to %s", address)
		}
		transport.DialTLSContext = func(ctx context.Context, network, address string) (net.Conn, error) {
			if address != repository+":443" {
				return nil, fmt.Errorf("unexpected registry host %s", address)
			}
			dialer := tls.Dialer{Config: registry.Client().Transport.(*http.Transport).TLSClientConfig}
			return dialer.DialContext(ctx, network, registry.Listener.Addr().String())
		}
		deploy = true
		values["/multi-agent-reviewer/setup/control"] = `{"installation":"` + installation + `","release":"` + release + `"}`
		opts := Options{LambdaArchives: archives, Account: "123456789012", Region: "us-east-1", AdminID: 77, ReleaseID: release, Installation: installation, Phase: "bootstrap", Token: strings.Repeat("d", 43), SetupToken: strings.Repeat("s", 43), ReleaseSHA: checksum, WorkerSHA: bundle.NativeWorkerSHA, CacheBucket: "control-cache", Callback: Callback{RequestID: "request-id"}, LogLevel: "WARN"}
		if err := Run(context.Background(), opts); err != nil {
			t.Fatalf("bootstrap: %v", err)
		}
		for _, name := range []string{"MultiAgentReviewer", "MultiAgentReviewerLifecycle"} {
			if got := created[name]["LogLevel"]; got != "WARN" {
				t.Errorf("CreateStack for %s sent LogLevel %q, want WARN", name, got)
			}
		}
		if value, ok := created["MarAssets"]["LogLevel"]; ok {
			t.Errorf("MarAssets CreateStack unexpectedly sent LogLevel %q", value)
		}
	})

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
				if r.URL.String() != vendorOrigin+"/api/installation-downloads/release" || r.Header.Get("Authorization") != "Bearer "+token {
					t.Fatal("unexpected authorization request")
				}
				return &http.Response{StatusCode: status, Header: http.Header{"Location": {"https://attacker.invalid/"}}, Body: io.NopCloser(strings.NewReader("secret-bearing upstream exception " + token))}, nil
			})
			err := downloadRelease(context.Background(), token, strings.Repeat("a", 64), filepath.Join(t.TempDir(), "release.json"))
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

func TestCleanupInstallerRoleUsesSignedDeleteRolePolicyAndHandlesErrors(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		body     string
		useIAM   bool
		wantWarn string
	}{
		{"deleted", http.StatusOK, `<DeleteRolePolicyResponse/>`, true, ""},
		{"already absent", http.StatusNotFound, `<ErrorResponse><Error><Code>NoSuchEntity</Code><Message>Policy not found</Message></Error></ErrorResponse>`, false, ""},
		{"access denied", http.StatusForbidden, `<ErrorResponse><Error><Code>AccessDenied</Code><Message>SECRET_CREDENTIAL_DETAIL</Message></Error></ErrorResponse>`, false, `"reason":"iam_rejected","http_status":403,"error_code":"AccessDenied"`},
		{"unavailable is not retried", http.StatusServiceUnavailable, `<ErrorResponse><Error><Code>ServiceUnavailable</Code></Error></ErrorResponse>`, false, `"reason":"iam_rejected","http_status":503,"error_code":"ServiceUnavailable"`},
		{"connection dropped", 0, "", false, `"reason":"transport_failed","error_type":"*url.Error"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var path, authHeader, roleName, policyName, action, version string
			var calls int
			iamServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				path = r.URL.Path
				authHeader = r.Header.Get("Authorization")
				_ = r.ParseForm()
				action = r.Form.Get("Action")
				roleName = r.Form.Get("RoleName")
				policyName = r.Form.Get("PolicyName")
				version = r.Form.Get("Version")
				if tc.status == 0 {
					panic(http.ErrAbortHandler)
				}
				w.Header().Set("Content-Type", "text/xml")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer iamServer.Close()

			if tc.useIAM {
				t.Setenv("AWS_ENDPOINT_URL_IAM", " "+iamServer.URL+"/iam ")
				t.Setenv("AWS_ENDPOINT_URL", "http://127.0.0.1:1")
			} else {
				t.Setenv("AWS_ENDPOINT_URL_IAM", " ")
				t.Setenv("AWS_ENDPOINT_URL", iamServer.URL+"/iam/")
			}
			var logs bytes.Buffer
			origLogger := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(origLogger) })

			cfg, err := awsbody.LoadConfig(context.Background(), config.WithRegion("us-west-2"), config.WithHTTPClient(iamServer.Client()),
				config.WithCredentialsProvider(credentials.NewStaticCredentialsProvider("synthetic", "synthetic", "")))
			if err != nil {
				t.Fatal(err)
			}
			cleanupInstallerRole(context.Background(), cfg)
			iamServer.Close() // Wait for the handler even when it dropped the connection.
			if calls != 1 || path != "/iam/" {
				t.Fatalf("calls = %d to %q, want 1 to /iam/; logs %s", calls, path, logs.String())
			}
			if action != "DeleteRolePolicy" || roleName != "MultiAgentReviewerInstallation" || policyName != "CustomerInstallation" || version != "2010-05-08" {
				t.Fatalf("unexpected IAM params: action=%q role=%q policy=%q version=%q", action, roleName, policyName, version)
			}
			if !strings.Contains(authHeader, "/us-east-1/iam/aws4_request") {
				t.Fatalf("IAM request not SigV4 signed for us-east-1/iam: %q", authHeader)
			}
			if tc.wantWarn != "" {
				if !strings.Contains(logs.String(), `"level":"WARN"`) || !strings.Contains(logs.String(), tc.wantWarn) {
					t.Fatalf("expected sanitized WARN log, got %s", logs.String())
				}
				if strings.Contains(logs.String(), "SECRET_CREDENTIAL_DETAIL") {
					t.Fatalf("raw XML error leaked into log: %s", logs.String())
				}
			} else if strings.Contains(logs.String(), `"level":"WARN"`) || strings.Contains(logs.String(), `"level":"ERROR"`) {
				t.Fatalf("unexpected warning/error log: %s", logs.String())
			}
		})
	}
}

func TestCompletePhaseDeletesInstallerPolicyAfterProgressAndKeepsCompleteOnCleanupFailure(t *testing.T) {
	for _, tc := range []struct {
		name           string
		deleteStatus   int
		deleteBody     string
		progressFail   bool
		wantRunErr     bool
		wantDeleteCall bool
		wantPhase      string
	}{
		{"deletes policy after complete", http.StatusOK, `<DeleteRolePolicyResponse/>`, false, false, true, "complete"},
		{"keeps complete on delete failure", http.StatusForbidden, `<ErrorResponse><Error><Code>AccessDenied</Code></Error></ErrorResponse>`, false, false, true, "complete"},
		{"skips delete when complete progress write fails", http.StatusOK, `<DeleteRolePolicyResponse/>`, true, true, false, "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parameters := map[string]any{"ReleaseID": map[string]string{"Type": "String", "AllowedPattern": "[a-f0-9]{64}"}}
			for _, key := range []string{"ArtifactsBucket", "ImageRepositoryName", "GitHubAppId", "GitHubInstallationId", "CatalogURL"} {
				parameters[key] = map[string]string{"Type": "String"}
			}
			bundle := install.Bundle{Schema: strings.Repeat("a", 64), Version: "v1.2.3", Images: map[string]string{}, PreparedImages: map[string]string{}, NativeWorkerSHA: strings.Repeat("b", 64), NativeTools: install.EmbeddedNativeRecipe(), NativeRecipe: install.EmbeddedNativeRecipe().ID()}
			for _, target := range install.Targets {
				bundle.Images[target] = "public.ecr.aws/example/mar/" + target + "@sha256:" + strings.Repeat("a", 64)
				parts := strings.Split(target, "-")
				for i, p := range parts {
					parts[i] = strings.ToUpper(p[:1]) + p[1:]
				}
				parameters[strings.Join(parts, "")+"Digest"] = map[string]string{"Type": "String"}
			}
			for _, target := range install.NativeTargets {
				bundle.PreparedImages[target] = "sha256:" + strings.Repeat("a", 64)
			}
			lambdaCode, archives := lambdaFixture(parameters)
			bundle.LambdaCode = lambdaCode
			tmpl, _ := json.Marshal(map[string]any{"Parameters": parameters, "Outputs": map[string]any{"ReleaseID": map[string]any{"Value": map[string]string{"Ref": "ReleaseID"}}}, "Resources": map[string]any{"Endpoint": map[string]string{"Type": "AWS::Lambda::Function"}}})
			bundle.AssetsTemplate, bundle.ApplicationTemplate, bundle.BootstrapTemplate, bundle.LifecycleTemplate = tmpl, tmpl, tmpl, tmpl
			rawBundle, _ := json.Marshal(bundle)
			release := bundle.ID()
			sum := sha256.Sum256(rawBundle)
			checksum := hex.EncodeToString(sum[:])
			installation := "c39b4041-1eb8-4811-9654-23ebd3e24a43"
			cacheJSON, _ := json.Marshal(Cache{InstallerInterface: 5, Bucket: "control-cache", Release: release, WorkerKey: "worker", ManifestKey: "release.json", WorkerSHA: bundle.NativeWorkerSHA, ReleaseSHA: checksum})
			lifecycleJSON, _ := json.Marshal(lifecycleOutput{URL: "https://lifecycle123.lambda-url.us-east-1.on.aws/", Table: "MultiAgentReviewerLifecycle", Cache: "cache", Key: "key", ControllerDigest: strings.Repeat("c", 64), Replay: "replay"})
			rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
			if err != nil {
				t.Fatal(err)
			}
			privateKey := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(rsaKey)}))
			values := map[string]string{
				"/multi-agent-reviewer/setup/identity":                     `{"account":"123456789012","region":"us-east-1","admin":{"id":77,"login":"approved-admin","type":"User"},"release":"` + release + `"}`,
				"/multi-agent-reviewer/setup/cache":                        string(cacheJSON),
				"/multi-agent-reviewer/setup/selection":                    `{"id":9,"login":"approved-org","type":"Organization"}`,
				"/multi-agent-reviewer/setup/github-connected":             `"` + release + `"`,
				"/multi-agent-reviewer/setup/complete":                     `"` + release + `"`,
				"/multi-agent-reviewer/lifecycle/outputs":                  string(lifecycleJSON),
				"/multi-agent-reviewer/management/oauth":                   `{"client_id":"client","client_secret":"synthetic","owner":{"id":77,"login":"approved-admin","type":"User"},"generation":"` + strings.Repeat("g", 43) + `"}`,
				"/multi-agent-reviewer/management/outputs":                 `{"url":"https://dashboard123.lambda-url.us-east-1.on.aws"}`,
				"/multi-agent-reviewer/license/installation":               installation,
				"/multi-agent-reviewer/license/setup-link/" + installation: strings.Repeat("p", 43),
				"/multi-agent-reviewer/license/key/attempt-1":              strings.Repeat("k", 43),
				"/multi-agent-reviewer/github-app/private-key":             privateKey,
				"/multi-agent-reviewer/github-app/webhook-secret":          "synthetic",
			}
			stateBytes, _ := json.Marshal(lifecycle.State{
				AdmissionEpoch: 1,
				Revision:       1,
				AdmissionOpen:  true,
				WritersOpen:    true,
				Binding: lifecycle.Binding{
					OwnerLogin:       "approved-admin",
					ControllerDigest: strings.Repeat("c", 64),
					AppTable:         "auth-table",
					ReplayFunction:   "replay",
					Account:          "123456789012",
					Region:           "us-east-1",
					OwnerID:          77,
					AppID:            123,
					InstallationID:   456,
					AppStack:         "arn:aws:cloudformation:us-east-1:123456789012:stack/MultiAgentReviewer/fixture",
					AssetsStack:      "arn:aws:cloudformation:us-east-1:123456789012:stack/MarAssets/fixture",
					AppRevision:      "2026-11-11T00:00:00Z",
					AssetsRevision:   "2026-11-11T00:00:00Z",
					Origin:           "https://lifecycle123.lambda-url.us-east-1.on.aws",
					ManagementOrigin: "https://dashboard123.lambda-url.us-east-1.on.aws",
					WebhookOrigin:    "https://webhook.example",
					Installed:        release,
					Version:          "v1.2.3",
					Schema:           "verified-schema",
				},
			})
			dynamoItems := map[string]map[string]map[string]any{
				"MultiAgentReviewerLifecycle": {
					"control": {
						"pk":   map[string]any{"S": "control"},
						"sk":   map[string]any{"S": "control"},
						"data": map[string]any{"S": string(stateBytes)},
					},
				},
				"auth-table": {
					"licensing|state": {
						"pk":   map[string]any{"S": "licensing"},
						"sk":   map[string]any{"S": "state"},
						"data": map[string]any{"S": fmt.Sprintf(`{"license":{"Installation":%q,"Connection":"connected","AccountID":"00000000-0000-4000-8000-000000000001","KeyAttempt":"attempt-1","Use":"commercial","Status":"trial_not_started"}}`, installation)},
					},
				},
			}
			writeDynamo := func(w http.ResponseWriter, payload any) {
				b, _ := json.Marshal(payload)
				w.Header().Set("Content-Type", "application/x-amz-json-1.0")
				w.Header().Set("X-Amz-Crc32", strconv.FormatUint(uint64(crc32.ChecksumIEEE(b)), 10))
				_, _ = w.Write(b)
			}
			var mu sync.Mutex
			events := []string{}
			failCompleteWrite := tc.progressFail
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				target := r.Header.Get("X-Amz-Target")
				if strings.HasPrefix(target, "AmazonSSM.") {
					w.Header().Set("Content-Type", "application/x-amz-json-1.1")
					var req struct {
						Name, Value string
						Names       []string
						Overwrite   bool
					}
					_ = json.NewDecoder(r.Body).Decode(&req)
					switch {
					case strings.HasSuffix(target, ".GetParameter"):
						v, ok := values[req.Name]
						if !ok {
							w.WriteHeader(400)
							fmt.Fprint(w, `{"__type":"ParameterNotFound"}`)
							return
						}
						_ = json.NewEncoder(w).Encode(map[string]any{"Parameter": map[string]any{"Name": req.Name, "Value": v, "Type": "SecureString"}})
					case strings.HasSuffix(target, ".GetParameters"):
						params := []map[string]string{}
						for _, name := range req.Names {
							if v, ok := values[name]; ok {
								params = append(params, map[string]string{"Name": name, "Value": v})
							}
						}
						_ = json.NewEncoder(w).Encode(map[string]any{"Parameters": params})
					case strings.HasSuffix(target, ".GetParametersByPath"):
						fmt.Fprint(w, `{"Parameters":[]}`)
					case strings.HasSuffix(target, ".PutParameter"):
						if req.Name == "/multi-agent-reviewer/setup/progress" {
							var p struct{ Phase string }
							_ = json.Unmarshal([]byte(req.Value), &p)
							events = append(events, "progress:"+p.Phase)
							if p.Phase == "complete" && failCompleteWrite {
								failCompleteWrite = false
								w.WriteHeader(400)
								fmt.Fprint(w, `{"__type":"AccessDeniedException"}`)
								return
							}
						}
						values[req.Name] = req.Value
						fmt.Fprint(w, `{"Version":1}`)
					}
					return
				}
				if strings.HasPrefix(target, "DynamoDB_") {
					switch {
					case strings.HasSuffix(target, ".GetItem"):
						var req struct {
							TableName string
							Key       map[string]map[string]string
						}
						_ = json.NewDecoder(r.Body).Decode(&req)
						table := dynamoItems[req.TableName]
						key := req.Key["pk"]["S"] + "|" + req.Key["sk"]["S"]
						if req.TableName == "MultiAgentReviewerLifecycle" && req.Key["sk"]["S"] == "control" {
							key = "control"
						}
						if item, ok := table[key]; ok {
							writeDynamo(w, map[string]any{"Item": item})
							return
						}
						writeDynamo(w, map[string]any{})
					case strings.HasSuffix(target, ".PutItem"):
						var req struct {
							TableName string
							Item      map[string]map[string]any
						}
						_ = json.NewDecoder(r.Body).Decode(&req)
						if dynamoItems[req.TableName] == nil {
							dynamoItems[req.TableName] = map[string]map[string]any{}
						}
						pk, _ := req.Item["pk"]["S"].(string)
						sk, _ := req.Item["sk"]["S"].(string)
						stored := make(map[string]any, len(req.Item))
						for k, v := range req.Item {
							stored[k] = v
						}
						dynamoItems[req.TableName][pk+"|"+sk] = stored
						writeDynamo(w, map[string]any{})
					case strings.HasSuffix(target, ".DeleteItem"):
						var req struct {
							TableName string
							Key       map[string]map[string]string
						}
						_ = json.NewDecoder(r.Body).Decode(&req)
						if table := dynamoItems[req.TableName]; table != nil {
							key := req.Key["pk"]["S"] + "|" + req.Key["sk"]["S"]
							if old, ok := table[key]; ok {
								delete(table, key)
								writeDynamo(w, map[string]any{"Attributes": old})
								return
							}
						}
						writeDynamo(w, map[string]any{})
					default:
						writeDynamo(w, map[string]any{})
					}
					return
				}
				if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/release.json") {
					_, _ = w.Write(rawBundle)
					return
				}
				_ = r.ParseForm()
				w.Header().Set("Content-Type", "text/xml")
				switch r.Form.Get("Action") {
				case "GetCallerIdentity":
					fmt.Fprint(w, `<GetCallerIdentityResponse><GetCallerIdentityResult><Account>123456789012</Account><Arn>arn:aws:iam::123456789012:role/MultiAgentReviewerInstallation</Arn><UserId>fixture</UserId></GetCallerIdentityResult></GetCallerIdentityResponse>`)
				case "GetTemplate":
					fmt.Fprint(w, `<GetTemplateResponse><GetTemplateResult><TemplateBody>{"Resources":{"Endpoint":{"Type":"AWS::Lambda::Function"}}}</TemplateBody></GetTemplateResult></GetTemplateResponse>`)
				case "ListStackResources":
					fmt.Fprint(w, `<ListStackResourcesResponse><ListStackResourcesResult><StackResourceSummaries><member><LogicalResourceId>Endpoint</LogicalResourceId><ResourceType>AWS::Lambda::Function</ResourceType><PhysicalResourceId>retained-function</PhysicalResourceId></member></StackResourceSummaries></ListStackResourcesResult></ListStackResourcesResponse>`)
				case "DescribeStacks":
					name := r.Form.Get("StackName")
					if name == "MarAssets" || strings.Contains(name, "/MarAssets/") {
						fmt.Fprintf(w, `<DescribeStacksResponse><DescribeStacksResult><Stacks><member><StackName>MarAssets</StackName><StackId>arn:aws:cloudformation:us-east-1:123456789012:stack/MarAssets/fixture</StackId><StackStatus>CREATE_COMPLETE</StackStatus><CreationTime>2026-11-11T00:00:00Z</CreationTime><Outputs><member><OutputKey>Bucket</OutputKey><OutputValue>bucket</OutputValue></member><member><OutputKey>RepositoryName</OutputKey><OutputValue>images</OutputValue></member></Outputs><Tags><member><Key>mar:managed-by</Key><Value>mar</Value></member></Tags><Parameters><member><ParameterKey>ReleaseID</ParameterKey><ParameterValue>%s</ParameterValue></member></Parameters></member></Stacks></DescribeStacksResult></DescribeStacksResponse>`, release)
						return
					}
					if name == "MultiAgentReviewerLifecycle" || strings.Contains(name, "/MultiAgentReviewerLifecycle/") {
						fmt.Fprintf(w, `<DescribeStacksResponse><DescribeStacksResult><Stacks><member><StackName>MultiAgentReviewerLifecycle</StackName><StackId>arn:aws:cloudformation:us-east-1:123456789012:stack/MultiAgentReviewerLifecycle/fixture</StackId><StackStatus>CREATE_COMPLETE</StackStatus><CreationTime>2026-11-11T00:00:00Z</CreationTime><Tags><member><Key>mar:managed-by</Key><Value>mar</Value></member></Tags><Parameters><member><ParameterKey>ReleaseID</ParameterKey><ParameterValue>%s</ParameterValue></member><member><ParameterKey>ImageRepositoryName</ParameterKey><ParameterValue>images</ParameterValue></member><member><ParameterKey>ControllerDigest</ParameterKey><ParameterValue>%s</ParameterValue></member><member><ParameterKey>CatalogURL</ParameterKey><ParameterValue>https://multiagentreviewer.com/api/releases</ParameterValue></member></Parameters><Outputs><member><OutputKey>ReleaseID</OutputKey><OutputValue>%s</OutputValue></member><member><OutputKey>LifecycleTable</OutputKey><OutputValue>MultiAgentReviewerLifecycle</OutputValue></member><member><OutputKey>LifecycleCache</OutputKey><OutputValue>cache</OutputValue></member><member><OutputKey>LifecycleKey</OutputKey><OutputValue>key</OutputValue></member></Outputs></member></Stacks></DescribeStacksResult></DescribeStacksResponse>`, release, strings.Repeat("c", 64), release)
						return
					}
					fmt.Fprintf(w, `<DescribeStacksResponse><DescribeStacksResult><Stacks><member><StackName>MultiAgentReviewer</StackName><StackId>arn:aws:cloudformation:us-east-1:123456789012:stack/MultiAgentReviewer/fixture</StackId><StackStatus>UPDATE_COMPLETE</StackStatus><CreationTime>2026-11-11T00:00:00Z</CreationTime><Tags><member><Key>mar:managed-by</Key><Value>mar</Value></member></Tags><Parameters><member><ParameterKey>ReleaseID</ParameterKey><ParameterValue>%s</ParameterValue></member><member><ParameterKey>ArtifactsBucket</ParameterKey><ParameterValue>bucket</ParameterValue></member><member><ParameterKey>ImageRepositoryName</ParameterKey><ParameterValue>images</ParameterValue></member><member><ParameterKey>GitHubAppId</ParameterKey><ParameterValue>123</ParameterValue></member><member><ParameterKey>GitHubInstallationId</ParameterKey><ParameterValue>456</ParameterValue></member></Parameters><Outputs><member><OutputKey>ManagementAuthTable</OutputKey><OutputValue>auth-table</OutputValue></member><member><OutputKey>InstallPhase</OutputKey><OutputValue>complete</OutputValue></member><member><OutputKey>ManagementUrl</OutputKey><OutputValue>https://dashboard123.lambda-url.us-east-1.on.aws/</OutputValue></member><member><OutputKey>WebhookUrl</OutputKey><OutputValue>https://webhook.example/</OutputValue></member></Outputs></member></Stacks></DescribeStacksResult></DescribeStacksResponse>`, release)
				case "DeleteRolePolicy":
					events = append(events, "DeleteRolePolicy")
					w.WriteHeader(tc.deleteStatus)
					_, _ = io.WriteString(w, tc.deleteBody)
				default:
					t.Errorf("unexpected AWS action: %s", r.Form.Get("Action"))
					w.WriteHeader(400)
				}
			}))
			defer server.Close()
			t.Setenv("AWS_ACCESS_KEY_ID", "synthetic")
			t.Setenv("AWS_SECRET_ACCESS_KEY", "synthetic")
			t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
			t.Setenv("AWS_ENDPOINT_URL", server.URL)
			t.Setenv("AWS_ENDPOINT_URL_IAM", server.URL)
			t.Setenv("AWS_MAX_ATTEMPTS", "1")
			t.Setenv("MAR_INSTALL_EXECUTION", "")
			original := http.DefaultTransport
			t.Cleanup(func() { http.DefaultTransport = original })
			http.DefaultTransport = releaseTransport(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "multiagentreviewer.com" {
					hdr := http.Header{"Cache-Control": {"no-store"}}
					if strings.HasSuffix(r.URL.Path, "/api/license") {
						return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"account_id":"00000000-0000-4000-8000-000000000001","use":"commercial","status":"trial_not_started"}`)), Header: hdr}, nil
					}
					if strings.HasSuffix(r.URL.Path, "/api/license/connect/setup") {
						return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"account_id":"00000000-0000-4000-8000-000000000001","api_token":"` + strings.Repeat("t", 43) + `"}`)), Header: hdr}, nil
					}
					if strings.HasSuffix(r.URL.Path, "/api/license/installation") {
						return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"accepted":true}`)), Header: hdr}, nil
					}
					if strings.HasSuffix(r.URL.Path, "/api/releases") {
						return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"protocol":"mar-lifecycle/1","releases":[]}`)), Header: hdr}, nil
					}
				}
				if r.URL.Host == "api.github.com" {
					switch {
					case r.URL.Path == "/app/installations/456":
						return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"id":456,"app_id":123,"account":{"id":9,"login":"approved-org","type":"Organization"},"repository_selection":"selected","permissions":{"checks":"write","contents":"read","metadata":"read","pull_requests":"write"}}`)), Header: make(http.Header)}, nil
					case r.URL.Path == "/app/installations/456/access_tokens":
						return &http.Response{StatusCode: 201, Body: io.NopCloser(strings.NewReader(`{"token":"ghs_synthetic"}`)), Header: make(http.Header)}, nil
					case r.URL.Path == "/installation/repositories":
						return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"total_count":1,"repositories":[{"id":1,"full_name":"approved-org/repo"}]}`)), Header: make(http.Header)}, nil
					}
				}
				return original.RoundTrip(r)
			})
			err = Run(context.Background(), Options{LambdaArchives: archives, Account: "123456789012", Region: "us-east-1", AdminID: 77, ReleaseID: release, Installation: installation, Phase: "complete", CacheBucket: "control-cache"})
			if (err != nil) != tc.wantRunErr {
				t.Fatalf("Run err = %v, wantErr = %v", err, tc.wantRunErr)
			}
			mu.Lock()
			defer mu.Unlock()
			var progress struct{ Phase string }
			_ = json.Unmarshal([]byte(values["/multi-agent-reviewer/setup/progress"]), &progress)
			if progress.Phase != tc.wantPhase {
				t.Fatalf("saved phase = %q, want %q", progress.Phase, tc.wantPhase)
			}
			deleteIdx, completeIdx := -1, -1
			for i, ev := range events {
				if ev == "progress:complete" {
					completeIdx = i
				}
				if ev == "DeleteRolePolicy" {
					deleteIdx = i
				}
			}
			if (deleteIdx != -1) != tc.wantDeleteCall {
				t.Fatalf("DeleteRolePolicy called = %v, want %v (events=%v)", deleteIdx != -1, tc.wantDeleteCall, events)
			}
			if tc.wantDeleteCall && (completeIdx == -1 || deleteIdx <= completeIdx) {
				t.Fatalf("DeleteRolePolicy must run strictly after progress:complete, events=%v", events)
			}
		})
	}
}

// lambdaFixture declares the Lambda package parameters in a release template
// and returns the packages a worker would carry with their release pins.
func lambdaFixture(parameters map[string]any) (map[string]install.CodeIdentity, install.LambdaArchives) {
	pins, archives := map[string]install.CodeIdentity{}, install.LambdaArchives{}
	for _, name := range install.LambdaPackages {
		archives[name] = []byte(name)
		pins[name] = install.IdentifyCode(archives[name])
	}
	for _, name := range []string{"ManagementCode", "WebhookCode", "ReviewStatusCode", "ReviewRecorderCode"} {
		parameters[name] = map[string]string{"Type": "String"}
	}
	return pins, archives
}
