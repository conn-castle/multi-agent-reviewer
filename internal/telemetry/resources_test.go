package telemetry

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
)

const resourceMetadata = `{"TaskARN":"arn:aws:ecs:us-east-1:123456789012:task/cluster/task-id","Family":"mar-codex","Revision":"42","Limits":{"CPU":0.5,"Memory":512}}`

func statsJSON(second int, cpu uint64, memory uint64, peak string) string {
	return fmt.Sprintf(`{"read":"2026-11-16T00:00:%02dZ","cpu_stats":{"cpu_usage":{"total_usage":%d}},"memory_stats":{"usage":%d%s}}`, second, cpu, memory, peak)
}

func resourceRecords(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var records []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatal(err, line)
		}
		records = append(records, record)
	}
	return records
}

func awaitResourceRequest(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatal("sampler did not reach fake endpoint")
	}
}

func TestTaskResourceSummaryFromSuccessiveStats(t *testing.T) {
	// The task ARN is on the summary whether the container's startup read
	// attached it to the process logger or only this sampler read it.
	for name, startupARN := range map[string]bool{"startup identity": true, "startup read failed": false} {
		t.Run(name, func(t *testing.T) {
			// Unequal intervals prove the average weights time; 0.5 allocated vCPU
			// proves utilization is normalized by the task allocation, not host CPUs.
			stats := []string{
				statsJSON(0, 1_000_000_000, 64<<20, `,"max_usage":134217728`),
				statsJSON(10, 3_500_000_000, 128<<20, `,"max_usage":268435456,"stats":{"total_inactive_file":100663296}`),
				statsJSON(30, 13_500_000_000, 96<<20, `,"max_usage":209715200`),
			}
			var count atomic.Int32
			ready := make(chan struct{}, 10)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/task":
					fmt.Fprint(w, resourceMetadata)
				case "/stats":
					n := int(count.Add(1)) - 1
					fmt.Fprint(w, stats[min(n, len(stats)-1)])
					select {
					case ready <- struct{}{}:
					default:
					}
				default:
					t.Errorf("unexpected path %s", r.URL.Path)
					w.WriteHeader(404)
				}
			}))
			defer server.Close()
			var logs bytes.Buffer
			logger := logctx.New(&logs, "review")
			if startupARN {
				logger = logger.With(logctx.TaskARN, "arn:aws:ecs:us-east-1:123456789012:task/cluster/task-id")
			}
			logger = logger.With("task_type", "CodexReviewTask", "run_id", "abcdefghijklmnop", "provider", "codex", "provider_attempt_id", "codexattempt0001")
			stop := startTaskResources(server.URL+"/task", server.Client(), logger, 5*time.Millisecond, time.Hour)
			defer stop()
			for range 3 {
				awaitResourceRequest(t, ready)
			}
			stop()
			stop() // Exit cleanup is idempotent.
			records := resourceRecords(t, &logs)
			if len(records) != 1 {
				t.Fatalf("expected one exit summary: %s", &logs)
			}
			r := records[0]
			for key, want := range map[string]any{
				"msg": "task_resource_usage", "summary_type": "final", "component": "review", "task_type": "CodexReviewTask",
				"run_id": "abcdefghijklmnop", "provider": "codex", "provider_attempt_id": "codexattempt0001",
				"task_arn":               "arn:aws:ecs:us-east-1:123456789012:task/cluster/task-id",
				"task_definition_family": "mar-codex", "task_definition_revision": "42",
				"allocated_vcpu": 0.5, "allocated_memory_mib": float64(512),
				"sample_count": float64(3), "cpu_sample_count": float64(2), "sampled_seconds": float64(30),
				"memory_peak_bytes": float64(256 << 20), "memory_peak_fraction": 0.5,
				"memory_working_set_peak_bytes": float64(32 << 20), "memory_working_set_peak_fraction": 0.0625, "memory_working_set_sample_count": float64(1),
				"cpu_p95_fraction": float64(1), "cpu_peak_fraction": float64(1), "sample_error_count": float64(0),
			} {
				if r[key] != want {
					t.Errorf("%s = %v, want %v", key, r[key], want)
				}
			}
			if got, ok := r["cpu_average_fraction"].(float64); !ok || math.Abs(got-5.0/6) > 1e-9 {
				t.Errorf("average = %v", r["cpu_average_fraction"])
			}
			if r["duration_seconds"].(float64) <= 0 {
				t.Fatal("duration missing")
			}
			if logs.Len() > 2048 {
				t.Fatalf("summary exceeds cost estimate: %d bytes", logs.Len())
			}
		})
	}
}

