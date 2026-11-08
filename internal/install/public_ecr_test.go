package install

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ecrpublic"
)

func TestPublicECRAuthenticationUsesCustomerCredentialsInUSEast1AndFailsClosed(t *testing.T) {
	for _, token := range []string{base64.StdEncoding.EncodeToString([]byte("AWS:secret")), "bad", base64.StdEncoding.EncodeToString([]byte("other:secret")), "denied"} {
		t.Run(token, func(t *testing.T) {
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if !strings.Contains(r.Header.Get("Authorization"), "customer/") || !strings.Contains(r.Header.Get("Authorization"), "/us-east-1/ecr-public/aws4_request") {
					t.Error("wrong credential scope")
				}
				w.Header().Set("Content-Type", "application/x-amz-json-1.1")
				if token == "denied" {
					w.WriteHeader(403)
					fmt.Fprint(w, `{"__type":"AccessDeniedException"}`)
					return
				}
				fmt.Fprintf(w, `{"authorizationData":{"authorizationToken":%q}}`, token)
			}))
			defer server.Close()
			// Config service endpoint injection still passes the production auth path.
			cfg := aws.Config{Region: "eu-west-1", Credentials: credentials.NewStaticCredentialsProvider("customer", "synthetic", ""), BaseEndpoint: aws.String(server.URL), ServiceOptions: []func(string, any){func(service string, options any) {
				if service == ecrpublic.ServiceID {
					options.(*ecrpublic.Options).BaseEndpoint = aws.String(server.URL)
				}
			}}}
			auth, err := publicECRAuthenticator(context.Background(), cfg)
			if calls != 1 {
				t.Fatalf("calls=%d", calls)
			}
			if strings.HasPrefix(token, "QVdT") {
				if err != nil {
					t.Fatal(err)
				}
				got, _ := auth.Authorization()
				if got.Username != "AWS" || got.Password != "secret" {
					t.Fatal("bad auth")
				}
			} else if err == nil || auth != nil {
				t.Fatal("anonymous or invalid auth accepted")
			}
		})
	}
}

