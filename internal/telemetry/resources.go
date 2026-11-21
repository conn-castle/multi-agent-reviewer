package telemetry

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/stageprogress"
)

// StartTaskResources measures the workload container (including native children).
// MAR's Fargate definitions have one workload container. Startup and periodic
// reads run independently of the work; shutdown cancels an in-flight read and
// allows at most 100ms for a final sample. No errors escape into product work.
// AWS v4 /stats uses Docker's cumulative Linux CPU nanoseconds and read time:
// https://docs.aws.amazon.com/AmazonECS/latest/developerguide/task-metadata-endpoint-v4-fargate-examples.html
// https://docs.docker.com/reference/api/engine/version/v1.51.yaml
func StartTaskResources(ctx context.Context, attrs ...any) func() {
	logger := slog.Default().With("task_type", os.Getenv("MAR_TASK_TYPE"), "stage_agent", os.Getenv("MAR_STAGE_AGENT"))
	logger = logger.With(attrs...)
	endpoint, err := taskMetadataEndpoint()
	if err != nil {
		logger.Warn("task_resource_usage_unavailable", "reason", "metadata_endpoint_invalid")
		return func() {}
	}
	if endpoint == "" {
		logger.Info("task_resource_usage_unavailable", "reason", "metadata_endpoint_unavailable")
		return func() {}
	}
	return startTaskResources(endpoint, taskMetadataClient(), logger, taskResourceInterval, taskResourceSummaryInterval, stageprogress.From(ctx))
}

const taskResourceInterval = 10 * time.Second

// taskResourceSummaryInterval is the period of periodic task_resource_usage summaries.
const taskResourceSummaryInterval = 5 * time.Minute

// taskResourceFreshness bounds the age of a usable heartbeat observation.
const taskResourceFreshness = 2 * taskResourceInterval

type resourceTask struct {
	TaskARN, Family, Revision string
	Limits                    struct{ CPU, Memory float64 }
}

type resourceStats struct {
	Read time.Time `json:"read"`
	CPU  struct {
		Usage struct {
			Total *uint64 `json:"total_usage"`
		} `json:"cpu_usage"`
	} `json:"cpu_stats"`
	Memory struct {
		Usage *uint64 `json:"usage"`
		Max   *uint64 `json:"max_usage"`
		Stats struct {
			TotalInactiveFile *uint64 `json:"total_inactive_file"`
			InactiveFile      *uint64 `json:"inactive_file"`
		} `json:"stats"`
	} `json:"memory_stats"`
}

type resourceUsage struct {
	progress          *stageprogress.Progress
	task              resourceTask
	previous          *resourceStats
	samples, errors   int
	peakMemory        uint64
	peakWorkingSet    uint64
	workingSetSamples int
	cpu               []float64
	cpuNanos          float64
	observed          time.Duration
}

func (u *resourceUsage) add(s resourceStats) error {
	if s.Read.IsZero() || s.CPU.Usage.Total == nil || s.Memory.Usage == nil {
		return errors.New("stats_fields_missing")
	}
	if u.previous != nil && !s.Read.After(u.previous.Read) {
		// ECS can return the same cached sample on consecutive requests.
		return nil
	}
	u.samples++
	u.peakMemory = max(u.peakMemory, *s.Memory.Usage)
	if s.Memory.Max != nil {
		u.peakMemory = max(u.peakMemory, *s.Memory.Max)
	}
	// Docker CLI working set subtracts reclaimable file cache. Do not infer
	// a working set when the cache counter is absent or inconsistent.
	inactive := s.Memory.Stats.TotalInactiveFile
	if inactive == nil {
		inactive = s.Memory.Stats.InactiveFile
	}
	if inactive != nil && *inactive <= *s.Memory.Usage {
		u.peakWorkingSet = max(u.peakWorkingSet, *s.Memory.Usage-*inactive)
		u.workingSetSamples++
	}
	var cpuPercent *float64
	if p := u.previous; p != nil && *s.CPU.Usage.Total >= *p.CPU.Usage.Total {
		elapsed := s.Read.Sub(p.Read)
		delta := float64(*s.CPU.Usage.Total - *p.CPU.Usage.Total)
		fraction := delta / float64(elapsed) / u.task.Limits.CPU
		u.cpu = append(u.cpu, fraction)
		if u.progress != nil {
			percent := math.Round(fraction*1000) / 10
			if !math.IsNaN(percent) && !math.IsInf(percent, 0) {
				cpuPercent = &percent
			}
		}
		u.cpuNanos += delta
		u.observed += elapsed
	}
	// A counter reset establishes a new baseline; never invent utilization.
	u.previous = &s
	if u.progress != nil {
		u.progress.Resources.Store(&stageprogress.ResourceSample{Accepted: time.Now(), MemoryBytes: *s.Memory.Usage, CPUPercent: cpuPercent})
	}
	return nil
}

