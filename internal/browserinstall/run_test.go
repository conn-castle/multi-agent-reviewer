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
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/install"
)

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
	err := Run(context.Background(), Options{Account: "123456789012", Region: "us-east-1", AdminID: 99, AdminLogin: "other-admin", ReleaseID: strings.Repeat("a", 64), Phase: "complete"})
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
	}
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
	start := time.Now()
	err := Run(context.Background(), Options{Account: "123456789012", Region: "us-east-1", AdminID: 77, AdminLogin: "approved-admin", ReleaseID: release, Installation: installation, Phase: "bootstrap", Token: strings.Repeat("d", 43), SetupToken: token, BundleSHA: strings.Repeat("c", 64), WorkerSHA: strings.Repeat("b", 64), Callback: Callback{RequestID: "setup-link-renewal"}})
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
		if err := Run(context.Background(), Options{Account: "123456789012", Region: "us-east-1", AdminID: 77, AdminLogin: "approved-admin", ReleaseID: release, Installation: installation, Phase: "bootstrap", Token: strings.Repeat("d", 43), SetupToken: token, BundleSHA: strings.Repeat("c", 64), WorkerSHA: strings.Repeat("b", 64), Callback: Callback{RequestID: "setup-link-renewal"}}); err != nil {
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
	if err := Run(context.Background(), Options{Account: "123456789012", Region: "us-east-1", AdminID: 77, AdminLogin: "approved-admin", ReleaseID: release, Installation: installation, Phase: "bootstrap", Token: strings.Repeat("d", 43), SetupToken: token, BundleSHA: strings.Repeat("c", 64), WorkerSHA: strings.Repeat("b", 64), Callback: Callback{RequestID: "setup-link-renewal"}}); err != nil {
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
	err := Run(context.Background(), Options{Account: "123456789012", Region: "us-east-1", AdminID: 77, AdminLogin: "approved-admin", ReleaseID: release, Installation: installation, Phase: "bootstrap", Token: strings.Repeat("d", 43), SetupToken: strings.Repeat("s", 43), BundleSHA: checksum, WorkerSHA: strings.Repeat("b", 64)})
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