func TestTaskResourceStatsUnavailable(t *testing.T) {
	for _, body := range []string{"http-error", `not-json`, `{}`, `{"read":"2026-11-16T00:00:00Z","cpu_stats":{"cpu_usage":{"total_usage":0}}}`} {
		t.Run(body, func(t *testing.T) {
			ready := make(chan struct{}, 10)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/task" {
					fmt.Fprint(w, resourceMetadata)
					return
				}
				if body == "http-error" {
					w.WriteHeader(503)
				} else {
					fmt.Fprint(w, body)
				}
				select {
				case ready <- struct{}{}:
				default:
				}
			}))
			defer server.Close()
			var logs bytes.Buffer
			stop := startTaskResources(server.URL+"/task", server.Client(), slog.New(slog.NewJSONHandler(&logs, nil)), 5*time.Millisecond, time.Hour)
			defer stop()
			for range 3 {
				awaitResourceRequest(t, ready)
			}
			stop()
			warnings := 0
			for _, r := range resourceRecords(t, &logs) {
				if r["msg"] == "task_resource_usage_unavailable" {
					warnings++
					continue
				}
				if r["sample_count"] != float64(0) {
					t.Error(r)
				}
				for _, key := range []string{"cpu_average_fraction", "cpu_p95_fraction", "cpu_peak_fraction", "memory_peak_bytes", "memory_peak_fraction"} {
					if _, ok := r[key]; ok {
						t.Errorf("fabricated %s: %v", key, r)
					}
				}
			}
			if warnings != 1 {
				t.Fatalf("warnings=%d: %s", warnings, &logs)
			}
		})
	}
}

func TestTaskResourceMissingEndpoint(t *testing.T) {
	t.Setenv("ECS_CONTAINER_METADATA_URI_V4", "")
	old := slog.Default()
	defer slog.SetDefault(old)
	var logs bytes.Buffer
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	StartTaskResources()()
	r := resourceRecords(t, &logs)
	if len(r) != 1 || r[0]["msg"] != "task_resource_usage_unavailable" || r[0]["level"] != "INFO" {
		t.Fatal(r)
	}
}

func TestTaskResourceShutdownCancelsBlockedEndpoint(t *testing.T) {
	ready := make(chan struct{}, 10)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/task" {
			fmt.Fprint(w, resourceMetadata)
			return
		}
		ready <- struct{}{}
		<-r.Context().Done()
	}))
	defer server.Close()
	var logs bytes.Buffer
	stop := startTaskResources(server.URL+"/task", server.Client(), slog.New(slog.NewJSONHandler(&logs, nil)), time.Hour, time.Hour)
	defer stop()
	awaitResourceRequest(t, ready)
	started := time.Now()
	stop()
	if elapsed := time.Since(started); elapsed > 300*time.Millisecond {
		t.Fatalf("shutdown blocked for %s", elapsed)
	}
	r := resourceRecords(t, &logs)
	if r[len(r)-1]["sample_count"] != float64(0) {
		t.Fatal(r)
	}
}

func TestTaskResourceCounterResetAndCachedSamples(t *testing.T) {
	stats := []string{
		statsJSON(0, 100_000_000_000, 64<<20, ""),
		statsJSON(10, 1_000_000_000, 128<<20, ""), // reset: no negative CPU value
		statsJSON(10, 1_000_000_000, 128<<20, ""), // cached: no extra sample
		statsJSON(20, 1_000_000_000, 96<<20, ""),  // real idle interval: zero is measured
	}
	var count atomic.Int32
	ready := make(chan struct{}, 10)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/task" {
			fmt.Fprint(w, resourceMetadata)
			return
		}
		n := int(count.Add(1)) - 1
		fmt.Fprint(w, stats[min(n, len(stats)-1)])
		select {
		case ready <- struct{}{}:
		default:
		}
	}))
	defer server.Close()
	var logs bytes.Buffer
	stop := startTaskResources(server.URL+"/task", server.Client(), slog.New(slog.NewJSONHandler(&logs, nil)), 5*time.Millisecond, time.Hour)
	defer stop()
	for range 4 {
		awaitResourceRequest(t, ready)
	}
	stop()
	r := resourceRecords(t, &logs)[0]
	if r["sample_count"] != float64(3) || r["cpu_sample_count"] != float64(1) || r["cpu_average_fraction"] != float64(0) || r["memory_peak_bytes"] != float64(128<<20) {
		t.Fatal(r)
	}
}

