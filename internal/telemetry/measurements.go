package telemetry

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"runtime"
	"syscall"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/stageprogress"
)

type Measurements struct {
	Task            *TaskTiming                   `json:"task,omitempty"`
	TaskUnavailable string                        `json:"task_unavailable,omitempty"`
	Events          []Event                       `json:"events"`
	OmittedEvents   int                           `json:"omitted_events"`
	Resources       stageprogress.ResourceSummary `json:"resources"`
	Process         ProcessSummary                `json:"process"`
}

type ProcessSummary struct {
	Scope           string `json:"scope,omitempty"`
	PeakMemoryBytes int64  `json:"peak_memory_bytes,omitempty"`
	CPUMicroseconds int64  `json:"cpu_microseconds,omitempty"`
	Samples         int    `json:"samples"`
	Unavailable     string `json:"unavailable,omitempty"`
}

// RecordMeasurements keeps the existing timing events in the result writer's
// trace, with a fixed upper bound even when a dependency generates many retries.
func RecordMeasurements(ctx context.Context) {
	t, _ := ctx.Value(key{}).(*Trace)
	if t == nil {
		return
	}
	m := &Measurements{TaskUnavailable: "task_metadata_not_recorded", Events: []Event{}}
	t.mu.Lock()
	t.measurements = m
	t.mu.Unlock()
}

func RecordTaskMetadata(ctx context.Context) {
	t, _ := ctx.Value(key{}).(*Trace)
	if t == nil {
		return
	}
	t.mu.Lock()
	recording := t.measurements != nil
	t.mu.Unlock()
	if !recording {
		return
	}
	endpoint, err := taskMetadataEndpoint()
	reason := ""
	var task *TaskTiming
	switch {
	case err != nil:
		reason = "metadata_endpoint_invalid"
	case endpoint == "":
		reason = "metadata_endpoint_unavailable"
	default:
		read, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		client := taskMetadataClient()
		defer client.CloseIdleConnections()
		task, reason = readMeasurementTask(read, client, endpoint)
		if reason != "" {
			slog.WarnContext(ctx, "review_task_timing_unavailable", "reason", reason)
		}
	}
	t.mu.Lock()
	t.measurements.Task, t.measurements.TaskUnavailable = task, reason
	t.mu.Unlock()
}

func readMeasurementTask(ctx context.Context, client *http.Client, endpoint string) (*TaskTiming, string) {
	task, err := readTaskTiming(ctx, client, endpoint)
	if errors.Is(err, errTaskTimingIdentity) {
		return nil, "metadata_task_identity_invalid"
	}
	if err != nil {
		return nil, "metadata_read_failed"
	}
	return task, ""
}

func MeasurementTaskARN(ctx context.Context) string {
	t, _ := ctx.Value(key{}).(*Trace)
	if t != nil {
		t.mu.Lock()
		defer t.mu.Unlock()
		if t.measurements != nil && t.measurements.Task != nil {
			return logctx.ECSTaskARN(t.measurements.Task.TaskARN)
		}
	}
	for _, attr := range logctx.Attrs(ctx) {
		if attr.Key == logctx.TaskARN {
			return logctx.ECSTaskARN(attr.Value.String())
		}
	}
	return ""
}

func FinishMeasurements(ctx context.Context) Measurements {
	m := Measurements{TaskUnavailable: "task_did_not_start", Events: []Event{}}
	if t, _ := ctx.Value(key{}).(*Trace); t != nil {
		t.mu.Lock()
		recording := t.measurements != nil
		t.mu.Unlock()
		if recording {
			t.record(ctx, Event{Name: "stage", Phase: "completed"})
			t.mu.Lock()
			m = *t.measurements
			m.Events = append([]Event{}, m.Events...)
			t.mu.Unlock()
		}
	}
	m.Resources.Unavailable = "no_task_resource_samples"
	m.Resources.CPUUnavailable = "no_task_resource_samples"
	if progress := stageprogress.From(ctx); progress != nil {
		if summary := progress.Summary.Load(); summary != nil {
			m.Resources = *summary
		}
	}
	m.Process = currentProcessSummary()
	return m
}

func currentProcessSummary() ProcessSummary {
	var usage syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &usage); err != nil {
		return ProcessSummary{Scope: "process_wide", Unavailable: "getrusage_failed"}
	}
	return ProcessSummary{
		Scope:           "process_wide",
		PeakMemoryBytes: peakRSSBytes(int64(usage.Maxrss), runtime.GOOS),
		CPUMicroseconds: usage.Utime.Nano()/1000 + usage.Stime.Nano()/1000,
		Samples:         1,
	}
}

func peakRSSBytes(maxRSS int64, goos string) int64 {
	if goos == "darwin" {
		return maxRSS
	}
	return maxRSS * 1024
}

func UnstartedMeasurements() Measurements {
	return UnavailableMeasurements("task_did_not_start")
}

func UnavailableMeasurements(reason string) Measurements {
	return Measurements{TaskUnavailable: reason, Events: []Event{},
		Resources: stageprogress.ResourceSummary{Unavailable: reason, CPUUnavailable: reason},
		Process:   ProcessSummary{Unavailable: reason}}
}

func (m Measurements) Validate() error { return m.ValidateForStage("review") }

func (m Measurements) ValidateForStage(stage string) error {
	if (m.Task == nil) == (m.TaskUnavailable == "") || m.Events == nil || len(m.Events) > 2048 || m.OmittedEvents < 0 {
		return fmt.Errorf("%s result measurements are invalid", stage)
	}
	if m.Task != nil && (m.Task.Version != "task-timing.v1" || logctx.ECSTaskARN(m.Task.TaskARN) == "") {
		return fmt.Errorf("%s result task identity is invalid", stage)
	}
	for _, e := range m.Events {
		if e.Version != "stage-timing.v1" || e.Stage != stage || e.Time.IsZero() || e.Name == "" || e.ElapsedMS < 0 ||
			(e.DurationMS != nil && *e.DurationMS < 0) {
			return fmt.Errorf("%s result timing event is invalid", stage)
		}
	}
	return nil
}