// Exercise the actual pins entry point, stopping at a deliberate registry 404
// after authorization so this regression never downloads provider archives.
func TestNativePinsAuthenticateBeforeRegistryAndFailClosed(t *testing.T) {
	for _, mode := range []string{"authorized", "denied", "malformed", "missing-credentials", "missing-access-key", "missing-secret-key", "missing-session-token", "blank-access-key", "blank-secret-key", "blank-session-token", "bad-ca-bundle", "invalid-input", "invalid-input-missing-session", "canceled", "deadline", "canceled-missing-session", "deadline-missing-session"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			for _, key := range []string{"AWS_PROFILE", "AWS_DEFAULT_PROFILE", "AWS_ROLE_ARN", "AWS_ROLE_SESSION_NAME", "AWS_WEB_IDENTITY_TOKEN_FILE", "AWS_CONTAINER_CREDENTIALS_RELATIVE_URI", "AWS_CONTAINER_CREDENTIALS_FULL_URI", "AWS_SECURITY_TOKEN", "AWS_ENDPOINT_URL"} {
				t.Setenv(key, "")
			}
			// An accessible default profile must never supply the pins identity.
			awsDir := filepath.Join(dir, ".aws")
			if err := os.Mkdir(awsDir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(awsDir, "credentials"), []byte("[default]\naws_access_key_id = ambient-reader\naws_secret_access_key = ambient-secret\naws_session_token = ambient-session\n"), 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("HOME", dir)
			t.Setenv("AWS_CONFIG_FILE", filepath.Join(awsDir, "config"))
			t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(awsDir, "credentials"))
			t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
			t.Setenv("AWS_ACCESS_KEY_ID", "synthetic-reader")
			t.Setenv("AWS_SECRET_ACCESS_KEY", "synthetic-secret")
			t.Setenv("AWS_SESSION_TOKEN", "synthetic-session")
			t.Setenv("AWS_REGION", "eu-west-1")
			t.Setenv("AWS_MAX_ATTEMPTS", "1")
			if mode == "missing-credentials" || mode == "invalid-input-missing-session" || mode == "canceled-missing-session" || mode == "deadline-missing-session" {
				t.Setenv("AWS_ACCESS_KEY_ID", "")
				t.Setenv("AWS_SECRET_ACCESS_KEY", "")
				t.Setenv("AWS_SESSION_TOKEN", "")
			}
			for name, key := range map[string]string{"access-key": "AWS_ACCESS_KEY_ID", "secret-key": "AWS_SECRET_ACCESS_KEY", "session-token": "AWS_SESSION_TOKEN"} {
				if mode == "missing-"+name {
					t.Setenv(key, "")
				}
				if mode == "blank-"+name {
					t.Setenv(key, " \t\n")
				}
			}
			if mode == "bad-ca-bundle" {
				t.Setenv("AWS_CA_BUNDLE", filepath.Join(dir, "missing-explicit-ca.pem"))
			} else {
				t.Setenv("AWS_CA_BUNDLE", "")
			}
			var authCalls, registryCalls, manifestCalls atomic.Int32
			awsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				authCalls.Add(1)
				if !strings.Contains(r.Header.Get("Authorization"), "synthetic-reader/") || !strings.Contains(r.Header.Get("Authorization"), "/us-east-1/ecr-public/aws4_request") || r.Header.Get("X-Amz-Security-Token") != "synthetic-session" {
					t.Error("pins did not use the supplied reader session in us-east-1")
				}
				if r.Header.Get("X-Amz-Target") != "SpencerFrontendService.GetAuthorizationToken" {
					t.Error("unexpected AWS operation")
				}
				w.Header().Set("Content-Type", "application/x-amz-json-1.1")
				if mode == "denied" {
					w.WriteHeader(http.StatusForbidden)
					fmt.Fprint(w, `{"__type":"AccessDeniedException"}`)
					return
				}
				token := base64.StdEncoding.EncodeToString([]byte("AWS:synthetic-registry-token"))
				if mode == "malformed" {
					token = "invalid-base64"
				}
				fmt.Fprintf(w, `{"authorizationData":{"authorizationToken":%q}}`, token)
			}))
			defer awsServer.Close()
			t.Setenv("AWS_ENDPOINT_URL_ECR_PUBLIC", awsServer.URL)
			registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				registryCalls.Add(1)
				if authCalls.Load() != 1 {
					t.Error("registry contacted before reader authorization")
				}
				if r.URL.Path == "/v2/" {
					w.Header().Set("WWW-Authenticate", `Basic realm="local fixture"`)
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				user, password, ok := r.BasicAuth()
				if !ok || user != "AWS" || password != "synthetic-registry-token" {
					t.Error("registry read missing authorized ECR Public credentials")
				}
				manifestCalls.Add(1)
				w.WriteHeader(http.StatusNotFound)
			}))
			defer registry.Close()
			previous := registryTransport
			registryTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host != "public.ecr.aws" {
					return nil, errors.New("unexpected registry host")
				}
				r = r.Clone(r.Context())
				r.URL.Scheme, r.URL.Host = "http", strings.TrimPrefix(registry.URL, "http://")
				r.Host = r.URL.Host
				return http.DefaultTransport.RoundTrip(r)
			})
			t.Cleanup(func() { registryTransport = previous })
			bases := map[string]string{}
			for _, target := range Targets {
				bases[target] = "public.ecr.aws/example/mar/" + target + "@sha256:" + strings.Repeat("a", 64)
			}
			if strings.HasPrefix(mode, "invalid-input") {
				bases["codex"] = "public.ecr.aws/other/mar/codex@sha256:" + strings.Repeat("a", 64)
			}
			raw, err := json.Marshal(bases)
			if err != nil {
				t.Fatal(err)
			}
			file, out := filepath.Join(dir, "images.json"), filepath.Join(dir, "native-pins.json")
			if err := os.WriteFile(file, raw, 0600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if strings.HasPrefix(mode, "canceled") {
				cancel()
			}
			if strings.HasPrefix(mode, "deadline") {
				var deadlineCancel context.CancelFunc
				ctx, deadlineCancel = context.WithDeadline(ctx, time.Now().Add(-time.Second))
				defer deadlineCancel()
			}
			err = RunNativeEngineering(ctx, []string{"pins", "--images", file, "--out", out})
			if err == nil {
				t.Fatal("expected explicit failure, not native-pin success")
			}
			if _, statErr := os.Stat(out); !os.IsNotExist(statErr) {
				t.Fatal("failure created native-pins output")
			}
			switch mode {
			case "authorized":
				if authCalls.Load() != 1 || registryCalls.Load() == 0 || manifestCalls.Load() != 1 || !strings.Contains(err.Error(), "registry HTTP 404") {
					t.Fatalf("authorized pins did not reach authenticated registry boundary: %v", err)
				}
			case "denied", "malformed":
				var failure *Error
				if authCalls.Load() != 1 || registryCalls.Load() != 0 || !errors.As(err, &failure) || failure.Reason != "public_ecr_authorization_failed" {
					t.Fatalf("authorization did not fail closed: %v", err)
				}
			default:
				if authCalls.Load() != 0 || registryCalls.Load() != 0 {
					t.Fatal("invalid input, credentials or context reached network")
				}
				if strings.HasPrefix(mode, "invalid-input") && !strings.Contains(err.Error(), "canonical published base pins") {
					t.Fatalf("canonical validation must precede AWS auth: %v", err)
				}
				if mode == "bad-ca-bundle" || strings.HasPrefix(mode, "missing-") || strings.HasPrefix(mode, "blank-") || mode == "canceled-missing-session" || mode == "deadline-missing-session" {
					want := "aws_reader_session_required"
					if mode == "bad-ca-bundle" {
						want = "aws_config_unavailable"
					}
					var failure *Error
					if !errors.As(err, &failure) || failure.Reason != want {
						t.Fatalf("wrong credential failure: %v", err)
					}
				}
				if strings.HasPrefix(mode, "canceled") && !errors.Is(err, context.Canceled) || strings.HasPrefix(mode, "deadline") && !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("lost cancellation/deadline cause: %v", err)
				}
			}
		})
	}
}

