package telemetry_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path"
	"regexp"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget/logbudgettest"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

type metadataTransport func(*http.Request) (*http.Response, error)

func (f metadataTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

var recordTime = regexp.MustCompile(`"time":"[^"]*",`)

// TestTaskResourceSummaryLogBudget measures the periodic and final resource
// summaries of a task that runs the full hour, with the attributes a stage
// container attaches and deployed-width identities.
func TestTaskResourceSummaryLogBudget(t *testing.T) {
	const run, attempt, normalization = "abcdefghijklmnop", "antigravity00000", "normalattempt001"
	for _, tc := range []struct {
		stage, taskType, agent string
		request                map[string]any
		cpu                    float64
		memoryMiB              uint64
		want                   []string
	}{
		{"review", "AntigravityReviewTask", "", map[string]any{"run_id": run, "repository": "acme/widget", "pull_number": 7, "bucket": "mar-dev-bucket", "provider": "antigravity", "reviewer_id": "antigravity", "provider_attempt_id": attempt}, 1, 2048,
			[]string{logctx.RunID, logctx.Provider, logctx.ReviewerID, logctx.ProviderAttemptID}},
		{"extract", "AntigravityExtractTask", "antigravity", map[string]any{"run_id": run, "agent": "antigravity", "bucket": "mar-dev-bucket", "reviewer_id": "antigravity", "provider": "antigravity", "provider_attempt_id": attempt, "normalization_attempt_id": normalization}, 0.5, 2048,
			[]string{logctx.RunID, logctx.Provider, logctx.ReviewerID, logctx.ProviderAttemptID, "normalization_attempt_id", "stage_agent"}},
		{"normalize", "AntigravityNormalizeTask", "antigravity", map[string]any{"run_id": run, "repository": "acme/widget", "pull_number": 7, "bucket": "mar-dev-bucket", "normalization_attempt_id": normalization}, 0.5, 2048,
			[]string{logctx.RunID, "normalization_attempt_id", "stage_agent"}},
	} {
		t.Run(tc.stage, func(t *testing.T) {
			raw, err := json.Marshal(tc.request)
			if err != nil {
				t.Fatal(err)
			}
			attrs := cloudstage.StageLogAttrs(raw) // what runCloudStage passes
			t.Setenv("MAR_TASK_TYPE", tc.taskType)
			t.Setenv("MAR_STAGE_AGENT", tc.agent)
			t.Setenv("ECS_CONTAINER_METADATA_URI_V4", "")
			var logs bytes.Buffer
			old := slog.Default()
			t.Cleanup(func() { slog.SetDefault(old) })
			// The process logger once the command has read its task identity.
			slog.SetDefault(logctx.New(&logs, tc.stage).With(logctx.TaskARN, logbudget.TaskARN))

			// Without metadata, the production path writes one line through the
			// logger it gives the sampler. The fixture logger must match it.
			telemetry.StartTaskResources(context.Background(), attrs...)()
			logger := slog.Default().With("task_type", tc.taskType, "stage_agent", tc.agent).With(attrs...)
			logger.Info("task_resource_usage_unavailable", "reason", "metadata_endpoint_unavailable")
			lines := bytes.SplitAfter(logs.Bytes(), []byte("\n"))
			if len(lines) != 3 || !bytes.Equal(recordTime.ReplaceAll(lines[0], nil), recordTime.ReplaceAll(lines[1], nil)) {
				t.Fatalf("fixture logger differs from the production summary logger:\n%s", logs.Bytes())
			}
			logs.Reset()

			synctest.Test(t, func(t *testing.T) {
				start, reads := time.Now(), uint64(0)
				limit := tc.memoryMiB << 20
				client := &http.Client{Transport: metadataTransport(func(r *http.Request) (*http.Response, error) {
					var body string
					switch path.Base(r.URL.Path) {
					case "task":
						body = fmt.Sprintf(`{"TaskARN":%q,"Family":%q,"Revision":"123","Limits":{"CPU":%v,"Memory":%d}}`,
							logbudget.TaskARN, "MultiAgentReviewer"+tc.taskType+"0A1B2C3D", tc.cpu, tc.memoryMiB)
					case "stats":
						// Docker reads carry nanoseconds and lag the request.
						reads++
						read := time.Now().Add(-time.Duration(reads*7_919_131%999_000_000 + 1_000))
						cpu := uint64(float64(read.Sub(start)) * tc.cpu * 0.83)
						memory := limit/10*7 + reads*7_340_033%(limit/5)
						body = fmt.Sprintf(`{"read":%q,"cpu_stats":{"cpu_usage":{"total_usage":%d}},"memory_stats":{"usage":%d,"max_usage":%d,"stats":{"total_inactive_file":%d}}}`,
							read.Format(time.RFC3339Nano), cpu, memory, memory+123_456_789, 98_765_432)
					default:
						return nil, fmt.Errorf("unexpected metadata path %s", r.URL.Path)
					}
					return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
				})}
				// A scheduled tick lags its period by a nanosecond-resolution
				// delay; the offset gives duration_seconds its deployed width.
				stop := telemetry.StartTaskResourcesWith("http://169.254.170.2/v4/task/task", client, logger,
					telemetry.TaskResourceInterval, logbudget.ResourceInterval+123_456_789, nil)
				time.Sleep(time.Hour + 987_654_321)
				stop()
			})

			var periodic, final [][]byte
			for _, line := range bytes.SplitAfter(logs.Bytes(), []byte("\n")) {
				if len(line) == 0 {
					continue
				}
				var r map[string]any
				if err := json.Unmarshal(line, &r); err != nil || r["msg"] != "task_resource_usage" || r[logctx.TaskARN] != logbudget.TaskARN ||
					r["task_type"] != tc.taskType || r["task_definition_family"] == nil || r["cpu_average_fraction"] == nil {
					t.Fatalf("unexpected resource record: %s", line)
				}
				for _, key := range tc.want {
					if r[key] == nil || r[key] == "" {
						t.Fatalf("summary lacks %s: %s", key, line)
					}
				}
				if r["summary_type"] == "final" {
					if r["sample_count"].(float64) < 350 {
						t.Fatalf("final summary is not hour-sized: %s", line)
					}
					final = append(final, line)
				} else {
					periodic = append(periodic, line)
				}
			}
			if want := int((time.Hour + 987_654_321) / (logbudget.ResourceInterval + 123_456_789)); len(periodic) != want || len(final) != 1 {
				t.Fatalf("got %d periodic and %d final summaries, want %d and 1", len(periodic), len(final), want)
			}
			largest := periodic[0]
			for _, line := range periodic {
				if len(line) > len(largest) {
					largest = line
				}
			}
			logbudgettest.Check(t, logbudget.ResourceSample, largest)
			logbudgettest.Check(t, logbudget.ResourceSample, final[0])
		})
	}
}

// The budget counts one periodic summary per ResourceInterval of task time.
func TestBudgetUsesProductionResourceSummaryInterval(t *testing.T) {
	if telemetry.TaskResourceSummaryInterval != logbudget.ResourceInterval {
		t.Fatalf("StartTaskResources summarizes every %s, budget assumes %s", telemetry.TaskResourceSummaryInterval, logbudget.ResourceInterval)
	}
}
