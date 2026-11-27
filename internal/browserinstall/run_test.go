package browserinstall

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/install"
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
	template, _ := json.Marshal(map[string]any{"Resources": map[string]any{"Endpoint": map[string]string{"Type": "AWS::Lambda::Function"}}, "Parameters": parameters, "Outputs": map[string]any{"ReleaseID": map[string]any{"Value": map[string]string{"Ref": "ReleaseID"}}}})
	bundle := install.Bundle{Schema: strings.Repeat("a", 64), NativeWorkerSHA: strings.Repeat("b", 64), NativeTools: install.EmbeddedNativeRecipe(), NativeRecipe: install.EmbeddedNativeRecipe().ID(), PreparedImages: map[string]string{}, Version: "v1.2.3", Images: images, AssetsTemplate: template, ApplicationTemplate: template, BootstrapTemplate: template, LifecycleTemplate: template}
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
	err := Run(context.Background(), Options{Account: "123456789012", Region: "us-east-1", AdminID: 77, ReleaseID: release, Installation: installation, Phase: "bootstrap", Token: strings.Repeat("d", 43), SetupToken: strings.Repeat("s", 43), ReleaseSHA: checksum, WorkerSHA: strings.Repeat("b", 64), CacheBucket: "control-cache"})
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
	err = Run(context.Background(), Options{Account: "123456789012", Region: "us-east-1", AdminID: 77, ReleaseID: release, Installation: installation, Phase: "bootstrap", Token: strings.Repeat("d", 43), SetupToken: strings.Repeat("s", 43), ReleaseSHA: checksum, WorkerSHA: strings.Repeat("b", 64), CacheBucket: "control-cache"})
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
	err = Run(context.Background(), Options{Account: "123456789012", Region: "us-east-1", AdminID: 77, ReleaseID: release, Installation: installation, Phase: "bootstrap", Token: strings.Repeat("d", 43), SetupToken: strings.Repeat("s", 43), ReleaseSHA: checksum, WorkerSHA: strings.Repeat("b", 64), CacheBucket: "control-cache"})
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
		opts := Options{Account: "123456789012", Region: "us-east-1", AdminID: 77, ReleaseID: release, Installation: installation, Phase: "bootstrap", Token: strings.Repeat("d", 43), SetupToken: strings.Repeat("s", 43), ReleaseSHA: checksum, WorkerSHA: bundle.NativeWorkerSHA, CacheBucket: "control-cache", Callback: Callback{RequestID: "request-id"}, LogLevel: "WARN"}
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