// A separate process gives the SDK's cached proxy environment a fresh start.
// Refuse the official endpoint's CONNECT locally, before TLS or any AWS traffic;
// a shared-config redirect would instead leak the signed request to the trap.
func TestNativePinsIgnoreSharedAWSFiles(t *testing.T) {
	if dir := os.Getenv("MAR_TEST_PINS_SHARED_FILES"); dir != "" {
		var registryCalls atomic.Int32
		previous := registryTransport
		registryTransport = roundTripFunc(func(*http.Request) (*http.Response, error) {
			registryCalls.Add(1)
			return nil, errors.New("unexpected registry access")
		})
		defer func() { registryTransport = previous }()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		out := filepath.Join(dir, "native-pins.json")
		err := RunNativeEngineering(ctx, []string{"pins", "--images", filepath.Join(dir, "images.json"), "--out", out})
		var failure *Error
		if !errors.As(err, &failure) || failure.Reason != "public_ecr_authorization_failed" {
			t.Fatalf("expected bounded authorization failure at the official endpoint: %v", err)
		}
		if registryCalls.Load() != 0 {
			t.Fatal("failed authorization reached registry")
		}
		if _, err := os.Stat(out); !os.IsNotExist(err) {
			t.Fatal("failed authorization created pins output")
		}
		return
	}
	for _, mode := range []string{"endpoint", "ca-bundle", "invalid-config"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			var leakedRequests, officialRequests atomic.Int32
			trap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				leakedRequests.Add(1)
				w.WriteHeader(http.StatusForbidden)
			}))
			defer trap.Close()
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodConnect || r.Host != "api.ecr-public.us-east-1.amazonaws.com:443" {
					t.Error("pins attempted an unexpected authorization destination")
				} else {
					officialRequests.Add(1)
				}
				if r.Header.Get("Authorization") != "" || r.Header.Get("X-Amz-Security-Token") != "" {
					t.Error("proxy CONNECT exposed AWS credentials")
				}
				w.WriteHeader(http.StatusBadGateway)
			}))
			defer proxy.Close()
			awsDir := filepath.Join(dir, ".aws")
			if err := os.Mkdir(awsDir, 0700); err != nil {
				t.Fatal(err)
			}
			shared := "[default]\nendpoint_url = " + trap.URL + "\n"
			if mode == "ca-bundle" {
				shared = "[default]\nca_bundle = " + filepath.Join(dir, "missing-home-ca.pem") + "\n"
			}
			if mode == "invalid-config" {
				shared = "[default]\nretry_mode = invalid\n"
			}
			if err := os.WriteFile(filepath.Join(awsDir, "config"), []byte(shared), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(awsDir, "credentials"), []byte("[default]\naws_access_key_id = ambient-reader\naws_secret_access_key = ambient-secret\naws_session_token = ambient-session\n"), 0600); err != nil {
				t.Fatal(err)
			}
			bases := map[string]string{}
			for _, target := range Targets {
				bases[target] = "public.ecr.aws/example/mar/" + target + "@sha256:" + strings.Repeat("a", 64)
			}
			raw, err := json.Marshal(bases)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "images.json"), raw, 0600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestNativePinsIgnoreSharedAWSFiles$")
			cmd.Env = []string{
				"HOME=" + dir, "MAR_TEST_PINS_SHARED_FILES=" + dir,
				"AWS_ACCESS_KEY_ID=synthetic-reader", "AWS_SECRET_ACCESS_KEY=synthetic-secret", "AWS_SESSION_TOKEN=synthetic-session",
				"AWS_MAX_ATTEMPTS=1", "AWS_EC2_METADATA_DISABLED=true",
				"HTTP_PROXY=" + proxy.URL, "HTTPS_PROXY=" + proxy.URL, "NO_PROXY=127.0.0.1,localhost",
			}
			if output, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("pins subprocess: %v\n%s", err, output)
			}
			if officialRequests.Load() != 1 || leakedRequests.Load() != 0 {
				t.Fatalf("authorization destinations: official=%d redirected=%d", officialRequests.Load(), leakedRequests.Load())
			}
		})
	}
}
