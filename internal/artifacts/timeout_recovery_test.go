package artifacts

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// Exercise the SDK and the loopback HTTP boundary with the caller's context
// as the only upload deadline.
func TestVerifiedUploadHonorsCallerCancellationAndDeadline(t *testing.T) {
	for _, tc := range []struct {
		name      string
		failure   error
		diagnosis string
	}{
		{"cancel", context.Canceled, "caller_cancelled"},
		{"deadline", context.DeadlineExceeded, "caller_deadline"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLogs(t)
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			var requests atomic.Int32
			release := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if r.Method != http.MethodPut || r.Header.Get("If-None-Match") != "*" {
					t.Errorf("unexpected request: %s with If-None-Match %q", r.Method, r.Header.Get("If-None-Match"))
				}
				if _, err := io.Copy(io.Discard, r.Body); err != nil {
					t.Error(err)
				}
				if tc.failure == context.Canceled {
					cancel()
				}
				<-release
			}))
			defer func() {
				close(release)
				server.Close()
			}()
			client := s3.New(s3.Options{Region: "us-east-1", BaseEndpoint: aws.String(server.URL), UsePathStyle: true,
				Credentials: credentials.NewStaticCredentialsProvider("PRIVATE_ACCESS", "PRIVATE_SECRET", "PRIVATE_SESSION"), HTTPClient: server.Client()})
			body := []byte("PRIVATE_PAYLOAD")
			size, sum := HashBytes(body)
			err := PutVerified(ctx, &S3{Client: client}, "mar-test", "runs/abcdefghijklmnop/publish/0-0/result.json", bytes.NewReader(body), size, sum, "application/json")
			if !errors.Is(err, tc.failure) || requests.Load() != 1 {
				t.Fatalf("caller context was not honored: requests=%d err=%v", requests.Load(), err)
			}
			text := logs()
			for _, secret := range []string{"PRIVATE_ACCESS", "PRIVATE_SECRET", "PRIVATE_SESSION", "PRIVATE_PAYLOAD", "Authorization", "X-Amz-Signature"} {
				if strings.Contains(text, secret) {
					t.Fatalf("logs contain %s", secret)
				}
			}
			record := firstServiceRecord(t, text)
			phases := record["s3_phases"].(map[string]any)
			if phases["request_written"] == nil || record["deadline_cause"] != tc.diagnosis || record["upload_attempt"] != float64(1) {
				t.Fatalf("wrong upload deadline diagnosis: %v", record)
			}
			for _, phase := range []string{"auth_scheme", "credentials", "endpoint", "signing", "http_request"} {
				span, ok := phases[phase].(map[string]any)
				if !ok || span["started"] != float64(1) || span["completed"] != float64(1) {
					t.Fatalf("wrong SDK span count: %s %v", phase, span)
				}
			}
		})
	}
}

func firstServiceRecord(t *testing.T, text string) map[string]any {
	t.Helper()
	for _, line := range strings.Split(strings.TrimSpace(text), "\n") {
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatal(err)
		}
		if record["msg"] == "service_failure" {
			return record
		}
	}
	t.Fatal("missing service diagnostic")
	return nil
}

func TestS3CredentialStallIsDiagnosedBeforeHTTP(t *testing.T) {
	logs := captureLogs(t)
	var credentialRequests atomic.Int32
	credentialServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		credentialRequests.Add(1)
		<-r.Context().Done()
	}))
	defer credentialServer.Close()
	client := s3.New(s3.Options{Region: "us-east-1", BaseEndpoint: aws.String("http://127.0.0.1:1"), UsePathStyle: true, Credentials: aws.CredentialsProviderFunc(func(ctx context.Context) (aws.Credentials, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, credentialServer.URL, nil)
		if err != nil {
			return aws.Credentials{}, err
		}
		response, err := credentialServer.Client().Do(req)
		if response != nil {
			response.Body.Close()
		}
		return aws.Credentials{}, err
	})})
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	body := []byte("bytes")
	size, sum := HashBytes(body)
	err := (&S3{Client: client}).PutImmutable(ctx, "mar-test", "runs/abcdefghijklmnop/task.json", bytes.NewReader(body), size, sum, "application/json")
	if err == nil || credentialRequests.Load() != 1 {
		t.Fatalf("credential HTTP stall was not exercised: requests=%d err=%v", credentialRequests.Load(), err)
	}
	record := firstServiceRecord(t, logs())
	phases := record["s3_phases"].(map[string]any)
	if phases["credentials"] == nil || phases["request_written"] != nil || phases["connection_acquired"] != nil || record["s3_requests_written"] != float64(0) || record["deadline_cause"] != "caller_deadline" {
		t.Fatalf("credential stall diagnosis: %v", record)
	}
}
