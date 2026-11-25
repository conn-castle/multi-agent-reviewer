package telemetry

import (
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

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
)

func TestTaskTimingRetainsTimestampsNotOtherMetadata(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"TaskARN":"arn:aws:ecs:us-east-1:123456789012:task/cluster/task","PullStartedAt":"2026-09-09T00:00:00Z","PullStoppedAt":"2026-09-09T00:00:12Z","Labels":{"credential":"secret"},"Containers":[{"StartedAt":"2026-09-09T00:00:14Z","Environment":{"TOKEN":"secret"}}]}`))
	}))
	defer server.Close()
	timing, err := readTaskTiming(context.Background(), server.Client(), server.URL)
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(timing)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), "secret") || !strings.Contains(string(body), "00:00:12Z") || !strings.Contains(string(body), "00:00:14Z") {
		t.Fatal("unsafe or missing task timings")
	}
	collector := &Trace{measurements: &Measurements{}}
	if err := collector.captureTaskTiming(t.Context(), server.Client(), server.URL); err != nil {
		t.Fatal(err)
	}
	task := collector.measurements.Task
	if task == nil || task.PullStartedAt == nil || task.PullStoppedAt == nil ||
		len(task.Containers) != 1 || task.Containers[0].StartedAt == nil ||
		task.TaskARN != "arn:aws:ecs:us-east-1:123456789012:task/cluster/task" {
		t.Fatalf("Prepare measurements lost task startup metadata: %+v", task)
	}
	arn, err := readTaskARN(context.Background(), server.Client(), server.URL)
	if err != nil || arn != "arn:aws:ecs:us-east-1:123456789012:task/cluster/task" {
		t.Fatalf("task ARN=%q err=%v", arn, err)
	}
	ctx, trace := Collect(t.Context(), "finalize", "abcdefghijklmnop")
	if err := trace.captureTaskTiming(ctx, server.Client(), server.URL); err != nil {
		t.Fatal(err)
	}
	Start(ctx, "publish")(nil)
	got := trace.Measurements(ctx)
	if got.Task == nil || got.Task.TaskARN != arn || got.Task.PullStoppedAt == nil || !got.Task.PullStoppedAt.Equal(*timing.PullStoppedAt) ||
		len(got.Events) != 3 || got.Events[1].DurationMS == nil || got.Events[2].Name != "stage" {
		t.Fatalf("buffered measurements=%+v", got)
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

type failingPutStore struct {
	testStore
	err error
}

func (s *failingPutStore) PutImmutable(context.Context, string, string, io.Reader, int64, string, string) error {
	return s.err
}

// Timing initialization failures are MAR-authored, so a stage reports the
// specific sentence, and the S3 cause keeps its service metadata.
func TestTimingInitializationFailuresAreAuthored(t *testing.T) {
	t.Run("invalid endpoint", func(t *testing.T) {
		t.Setenv("ECS_CONTAINER_METADATA_URI_V4", "http://PRIVATE-host.example/v4")
		_, _, err := With(context.Background(), &testStore{}, "bucket", "runs/abcdefghijklmnop/review/timing")
		if err == nil || err.Error() != "task timing metadata endpoint is invalid" || failure.Message(err) != err.Error() {
			t.Fatalf("err=%v", err)
		}
	})
	for name, tc := range map[string]struct {
		status int
		body   string
		want   string
	}{
		"status":   {status: http.StatusInternalServerError, body: "PRIVATE body", want: "task timing metadata returned HTTP 500"},
		"oversize": {status: http.StatusOK, body: `{"TaskARN":"` + strings.Repeat("P", 1<<20) + `"}`, want: "task timing metadata exceeds 1 MiB"},
		"json":     {status: http.StatusOK, body: "PRIVATE not json", want: "task timing metadata is not valid JSON"},
		"identity": {status: http.StatusOK, body: `{"TaskARN":"PRIVATE-arn"}`, want: "task timing metadata does not identify an ECS task"},
	} {
		t.Run("unreadable metadata "+name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				w.Write([]byte(tc.body))
			}))
			defer server.Close()
			trace := Trace{store: &testStore{}, bucket: "bucket", prefix: "run/timing"}
			err := trace.captureTaskTiming(context.Background(), server.Client(), server.URL)
			if err == nil || err.Error() != tc.want || failure.Message(err) != tc.want {
				t.Fatalf("err=%v", err)
			}
		})
	}
	t.Run("unreachable metadata", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		url := server.URL
		server.Close()
		trace := Trace{store: &testStore{}, bucket: "bucket", prefix: "run/timing"}
		err := trace.captureTaskTiming(context.Background(), http.DefaultClient, url)
		if err == nil || err.Error() != "task timing metadata request failed" {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("unretained metadata", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(`{"TaskARN":"arn:aws:ecs:us-east-1:123456789012:task/cluster/task"}`))
		}))
		defer server.Close()
		cause := artifacts.ServiceFailure(context.Background(), "S3", "PutObject", "run/timing/task.json", errors.New("PRIVATE_SDK_TEXT"))
		trace := Trace{store: &failingPutStore{err: cause}, bucket: "bucket", prefix: "run/timing"}
		err := trace.captureTaskTiming(context.Background(), server.Client(), server.URL)
		if err == nil || err.Error() != "task timing metadata could not be retained" {
			t.Fatalf("err=%v", err)
		}
		if d, ok := artifacts.ServiceDetails(err); !ok || d.Operation != "PutObject" {
			t.Fatalf("lost S3 service metadata: %+v", d)
		}
	})
	t.Run("started inside completion reserve", func(t *testing.T) {
		var requests atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			w.Write([]byte(`{"TaskARN":"arn:aws:ecs:us-east-1:123456789012:task/cluster/task"}`))
		}))
		defer server.Close()
		store := &failingPutStore{}
		trace := Trace{store: store, bucket: "bucket", prefix: "run/timing"}
		ctx := WithDiagnosticDeadline(context.Background(), time.Now().Add(-time.Second))
		err := trace.captureTaskTiming(ctx, server.Client(), server.URL)
		want := "task timing metadata could not be retained: stage started inside the host completion reserve"
		if err == nil || err.Error() != want || !errors.Is(err, errDiagnosticBudgetExhausted) || errors.Is(err, context.DeadlineExceeded) || requests.Load() != 0 {
			t.Fatalf("metadata read spent the host reserve: requests=%d err=%v", requests.Load(), err)
		}
	})
	t.Run("metadata read stops at completion reserve", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
		}))
		defer server.Close()
		trace := Trace{store: &failingPutStore{}, bucket: "bucket", prefix: "run/timing"}
		reserve := time.Now().Add(200 * time.Millisecond)
		err := trace.captureTaskTiming(WithDiagnosticDeadline(context.Background(), reserve), server.Client(), server.URL)
		want := "task timing metadata could not be retained: host completion reserve began during startup"
		if err == nil || err.Error() != want || !errors.Is(err, errDiagnosticBudgetExhausted) || errors.Is(err, context.DeadlineExceeded) || time.Now().After(reserve.Add(500*time.Millisecond)) {
			t.Fatalf("metadata read ran %s into the host reserve: %v", time.Since(reserve), err)
		}
	})
}

type canceledTimingStore struct {
	testStore
	calls int
}

func (s *canceledTimingStore) PutImmutable(ctx context.Context, _, _ string, _ io.Reader, _ int64, _, _ string) error {
	s.calls++
	<-ctx.Done()
	return ctx.Err()
}

func TestLiveTimingUploadRespectsCallerDeadline(t *testing.T) {
	store := &canceledTimingStore{}
	trace := &Trace{store: store, bucket: "mar-test", prefix: "runs/abcdefghijklmnop/timing", start: time.Now()}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	trace.record(ctx, Event{Name: "before_model"})
	if !errors.Is(trace.err, context.DeadlineExceeded) || store.calls != 1 || time.Since(start) > time.Second {
		t.Fatalf("caller deadline extended: calls=%d err=%v", store.calls, trace.err)
	}
}

func TestReviewTaskMeasurementRejectsMalformedARN(t *testing.T) {
	for _, tc := range []struct {
		arn, unavailable string
	}{
		{"arn:aws:ecs:us-east-1:123456789012:task/not-cluster-qualified", "metadata_task_identity_invalid"},
		{"arn:aws-cn:ecs:cn-north-1:123456789012:task/cluster/task", ""},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, `{"TaskARN":"`+tc.arn+`"}`)
		}))
		task, reason := readMeasurementTask(t.Context(), server.Client(), server.URL)
		server.Close()
		if reason != tc.unavailable || (task == nil) != (tc.unavailable != "") || task != nil && task.TaskARN != tc.arn {
			t.Fatalf("task=%+v reason=%q for %q", task, reason, tc.arn)
		}
	}
}

func TestReviewMeasurementsAreValidWithoutTaskProbe(t *testing.T) {
	ctx := Local(t.Context(), "review", "abcdefghijklmnop")
	RecordMeasurements(ctx)
	got := FinishMeasurements(ctx)
	if err := got.Validate(); err != nil || got.TaskUnavailable != "task_metadata_not_recorded" || got.Task != nil {
		t.Fatalf("default task measurements=%+v err=%v", got, err)
	}
}

func TestPeakRSSUsesPlatformUnits(t *testing.T) {
	if linux, darwin := peakRSSBytes(4096, "linux"), peakRSSBytes(4096, "darwin"); linux != 4*1024*1024 || darwin != 4096 {
		t.Fatalf("peak RSS in bytes linux=%d darwin=%d", linux, darwin)
	}
}
