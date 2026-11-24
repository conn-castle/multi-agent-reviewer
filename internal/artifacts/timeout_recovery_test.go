package artifacts

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// Exercise the real SDK's cancellation/error wrapping and signed HTTP requests.
// Only the loopback service is faulted; no fake Store supplies timeout errors.
type timeoutS3 struct {
	mu                sync.Mutex
	objects           map[string][]byte
	puts, lists, gets int
	mode              string
	release           chan struct{}
	seen              chan struct{}
}

func newTimeoutS3(t *testing.T, mode string) (*timeoutS3, *S3) {
	t.Helper()
	f := &timeoutS3{mode: mode, objects: make(map[string][]byte), release: make(chan struct{}), seen: make(chan struct{}, 1)}
	server := httptest.NewServer(http.HandlerFunc(f.serve))
	transport := &http.Transport{Proxy: nil}
	t.Cleanup(func() { close(f.release); transport.CloseIdleConnections(); server.Close() })
	client := s3.New(s3.Options{Region: "us-east-1", BaseEndpoint: aws.String(server.URL), UsePathStyle: true,
		Credentials: credentials.NewStaticCredentialsProvider("PRIVATE_ACCESS", "PRIVATE_SECRET", "PRIVATE_SESSION"), HTTPClient: &http.Client{Transport: transport}})
	return f, &S3{Client: client}
}
func (f *timeoutS3) wait(r *http.Request) {
	select {
	case <-r.Context().Done():
	case <-f.release:
	}
}
func (f *timeoutS3) serve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("x-amz-request-id", "test-request")
	deny := func() {
		w.WriteHeader(403)
		io.WriteString(w, "<Error><Code>AccessDenied</Code><Message>PRIVATE_RESPONSE</Message></Error>")
	}
	if r.Method == http.MethodPut {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return
		}
		f.mu.Lock()
		f.puts++
		n := f.puts
		if r.Header.Get("If-None-Match") != "*" {
			f.mu.Unlock()
			w.WriteHeader(400)
			return
		}
		_, exists := f.objects[r.URL.Path]
		mode := f.mode
		if mode != "denied" && mode != "absent" && mode != "exhausted" && mode != "cancel" && mode != "budget" && !exists {
			f.objects[r.URL.Path] = append([]byte(nil), body...)
			if mode == "corrupt" {
				f.objects[r.URL.Path] = []byte("different")
			}
		}
		if mode == "absent" && n > 1 {
			f.objects[r.URL.Path] = append([]byte(nil), body...)
		}
		f.mu.Unlock()
		select {
		case f.seen <- struct{}{}:
		default:
		}
		if mode == "denied" {
			deny()
			return
		}
		if mode == "exhausted" || mode == "cancel" || mode == "budget" || n == 1 && mode != "healthy" {
			f.wait(r)
			return
		}
		if exists {
			w.WriteHeader(412)
			io.WriteString(w, "<Error><Code>PreconditionFailed</Code></Error>")
		}
		return
	}
	f.mu.Lock()
	body, exists := f.objects[r.URL.Path]
	body = append([]byte(nil), body...)
	if r.URL.Query().Get("list-type") == "2" {
		f.lists++
		n := f.lists
		mode := f.mode
		// The SDK requests a bucket path for LIST and an object path for GET.
		key := r.URL.Query().Get("prefix")
		_, exists = f.objects["/mar-test/"+key]
		f.mu.Unlock()
		if mode == "list-denied" {
			deny()
			return
		}
		if mode == "list-timeout" && n == 1 {
			f.wait(r)
			return
		}
		io.WriteString(w, `<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">`)
		if exists {
			fmt.Fprintf(w, "<Contents><Key>%s</Key></Contents>", key)
		}
		io.WriteString(w, "</ListBucketResult>")
		return
	}
	f.gets++
	n := f.gets
	mode := f.mode
	f.mu.Unlock()
	if mode == "read-denied" {
		deny()
		return
	}
	if mode == "read-timeout" && n == 1 {
		f.wait(r)
		return
	}
	if !exists {
		w.WriteHeader(404)
		io.WriteString(w, "<Error><Code>NoSuchKey</Code></Error>")
		return
	}
	w.Write(body)
}
func (f *timeoutS3) counts() (int, int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.puts, f.lists, f.gets
}

