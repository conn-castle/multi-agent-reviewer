package telemetry

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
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