func TestTaskResourceP95DiffersFromPeak(t *testing.T) {
	var count atomic.Int32
	ready := make(chan struct{}, 30)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/task" {
			fmt.Fprint(w, resourceMetadata)
			return
		}
		n := min(int(count.Add(1))-1, 20)
		// Successive one-second intervals consume 0.5, 1, ... 10 CPU seconds.
		fmt.Fprint(w, statsJSON(n, uint64(n*(n+1))*250_000_000, 64<<20, ""))
		select {
		case ready <- struct{}{}:
		default:
		}
	}))
	defer server.Close()
	var logs bytes.Buffer
	stop := startTaskResources(server.URL+"/task", server.Client(), slog.New(slog.NewJSONHandler(&logs, nil)), time.Millisecond, time.Hour)
	defer stop()
	for range 21 {
		awaitResourceRequest(t, ready)
	}
	stop()
	r := resourceRecords(t, &logs)[0]
	if r["cpu_p95_fraction"] != float64(19) || r["cpu_peak_fraction"] != float64(20) || r["cpu_average_fraction"] != 10.5 {
		t.Fatal(r)
	}
}

type resourceNotifyWriter func([]byte) (int, error)

func (w resourceNotifyWriter) Write(p []byte) (int, error) { return w(p) }

func TestTaskResourceMetadataRetryPeriodicAndFinalRead(t *testing.T) {
	for _, failure := range []string{"http-error", `{"Family":"mar-codex","Revision":"42"}`} {
		t.Run(failure, func(t *testing.T) {
			var metadataCalls atomic.Int32
			var finishing atomic.Bool
			sampled := make(chan struct{}, 10)
			periodic := make(chan struct{}, 10)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/task" {
					if metadataCalls.Add(1) == 1 {
						if failure == "http-error" {
							w.WriteHeader(503)
						} else {
							fmt.Fprint(w, failure)
						}
					} else {
						fmt.Fprint(w, resourceMetadata)
					}
					return
				}
				if finishing.Load() {
					fmt.Fprint(w, statsJSON(10, 3_500_000_000, 256<<20, ""))
				} else {
					fmt.Fprint(w, statsJSON(0, 1_000_000_000, 64<<20, ""))
				}
				select {
				case sampled <- struct{}{}:
				default:
				}
			}))
			defer server.Close()
			var logs bytes.Buffer
			writer := resourceNotifyWriter(func(p []byte) (int, error) {
				n, err := logs.Write(p)
				if bytes.Contains(p, []byte(`"summary_type":"periodic"`)) {
					select {
					case periodic <- struct{}{}:
					default:
					}
				}
				return n, err
			})
			stop := startTaskResources(server.URL+"/task", server.Client(), slog.New(slog.NewJSONHandler(writer, nil)), 5*time.Millisecond, 15*time.Millisecond)
			defer stop()
			awaitResourceRequest(t, sampled)
			awaitResourceRequest(t, periodic)
			finishing.Store(true)
			stop()
			records := resourceRecords(t, &logs)
			warnings := 0
			for _, r := range records {
				if r["msg"] == "task_resource_usage_unavailable" {
					warnings++
				}
			}
			final := records[len(records)-1]
			if warnings != 1 || final["summary_type"] != "final" || final["memory_peak_bytes"] != float64(256<<20) || final["cpu_average_fraction"] != 0.5 || final["sample_error_count"] != float64(1) {
				t.Fatal(records)
			}
		})
	}
}

func TestTaskResourceWorkingSetCacheFormats(t *testing.T) {
	for _, tc := range []struct {
		name, cache string
		want        any
	}{
		{"cgroup-v1", `"total_inactive_file":33554432`, float64(32 << 20)},
		{"cgroup-v2", `"inactive_file":16777216`, float64(48 << 20)},
		{"unknown", "", nil},
		{"inconsistent", `"inactive_file":134217728`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ready := make(chan struct{}, 10)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/task" {
					fmt.Fprint(w, resourceMetadata)
					return
				}
				fmt.Fprint(w, statsJSON(0, 0, 64<<20, `,"stats":{`+tc.cache+`}`))
				select {
				case ready <- struct{}{}:
				default:
				}
			}))
			defer server.Close()
			var logs bytes.Buffer
			stop := startTaskResources(server.URL+"/task", server.Client(), slog.New(slog.NewJSONHandler(&logs, nil)), 5*time.Millisecond, time.Hour)
			defer stop()
			awaitResourceRequest(t, ready)
			stop()
			r := resourceRecords(t, &logs)[0]
			if r["memory_working_set_peak_bytes"] != tc.want {
				t.Fatal(r)
			}
		})
	}
}