func TestBoundedVerifiedUploadHTTPFaults(t *testing.T) {
	// Each attempt bound both ends a deliberate stall and limits the following
	// real loopback reconciliation. Under loaded -race CI, 100ms let an unfaulted
	// probe expire, turning "committed" into the "list-timeout" path.
	const attemptTimeout = time.Second
	for _, tc := range []struct {
		mode       string
		puts, gets int
		success    bool
	}{
		{"healthy", 1, 0, true}, {"absent", 2, 0, true}, {"committed", 1, 1, true},
		{"list-timeout", 2, 1, true}, {"read-timeout", 2, 2, true},
		{"denied", 1, 0, false}, {"list-denied", 1, 0, false}, {"read-denied", 1, 1, false},
		{"corrupt", 1, 1, false}, {"exhausted", 3, 0, false},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			logs := captureLogs(t)
			f, store := newTimeoutS3(t, tc.mode)
			body := []byte("PRIVATE_PAYLOAD")
			size, sum := HashBytes(body)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			key := "runs/abcdefghijklmnop/timing/attempt/task.json"
			err := PutVerifiedWithAttemptTimeout(ctx, store, "mar-test", key, bytes.NewReader(body), size, sum, "application/json", attemptTimeout)
			puts, lists, gets := f.counts()
			if (err == nil) != tc.success || puts != tc.puts || gets != tc.gets {
				t.Fatalf("puts=%d lists=%d gets=%d err=%v", puts, lists, gets, err)
			}
			if tc.mode == "corrupt" && !errors.Is(err, ErrIntegrity) {
				t.Fatalf("lost integrity failure: %v", err)
			}
			if tc.success {
				f.mu.Lock()
				equal := bytes.Equal(f.objects["/mar-test/"+key], body)
				f.mu.Unlock()
				if !equal {
					t.Fatal("wrong or missing immutable bytes")
				}
			}
			if tc.mode == "exhausted" && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("lost deadline: %v", err)
			}
			text := logs()
			for _, secret := range []string{"PRIVATE_ACCESS", "PRIVATE_SECRET", "PRIVATE_SESSION", "PRIVATE_RESPONSE", "PRIVATE_PAYLOAD", "Authorization", "X-Amz-Signature"} {
				if strings.Contains(text, secret) {
					t.Fatalf("logs contain %s", secret)
				}
			}
			if tc.mode == "committed" || tc.mode == "exhausted" {
				record := firstServiceRecord(t, text)
				phases := record["s3_phases"].(map[string]any)
				for _, phase := range []string{"auth_scheme", "credentials", "endpoint", "signing", "connection_acquired", "request_written", "http_request"} {
					if phases[phase] == nil {
						t.Fatalf("missing %s in %v", phase, record)
					}
					if phase == "auth_scheme" || phase == "credentials" || phase == "endpoint" || phase == "signing" || phase == "http_request" {
						span := phases[phase].(map[string]any)
						if span["started"] != float64(1) || span["completed"] != float64(1) {
							t.Fatalf("SDK span ended more than once: %s %v", phase, span)
						}
					}
				}
				if phases["first_response_byte"] != nil || record["deadline_cause"] != "attempt_deadline" || record["upload_attempt"] != float64(1) {
					t.Fatalf("incorrect stalled reply diagnosis: %v", record)
				}
				if tc.mode == "committed" && record["level"] != "DEBUG" {
					t.Fatalf("recoverable timeout was not expected: %v", record)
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

func TestBoundedUploadHonorsOuterCancellationAndBudget(t *testing.T) {
	for _, mode := range []string{"cancel", "budget"} {
		t.Run(mode, func(t *testing.T) {
			f, store := newTimeoutS3(t, mode)
			ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
			defer cancel()
			if mode == "cancel" {
				go func() {
					select {
					case <-f.seen:
						cancel()
					case <-ctx.Done():
					}
				}()
			}
			body := []byte("bytes")
			size, sum := HashBytes(body)
			started := time.Now()
			err := PutVerifiedWithAttemptTimeout(ctx, store, "mar-test", "runs/abcdefghijklmnop/timing/task.json", bytes.NewReader(body), size, sum, "application/json", 50*time.Millisecond)
			want := context.DeadlineExceeded
			if mode == "cancel" {
				want = context.Canceled
			}
			if !errors.Is(err, want) || time.Since(started) > 2*time.Second {
				t.Fatalf("outer budget not honored: %v", err)
			}
			puts, _, _ := f.counts()
			if puts != 1 {
				t.Fatalf("replayed cancelled/exhausted operation: %d", puts)
			}
		})
	}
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
