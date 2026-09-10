package telemetry

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestTaskTimingRetainsTimestampsNotOtherMetadata(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"TaskARN":"arn:aws:ecs:us-east-1:123456789012:task/cluster/task","PullStartedAt":"2026-09-09T00:00:00Z","PullStoppedAt":"2026-09-09T00:00:12Z","Labels":{"credential":"secret"},"Containers":[{"StartedAt":"2026-09-09T00:00:14Z","Environment":{"TOKEN":"secret"}}]}`))
	}))
	defer server.Close()
	body, err := readTaskTiming(context.Background(), server.Client(), server.URL)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), "secret") || !strings.Contains(string(body), "00:00:12Z") || !strings.Contains(string(body), "00:00:14Z") {
		t.Fatal("unsafe or missing task timings")
	}
}

type taskDeadlineStore struct {
	testStore
	remaining  time.Duration
	contextErr error
}

func (s *taskDeadlineStore) PutImmutable(ctx context.Context, _, _ string, _ io.Reader, _ int64, _, _ string) error {
	deadline, _ := ctx.Deadline()
	s.remaining = time.Until(deadline)
	s.contextErr = ctx.Err()
	return s.contextErr
}

func TestTaskMetadataUploadGetsIndependentDeadline(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"TaskARN":"arn:aws:ecs:us-east-1:123456789012:task/cluster/task"}`))
	}))
	defer server.Close()
	store := &taskDeadlineStore{}
	trace := Trace{store: store, bucket: "bucket", prefix: "run/timing"}
	if err := trace.captureTaskTiming(context.Background(), server.Client(), server.URL); err != nil {
		t.Fatal(err)
	}
	if store.contextErr != nil || store.remaining < 4*time.Second || store.remaining > 5*time.Second {
		t.Fatalf("metadata deadline leaked into upload: %s %v", store.remaining, store.contextErr)
	}
}