func (u *resourceUsage) emit(logger *slog.Logger, started time.Time, final bool) {
	summaryType := "periodic"
	if final {
		summaryType = "final"
	}
	attrs := []any{"summary_type", summaryType, "duration_seconds", time.Since(started).Seconds(), "sample_count", u.samples,
		"cpu_sample_count", len(u.cpu), "sampled_seconds", u.observed.Seconds(), "sample_error_count", u.errors}
	// The process logger may already carry a screened ARN from startup.
	if arn := logctx.ECSTaskARN(u.task.TaskARN); arn != "" {
		attrs = append(attrs, logctx.TaskARN, arn)
	}
	if u.task.Family != "" {
		attrs = append(attrs, "task_definition_family", u.task.Family, "task_definition_revision", u.task.Revision,
			"allocated_vcpu", u.task.Limits.CPU, "allocated_memory_mib", u.task.Limits.Memory)
	}
	if u.samples > 0 {
		attrs = append(attrs, "memory_peak_bytes", u.peakMemory, "memory_peak_fraction", float64(u.peakMemory)/(u.task.Limits.Memory*1024*1024))
	}
	if u.workingSetSamples > 0 {
		attrs = append(attrs, "memory_working_set_peak_bytes", u.peakWorkingSet,
			"memory_working_set_peak_fraction", float64(u.peakWorkingSet)/(u.task.Limits.Memory*1024*1024),
			"memory_working_set_sample_count", u.workingSetSamples)
	}
	if len(u.cpu) > 0 {
		values := append([]float64(nil), u.cpu...)
		sort.Float64s(values)
		attrs = append(attrs, "cpu_average_fraction", u.cpuNanos/float64(u.observed)/u.task.Limits.CPU,
			"cpu_p95_fraction", values[int(math.Ceil(0.95*float64(len(values))))-1], "cpu_peak_fraction", values[len(values)-1])
	}
	logger.Info("task_resource_usage", attrs...)
}

// One goroutine owns the accumulator. The returned function is safe to defer on
// success, classified failure, cancellation and panic, and safe to call twice.
func startTaskResources(endpoint string, client *http.Client, logger *slog.Logger, interval, reportInterval time.Duration, progress *stageprogress.Progress) func() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	started := time.Now()
	go func() {
		defer close(done)
		defer client.CloseIdleConnections()
		usage := resourceUsage{progress: progress}
		warned := false
		unavailable := func(reason string) {
			usage.errors++
			if !warned {
				logger.Warn("task_resource_usage_unavailable", "reason", reason)
				warned = true
			}
		}
		defer func() { usage.emit(logger, started, true) }()
		sample := func(readCtx context.Context) {
			if usage.task.Family == "" {
				var task resourceTask
				if err := resourceRead(readCtx, client, endpoint, &task); err != nil {
					if readCtx != ctx || ctx.Err() == nil {
						unavailable("task_metadata_read_failed")
					}
					return
				}
				if task.Family == "" || task.Revision == "" || task.Limits.CPU <= 0 || task.Limits.Memory <= 0 {
					unavailable("task_metadata_fields_missing")
					return
				}
				usage.task = task
				if progress != nil {
					if arn := logctx.ECSTaskARN(task.TaskARN); arn != "" {
						progress.TaskARN.Store(&arn)
					}
				}
			}
			var stats resourceStats
			if err := resourceRead(readCtx, client, strings.TrimSuffix(endpoint, "/task")+"/stats", &stats); err != nil {
				if readCtx != ctx || ctx.Err() == nil {
					unavailable("stats_read_failed")
				}
			} else if err := usage.add(stats); err != nil {
				unavailable("stats_fields_missing")
			}
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		report := time.NewTicker(reportInterval)
		defer report.Stop()
		// AWS documents no stats during the first second. Delay the initial
		// sample; failed metadata reads retry on later ticks.
		startup := time.NewTimer(time.Second)
		defer startup.Stop()
		for {
			select {
			case <-ctx.Done():
				last, stop := context.WithTimeout(context.Background(), 100*time.Millisecond)
				sample(last)
				stop()
				return
			case <-startup.C:
				sample(ctx)
			case <-ticker.C:
				sample(ctx)
			case <-report.C:
				usage.emit(logger, started, false)
			}
		}
	}()
	var once sync.Once
	return func() { once.Do(func() { cancel(); <-done }) }
}

func resourceRead(ctx context.Context, client *http.Client, endpoint string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	response, err := client.Do(req)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return errors.New("metadata_http_error")
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, (1<<20)+1))
	if err != nil {
		return err
	}
	if len(body) > 1<<20 {
		return errors.New("metadata_response_too_large")
	}
	return json.Unmarshal(body, out)
}
