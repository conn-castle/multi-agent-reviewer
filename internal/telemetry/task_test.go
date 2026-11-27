package telemetry

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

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

func TestLocalTraceSkipsTaskMetadataRead(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("a trace without measurements read task metadata")
	}))
	defer server.Close()
	ctx := Local(t.Context(), "review", "abcdefghijklmnop")
	trace := ctx.Value(key{}).(*Trace)
	if err := trace.captureTaskTiming(ctx, server.Client(), server.URL); err != nil {
		t.Fatal(err)
	}
	if got := Collected(ctx); got.Task != nil {
		t.Fatalf("local trace retained task timing: %+v", got.Task)
	}
}

func TestTaskTimingCaptureIsSafeWithConcurrentReaders(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"TaskARN":"arn:aws:ecs:us-east-1:123456789012:task/cluster/task"}`)
	}))
	defer server.Close()
	ctx, trace := Collect(t.Context(), "prepare", "abcdefghijklmnop")
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 100 {
			_ = Collected(ctx)
		}
	}()
	if err := trace.captureTaskTiming(ctx, server.Client(), server.URL); err != nil {
		t.Fatal(err)
	}
	<-done
	if got := Collected(ctx); got.Task == nil || got.Task.TaskARN != "arn:aws:ecs:us-east-1:123456789012:task/cluster/task" {
		t.Fatalf("task timing=%+v", got.Task)
	}
}

func TestCollectedIsSafeWhileMeasurementsStart(t *testing.T) {
	ctx := Local(t.Context(), "prepare", "abcdefghijklmnop")
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 100 {
			_ = Collected(ctx)
		}
	}()
	RecordMeasurements(ctx)
	<-done
	if got := Collected(ctx); got.Events == nil {
		t.Fatalf("measurements=%+v", got)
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

func TestTaskTimingFailuresHaveAuthoredMessages(t *testing.T) {
	for name, tc := range map[string]struct {
		status     int
		body, want string
	}{
		"status":   {http.StatusInternalServerError, "PRIVATE body", "task timing metadata returned HTTP 500"},
		"oversize": {http.StatusOK, strings.Repeat("P", 1<<20+1), "task timing metadata exceeds 1 MiB"},
		"json":     {http.StatusOK, "PRIVATE not json", "task timing metadata is not valid JSON"},
		"identity": {http.StatusOK, `{"TaskARN":"PRIVATE-arn"}`, "task timing metadata does not identify an ECS task"},
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			trace := Trace{measurements: &Measurements{}}
			err := trace.captureTaskTiming(t.Context(), server.Client(), server.URL)
			if failure.Message(err) != tc.want || trace.measurements.Task != nil {
				t.Fatalf("task metadata=%+v, error=%v, want %q", trace.measurements.Task, err, tc.want)
			}
		})
	}
}

type taskTimingTransport func(*http.Request) (*http.Response, error)

func (f taskTimingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestTaskTimingLeavesHostCompletionReserve(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		budget     time.Duration
		started    bool
	}{
		{"starts inside reserve", "task timing metadata could not be retained: stage started inside the host completion reserve", -time.Second, false},
		{"read reaches reserve", "task timing metadata could not be retained: host completion reserve began during startup", time.Second, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				started := false
				client := &http.Client{Transport: taskTimingTransport(func(r *http.Request) (*http.Response, error) {
					started = true
					<-r.Context().Done()
					return nil, r.Context().Err()
				})}
				trace := Trace{measurements: &Measurements{}}
				ctx := WithDiagnosticDeadline(t.Context(), time.Now().Add(tc.budget))
				err := trace.captureTaskTiming(ctx, client, "http://metadata.test/task")
				if !errors.Is(err, errDiagnosticBudgetExhausted) || failure.Message(err) != tc.want || started != tc.started || trace.measurements.Task != nil {
					t.Fatalf("request started=%v, task metadata=%+v, error=%v, want %q", started, trace.measurements.Task, err, tc.want)
				}
			})
		})
	}
}

func TestTaskTimingRequestFailureHasAuthoredMessage(t *testing.T) {
	cause := errors.New("private transport detail")
	client := &http.Client{Transport: taskTimingTransport(func(*http.Request) (*http.Response, error) {
		return nil, cause
	})}
	trace := Trace{measurements: &Measurements{}}
	err := trace.captureTaskTiming(t.Context(), client, "http://metadata.test/task")
	if failure.Message(err) != "task timing metadata request failed" || !errors.Is(err, cause) || trace.measurements.Task != nil {
		t.Fatalf("metadata request failure: task=%+v error=%v", trace.measurements.Task, err)
	}
}

func TestDiagnosticDeadlineNestingOnlyShortensTaskBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		deadline := time.Now().Add(time.Minute)
		ctx, cancel := context.WithDeadline(t.Context(), deadline)
		defer cancel()
		first := deadline.Add(-10 * time.Second)
		shorter := first.Add(-time.Second)
		ctx = WithDiagnosticDeadline(ctx, first)
		ctx = WithDiagnosticDeadline(ctx, deadline)
		if got := ctx.Value(diagnosticDeadlineKey{}); got != first {
			t.Fatalf("nested deadline lengthened budget: %v", got)
		}
		ctx = WithDiagnosticDeadline(ctx, shorter)
		if got, _ := ctx.Deadline(); got != deadline || ctx.Value(diagnosticDeadlineKey{}) != shorter {
			t.Fatalf("shorter bound changed native work deadline: %v / %v", got, ctx.Value(diagnosticDeadlineKey{}))
		}
	})
}
