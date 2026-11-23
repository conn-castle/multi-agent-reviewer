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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
	"github.com/conn-castle/multi-agent-reviewer/internal/stageprogress"
)

const resourceMetadata = `{"TaskARN":"arn:aws:ecs:us-east-1:123456789012:task/cluster/0123456789abcdef0123456789abcdef","Family":"mar-codex","Revision":"42","Limits":{"CPU":0.5,"Memory":512}}`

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
	// attached it to the process logger or only this sampler read it, if screened.
	const canonical = "arn:aws:ecs:us-east-1:123456789012:task/cluster/0123456789abcdef0123456789abcdef"
	const malformed = "arn:aws:ecs:us-east-1:123456789012:task/PRIVATE_TASK"
	for _, tc := range []struct {
		name, metadataARN string
		startupARN        bool
	}{
		{"startup identity", canonical, true},
		{"startup read failed", canonical, false},
		{"malformed sampler identity", malformed, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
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
					fmt.Fprint(w, strings.Replace(resourceMetadata, canonical, tc.metadataARN, 1))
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
			if tc.startupARN {
				logger = logger.With(logctx.TaskARN, canonical)
			}
			logger = logger.With("task_type", "CodexReviewTask", "run_id", "abcdefghijklmnop", "provider", "codex", "provider_attempt_id", "codexattempt0001")
			stop := startTaskResources(server.URL+"/task", server.Client(), logger, 5*time.Millisecond, time.Hour, nil)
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
			arn, present := r["task_arn"]
			if tc.metadataARN == canonical && (!present || arn != canonical) ||
				tc.metadataARN == malformed && (present || strings.Contains(logs.String(), malformed)) {
				t.Fatalf("unexpected task ARN in resource summary: %v", r)
			}
			for key, want := range map[string]any{
				"msg": "task_resource_usage", "summary_type": "final", "component": "review", "task_type": "CodexReviewTask",
				"run_id": "abcdefghijklmnop", "provider": "codex", "provider_attempt_id": "codexattempt0001",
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
			stop := startTaskResources(server.URL+"/task", server.Client(), slog.New(slog.NewJSONHandler(&logs, nil)), 5*time.Millisecond, time.Hour, nil)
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
	StartTaskResources(t.Context())()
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
	stop := startTaskResources(server.URL+"/task", server.Client(), slog.New(slog.NewJSONHandler(&logs, nil)), time.Hour, time.Hour, nil)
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
	stop := startTaskResources(server.URL+"/task", server.Client(), slog.New(slog.NewJSONHandler(&logs, nil)), 5*time.Millisecond, time.Hour, nil)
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
	stop := startTaskResources(server.URL+"/task", server.Client(), slog.New(slog.NewJSONHandler(&logs, nil)), time.Millisecond, time.Hour, nil)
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
			stop := startTaskResources(server.URL+"/task", server.Client(), slog.New(slog.NewJSONHandler(writer, nil)), 5*time.Millisecond, 15*time.Millisecond, nil)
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
			stop := startTaskResources(server.URL+"/task", server.Client(), slog.New(slog.NewJSONHandler(&logs, nil)), 5*time.Millisecond, time.Hour, nil)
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

func TestHeartbeatUsesSamplesWithoutWaitingForMetadata(t *testing.T) {
	type request struct {
		reply chan string
	}
	requests := make(chan request)
	var taskReads, statsReads atomic.Int32
	// The host clock that stamps metadata reads runs an hour behind the
	// task's clock; freshness uses the task's own acceptance time.
	now := time.Now().UTC().Add(-time.Hour)
	stats := func(read time.Time, cpu, memory uint64) string {
		return fmt.Sprintf(`{"read":%q,"cpu_stats":{"cpu_usage":{"total_usage":%d}},"memory_stats":{"usage":%d}}`, read.Format(time.RFC3339Nano), cpu, memory)
	}
	final := stats(now, 3, 42)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/task" {
			taskReads.Add(1)
			fmt.Fprint(w, resourceMetadata)
			return
		}
		if r.URL.Path != "/stats" {
			t.Errorf("unexpected metadata path: %s", r.URL.Path)
			w.WriteHeader(404)
			return
		}
		if statsReads.Add(1) >= 7 {
			fmt.Fprint(w, final)
			return
		}
		call := request{reply: make(chan string, 1)}
		select {
		case requests <- call:
		case <-r.Context().Done():
			return
		}
		select {
		case body := <-call.reply:
			fmt.Fprint(w, body)
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	ctx, observed := stageprogress.With(t.Context(), false)
	var heartbeat syncLog
	var summary bytes.Buffer
	old := slog.Default()
	slog.SetDefault(logctx.New(&heartbeat, "review"))
	defer slog.SetDefault(old)
	stop := startTaskResources(server.URL+"/task", server.Client(), logctx.New(&summary, "review"), 25*time.Millisecond, time.Hour, ctx)
	defer stop()
	next := func() request {
		t.Helper()
		select {
		case req := <-requests:
			return req
		case <-time.After(2 * time.Second):
			t.Fatal("sampler did not request stats")
			return request{}
		}
	}
	log := func(sequence uint64, memory, cpu any) {
		t.Helper()
		LogHeartbeat(ctx, observed, sequence)
		line := heartbeat.record(t, sequence)
		logctxtest.RequireCommon(t, []map[string]any{line}, "review")
		for key, want := range map[string]any{"memory_bytes": memory, "cpu_percent": cpu, "sequence": float64(sequence),
			"msg": "heartbeat", "level": "INFO", "task_arn": "arn:aws:ecs:us-east-1:123456789012:task/cluster/0123456789abcdef0123456789abcdef"} {
			if value, exists := line[key]; value != want || exists != (want != nil) {
				t.Fatalf("%s=%v, want %v: %v", key, value, want, line)
			}
		}
	}

	first := next()
	log(1, nil, nil) // /task finished but /stats is blocked.
	first.reply <- stats(now.Add(-10*time.Second), 1_000_000_000, 0)
	second := next()
	log(2, float64(0), nil)
	second.reply <- stats(now.Add(-5*time.Second), 2_253_000_000, 210)
	repeated := next()
	log(3, float64(210), 50.1)
	repeated.reply <- stats(now.Add(-5*time.Second), 50_000_000_000, 999)
	incomplete := next()
	log(4, float64(210), 50.1)
	incomplete.reply <- `{"memory_stats":{"usage":500},"unknown":"PRIVATE_METADATA_TEXT"}`
	reset := next()
	log(5, float64(210), 50.1)
	reset.reply <- stats(now.Add(-time.Second), 3, 12)
	_ = next() // Leave the request blocked through emission and sampler shutdown.
	log(6, float64(12), nil)

	stop()
	if taskReads.Load() != 1 || statsReads.Load() != 7 {
		t.Fatalf("reads = %d /task and %d /stats, want 1 and 7", taskReads.Load(), statsReads.Load())
	}
	r := resourceRecords(t, &summary)
	if len(r) != 2 || r[0]["msg"] != "task_resource_usage_unavailable" || r[0]["reason"] != "stats_fields_missing" ||
		r[1]["msg"] != "task_resource_usage" || r[1]["summary_type"] != "final" || r[1]["sample_count"] != float64(4) ||
		r[1]["sample_error_count"] != float64(1) || r[1]["cpu_sample_count"] != float64(2) || r[1]["memory_peak_bytes"] != float64(210) {
		t.Fatalf("resource summary changed: %v", r)
	}
	log(7, float64(42), float64(0)) // A measured zero is retained.
	observed.Resources.Store(&stageprogress.ResourceSample{Accepted: time.Now().Add(-21 * time.Second), MemoryBytes: 500})
	log(8, nil, nil)
}

func TestMarkPartNamesOnlyTheHeartbeatPart(t *testing.T) {
	var logs syncLog
	old := slog.Default()
	slog.SetDefault(logctx.New(&logs, "finalize"))
	defer slog.SetDefault(old)
	ctx, progress := stageprogress.With(t.Context(), false)
	ctx = Local(ctx, "finalize", "abcdefghijklmnop")
	end := MarkPart(ctx, "finalize")
	LogHeartbeat(ctx, progress, 1)
	end()
	LogHeartbeat(ctx, progress, 2)
	marked, after := logs.record(t, 1), logs.record(t, 2)
	logctxtest.RequireCommon(t, []map[string]any{marked, after}, "finalize")
	if marked["part"] != "finalize" {
		t.Fatalf("marked part: %v", marked)
	}
	if part, ok := after["part"]; ok {
		t.Fatalf("part %v remained after the marked work", part)
	}
	// A timing span would write stage_timing lines.
	for _, r := range logs.records(t) {
		if r["msg"] != "heartbeat" {
			t.Fatalf("marked part wrote another record: %v", r)
		}
	}
}

// syncLog is a log writer safe for concurrent use. Go's log package and
// other goroutines can write through the default logger during a test.
type syncLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *syncLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *syncLog) records(t *testing.T) []map[string]any {
	t.Helper()
	l.mu.Lock()
	raw := bytes.Clone(l.buf.Bytes())
	l.mu.Unlock()
	return logctxtest.Lines(t, raw)
}

// record selects the one heartbeat with this sequence by its message.
func (l *syncLog) record(t *testing.T, sequence uint64) map[string]any {
	t.Helper()
	var found map[string]any
	for _, r := range l.records(t) {
		if r["msg"] == "heartbeat" && r["sequence"] == float64(sequence) {
			if found != nil {
				t.Fatalf("heartbeat %d written twice", sequence)
			}
			found = r
		}
	}
	if found == nil {
		t.Fatalf("heartbeat %d was not written", sequence)
	}
	return found
}

func TestHeldMemoryPressureWarnsOnceInCurrentPhase(t *testing.T) {
	for _, test := range []struct {
		name, extra string
		want        uint64
	}{
		// Raw usage includes reclaimable cache, so it is not evidence of pressure.
		{"cache counter unreported", "", 0},
		{"working set above threshold", `,"stats":{"inactive_file":10485760}`, 490 << 20},
		{"working set below threshold", `,"stats":{"total_inactive_file":209715200,"inactive_file":0}`, 0},
		{"inconsistent cache counter", `,"stats":{"inactive_file":536870912}`, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			var samples atomic.Int32
			observed := make(chan struct{}, 8)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/task":
					fmt.Fprint(w, resourceMetadata)
				case "/stats":
					n := int(samples.Add(1))
					fmt.Fprint(w, statsJSON(n*10, uint64(n)*1_000_000_000, 500<<20, test.extra))
					select {
					case observed <- struct{}{}:
					default:
					}
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			var logs bytes.Buffer
			previous := slog.Default()
			logger := logctx.New(&logs, "review")
			slog.SetDefault(logger)
			t.Cleanup(func() { slog.SetDefault(previous) })
			const execution = "arn:aws:states:us-east-1:123456789012:execution:ReviewMachine:abcdefghijklmnop"
			ctx := logctx.ReviewExecution(t.Context(), execution)
			ctx, _ = stageprogress.With(ctx, true)
			logctx.Phase(ctx, "launch_provider")
			stop := startTaskResources(server.URL+"/task", server.Client(), logger, 5*time.Millisecond, time.Hour, ctx)
			defer stop()
			for range 4 {
				awaitResourceRequest(t, observed)
			}
			stop()
			var warnings []map[string]any
			for _, row := range resourceRecords(t, &logs) {
				if row["msg"] == "task_memory_pressure" {
					warnings = append(warnings, row)
				}
			}
			if test.want == 0 {
				if len(warnings) != 0 {
					t.Fatalf("sample below the pressure threshold produced a warning: %v", warnings)
				}
				return
			}
			if len(warnings) != 1 {
				t.Fatalf("expected one warning for held usage, got %v", warnings)
			}
			for field, want := range map[string]any{"level": "WARN", "component": "review", "operation": "launch_provider",
				"memory_usage_bytes": float64(test.want), "memory_limit_bytes": float64(512 << 20), "run_id": "abcdefghijklmnop",
				"execution_arn": execution, "task_arn": "arn:aws:ecs:us-east-1:123456789012:task/cluster/0123456789abcdef0123456789abcdef"} {
				if warnings[0][field] != want {
					t.Errorf("%s=%v, want %v: %v", field, warnings[0][field], want, warnings[0])
				}
			}
		})
	}
}
