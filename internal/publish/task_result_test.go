package publish

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

func TestTaskResultRetriesTransientS3Put(t *testing.T) {
	const run = "abcdefghijklmnop"
	const path = "/mar-test-bucket/runs/abcdefghijklmnop/publish/3-2/result.json"
	var mu sync.Mutex
	var bodies [][]byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || r.Method != http.MethodPut || r.URL.Path != path || r.Header.Get("If-None-Match") != "*" {
			t.Errorf("unexpected S3 request %s %s, conditional header %q, error %v",
				r.Method, r.URL.Path, r.Header.Get("If-None-Match"), err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		bodies = append(bodies, body)
		if len(bodies) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			io.WriteString(w, "<Error><Code>SlowDown</Code></Error>")
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	store := &artifacts.S3{Client: s3.New(s3.Options{
		Region: "us-east-1", UsePathStyle: true, BaseEndpoint: aws.String(server.URL),
		Credentials: credentials.NewStaticCredentialsProvider("test", "test", ""),
		HTTPClient:  server.Client(),
	})}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ctx, trace := telemetry.Collect(ctx, "finalize", run)
	r := TaskResult{
		SchemaVersion: TaskResultSchema, RunID: run, Generation: 3, RedriveCount: 2,
		TaskFacts:    TaskFacts{Outcome: "skipped", Classification: "no_publishable_review", HistoryRunID: run},
		Measurements: trace.Measurements(ctx),
	}
	if err := WriteTaskResult(ctx, store, "mar-test-bucket", r); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 2 || !bytes.Equal(bodies[0], bodies[1]) {
		t.Fatalf("expected two identical conditional PUT bodies, got %d requests", len(bodies))
	}
	if _, err := DecodeTaskResult(bodies[1], run, 3, 2); err != nil {
		t.Fatal(err)
	}
}
