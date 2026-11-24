package telemetry_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path"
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

// TestTaskResourceSummaryLogBudget measures the single final resource
// summary of a task that runs the full hour, with the attributes a stage
// container attaches and deployed-width identities.
func TestTaskResourceSummaryLogBudget(t *testing.T) {
	const run, attempt, consolidation = "abcdefghijklmnop", "antigravity00000", "normalattempt001"
	for _, tc := range []struct {
		stage, taskType, agent string
		request                map[string]any
		cpu                    float64
		memoryMiB              uint64
		want                   []string
	}{
		{"review", "AntigravityReviewTask", "", map[string]any{"run_id": run, "repository": "acme/widget", "pull_number": 7, "bucket": "mar-dev-bucket", "provider": "antigravity", "reviewer_id": "antigravity", "provider_attempt_id": attempt}, 1, 2048,
			[]string{logctx.RunID, logctx.Provider, logctx.ReviewerID, logctx.ProviderAttemptID}},
		{"extract", "AntigravityExtractTask", "antigravity", map[string]any{"run_id": run, "agent": "antigravity", "bucket": "mar-dev-bucket", "reviewer_id": "antigravity", "provider": "antigravity", "provider_attempt_id": attempt, "normalization_attempt_id": consolidation}, 0.5, 2048,
			[]string{logctx.RunID, logctx.Provider, logctx.ReviewerID, logctx.ProviderAttemptID, "normalization_attempt_id", "stage_agent"}},
		{"normalize", "AntigravityNormalizeTask", "antigravity", map[string]any{"run_id": run, "repository": "acme/widget", "pull_number": 7, "bucket": "mar-dev-bucket", "normalization_attempt_id": consolidation}, 0.5, 2048,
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

			logger := slog.Default().With("task_type", tc.taskType, "stage_agent", tc.agent).With(attrs...)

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
				stop := telemetry.StartTaskResourcesWith("http://169.254.170.2/v4/task/task", client, logger,
					telemetry.TaskResourceInterval, nil)
				time.Sleep(time.Hour + 987_654_321)
				stop()
			})

			lines := bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n"))
			if len(lines) != 1 {
				t.Fatalf("got %d resource log lines, want one final summary", len(lines))
			}
			var record map[string]any
			if err := json.Unmarshal(lines[0], &record); err != nil ||
				record["msg"] != "task_resource_usage" || record["level"] != "INFO" ||
				record["summary_type"] != "final" || record[logctx.TaskARN] != logbudget.TaskARN ||
				record["task_type"] != tc.taskType || record["task_definition_family"] == nil ||
				record["cpu_average_fraction"] == nil {
				t.Fatalf("unexpected resource record: %s", lines[0])
			}
			if samples, _ := record["sample_count"].(float64); samples < 350 {
				t.Fatalf("final summary is not hour-sized: %s", lines[0])
			}
			for _, key := range tc.want {
				if record[key] == nil || record[key] == "" {
					t.Fatalf("summary lacks %s: %s", key, lines[0])
				}
			}
			logbudgettest.Check(t, logbudget.ResourceSample, logs.Bytes())
		})
	}
}
