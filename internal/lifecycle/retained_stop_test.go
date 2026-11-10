package lifecycle

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/ecs"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
	"github.com/conn-castle/multi-agent-reviewer/internal/taskproof"
)

// Exercise Drain and the real SDK decoders: one callback child has protected
// S3 evidence; the finalizer has only a native STOPPED result in SFN history.
func TestDrainWorkflowRetainedStopEvidence(t *testing.T) {
	for _, scenario := range []string{
		"mixed", "cluster-name", "cluster-override", "cached-hosted", "hosted-retry", "hosted-unavailable", "hosted-malformed-retry", "running", "unretained-mixed", "s3-only-expired-history", "history-only", "failed-mixed", "aborted-mixed", "failed-callback-only", "aborted-callback-only", "legacy-mixed", "legacy-incomplete",
		"missing", "denied", "list-denied", "malformed", "wrong-task", "wrong-cluster", "wrong-group", "wrong-version", "missing-stop-time", "wrong-stop-code",
		"callback-only", "truncated", "malformed-history", "wrong-history-task", "missing-history-stop-time", "non-ecs-history", "history-denied",
		"incomplete-count", "unknown-attempt", "standalone",
	} {
		t.Run(scenario, func(t *testing.T) {
			store, _ := localStore(t)
			ctx := context.Background()
			const cluster = "arn:aws:ecs:us-east-1:111122223333:cluster/fixture"
			const task = "arn:aws:ecs:us-east-1:111122223333:task/fixture/reviewer"
			const finalizer = "arn:aws:ecs:us-east-1:111122223333:task/fixture/finalizer"
			const execution = "arn:aws:states:us-east-1:111122223333:execution:review:expired"
			t.Setenv("MAR_LIFECYCLE_CLUSTER", cluster)
			if scenario == "cached-hosted" {
				t.Setenv("MAR_LIFECYCLE_CLUSTER", "")
			}
			s3Only := scenario == "s3-only-expired-history" || scenario == "cluster-override" || scenario == "cached-hosted"
			proof := taskproof.Stopped{Version: "ecs-stopped.v1", Cluster: cluster, Task: task, Group: execution, Definition: "arn:aws:ecs:us-east-1:111122223333:task-definition/reviewer:1", StoppedAt: time.Now().Add(-48 * time.Hour), StopCode: "EssentialContainerExited"}
			switch scenario {
			case "wrong-task":
				proof.Task = finalizer
			case "wrong-cluster":
				proof.Cluster += "-other"
			case "wrong-group":
				proof.Group += "-other"
			case "wrong-version":
				proof.Version = "untrusted"
			case "missing-stop-time":
				proof.StoppedAt = time.Time{}
			case "wrong-stop-code":
				proof.StopCode = "unknown"
			}
			callback := string(mustJSON(map[string]any{"task_arn": task, "stage": "review", "committed_result_sha256": "callback-result"}))
			native := map[string]any{"TaskArn": finalizer, "LastStatus": "STOPPED", "DesiredStatus": "STOPPED", "StoppedAt": 1}
			switch scenario {
			case "wrong-history-task", "hosted-retry", "hosted-unavailable", "hosted-malformed-retry":
				native["TaskArn"] = task
			case "missing-history-stop-time":
				delete(native, "StoppedAt")
			}
			output := string(mustJSON(native))
			if strings.HasSuffix(scenario, "callback-only") {
				output = callback
			}
			if scenario == "malformed-history" {
				output = "{"
			}
			resource := "ecs"
			if scenario == "non-ecs-history" {
				resource = "lambda"
			}
			history := []any{
				map[string]any{"id": 5, "type": "TaskSucceeded", "taskSucceededEventDetails": map[string]any{"resourceType": "ecs", "output": callback}},
				map[string]any{"id": 6, "type": "TaskSucceeded", "taskSucceededEventDetails": map[string]any{"resourceType": resource, "output": output, "outputDetails": map[string]bool{"truncated": scenario == "truncated"}}},
			}
			if scenario == "history-only" {
				history = append(history, map[string]any{"id": 7, "type": "TaskSucceeded", "taskSucceededEventDetails": map[string]any{"resourceType": "ecs", "output": strings.ReplaceAll(string(mustJSON(native)), finalizer, task)}})
			}
			if scenario == "unretained-mixed" {
				launches := []any{}
				for i, id := range []string{task, finalizer} {
					scheduled := 1 + i*2
					launches = append(launches,
						map[string]any{"id": scheduled, "type": "TaskScheduled", "taskScheduledEventDetails": map[string]string{"resourceType": "ecs", "parameters": `{"Count":1}`}},
						map[string]any{"id": scheduled + 1, "previousEventId": scheduled, "type": "TaskSubmitted", "taskSubmittedEventDetails": map[string]string{"resourceType": "ecs", "output": string(mustJSON(map[string]any{"Tasks": []any{map[string]string{"TaskArn": id}}}))}},
					)
				}
				history = append(launches, history...)
			}
			s3Reads, historyReads, hostedReads := 0, 0, 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				target := r.Header.Get("X-Amz-Target")
				switch {
				case strings.HasSuffix(target, "DescribeExecution"):
					fmt.Fprintf(w, `{"executionArn":%q,"status":"SUCCEEDED"}`, execution)
				case strings.HasSuffix(target, "DescribeTasks"):
					if scenario == "running" {
						fmt.Fprintf(w, `{"tasks":[{"taskArn":%q,"lastStatus":"RUNNING"}]}`, task)
						return
					}
					fmt.Fprint(w, `{"tasks":[],"failures":[{"reason":"MISSING"}]}`)
				case strings.HasSuffix(target, "GetParameter"):
					hostedReads++
					if scenario == "hosted-malformed-retry" {
						value := string(mustJSON(map[string]any{"clusterName": cluster}))
						if hostedReads == 1 {
							value = `{"clusterName":17,"bucket":"mar-test-bucket"}`
						}
						_ = json.NewEncoder(w).Encode(map[string]any{"Parameter": map[string]string{"Value": value}})
						return
					}
					if (scenario == "hosted-retry" && hostedReads == 1) || scenario == "hosted-unavailable" {
						w.Header().Set("Content-Type", "application/x-amz-json-1.0")
						w.WriteHeader(400)
						fmt.Fprint(w, `{"__type":"ThrottlingException","message":"synthetic SSM throttle"}`)
						return
					}
					clusterName := cluster
					if scenario == "cluster-override" {
						clusterName += "-different"
					}
					if scenario == "cluster-name" {
						clusterName = "fixture"
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"Parameter": map[string]string{"Value": string(mustJSON(map[string]string{"clusterName": clusterName, "bucket": "mar-test-bucket"}))}})
				case strings.HasSuffix(target, "GetExecutionHistory"):
					historyReads++
					if scenario == "history-denied" || s3Only {
						w.Header().Set("Content-Type", "application/x-amz-json-1.0")
						w.WriteHeader(400)
						fmt.Fprint(w, `{"__type":"ExecutionDoesNotExist","message":"history expired"}`)
						return
					}
					// Pagination ensures stop proof outside the first page is considered.
					var in struct {
						NextToken string `json:"nextToken"`
					}
					_ = json.NewDecoder(r.Body).Decode(&in)
					if in.NextToken == "" {
						_ = json.NewEncoder(w).Encode(map[string]any{"events": history[:1], "nextToken": "p2"})
					} else {
						_ = json.NewEncoder(w).Encode(map[string]any{"events": history[1:]})
					}
				case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "mar-test-bucket"):
					if r.URL.Query().Get("list-type") == "2" {
						if scenario == "list-denied" {
							w.WriteHeader(403)
							fmt.Fprint(w, `<Error><Code>AccessDenied</Code></Error>`)
							return
						}
						key := r.URL.Query().Get("prefix")
						fmt.Fprintf(w, `<ListBucketResult><Contents><Key>%s</Key></Contents></ListBucketResult>`, key)
						return
					}
					s3Reads++
					key := strings.TrimPrefix(r.URL.Path, "/mar-test-bucket/")
					if scenario == "history-only" || scenario == "missing" || (key != taskproof.Key(task) && !s3Only && scenario != "hosted-retry" && scenario != "hosted-malformed-retry") {
						w.WriteHeader(404)
						fmt.Fprint(w, `<Error><Code>NoSuchKey</Code></Error>`)
						return
					}
					if scenario == "denied" {
						w.WriteHeader(403)
						fmt.Fprint(w, `<Error><Code>AccessDenied</Code></Error>`)
						return
					}
					if scenario == "malformed" {
						fmt.Fprint(w, "{")
						return
					}
					p := proof
					if key == taskproof.Key(finalizer) {
						p.Task = finalizer
					}
					_ = json.NewEncoder(w).Encode(p)
				default:
					t.Errorf("unexpected native request %s %s %s", target, r.Method, r.URL.Path)
					w.WriteHeader(400)
				}
			}))
			defer server.Close()
			cfg := syntheticConfig(server.URL)
			a := &AWS{Config: cfg, Store: store, Cache: memoryRecovery(), ECS: ecs.NewFromConfig(cfg), SFN: sfn.NewFromConfig(cfg), SSM: ssm.NewFromConfig(cfg), S3: s3.NewFromConfig(cfg, func(o *s3.Options) { o.UsePathStyle = true })}
			status := "SUCCEEDED"
			if strings.HasPrefix(scenario, "failed-") {
				status = "FAILED"
			}
			if strings.HasPrefix(scenario, "aborted-") {
				status = "ABORTED"
			}
			r := NativeReceipt{ARN: execution, Status: status, CoverageVersion: 1, Scheduled: 2, Tasks: []string{task, finalizer}, Attempts: []NativeAttempt{{ID: 1, Count: 1, Tasks: []string{task}}, {ID: 2, Count: 1, Tasks: []string{finalizer}}}}
			if scenario == "incomplete-count" {
				r.Attempts[1].Count = 2
			}
			if scenario == "unknown-attempt" {
				r.Attempts = append(r.Attempts, NativeAttempt{ID: 3, Count: 1})
			}
			if strings.HasPrefix(scenario, "legacy-") {
				r.CoverageVersion = 0
				if scenario == "legacy-incomplete" {
					r.Scheduled++
				}
			}
			if scenario != "unretained-mixed" {
				if err := a.retainNative(ctx, r); err != nil {
					t.Fatal(err)
				}
			}
			writer := maintenance.Writer{ID: "retained-workflow", Kind: "sfn", Native: execution}
			if scenario == "standalone" {
				writer.Kind, writer.Native = "ecs", task
			}
			if err := store.Barrier().Register(ctx, writer, true); err != nil {
				t.Fatal(err)
			}
			state, err := store.Read(ctx)
			if err != nil {
				t.Fatal(err)
			}
			done, err := a.Drain(ctx, state)
			want := s3Only || scenario == "hosted-retry" || scenario == "cluster-name" || scenario == "unretained-mixed" || scenario == "legacy-mixed" || scenario == "mixed" || scenario == "history-only" || scenario == "failed-mixed" || scenario == "aborted-mixed"
			if done != want || (err == nil) != (want || scenario == "running") {
				t.Fatalf("Drain=%v,%v; success wanted %v", done, err, want)
			}
			writers, e := store.Barrier().Writers(ctx)
			expected := 1
			if want {
				expected = 0
			}
			if e != nil || len(writers) != expected {
				t.Fatalf("writers=%+v error=%v", writers, e)
			}
			for _, id := range []string{task, finalizer} {
				if _, found, e := a.receipt(ctx, id); e != nil || found {
					t.Fatalf("alternate evidence manufactured native task receipt: %s %v %v", id, found, e)
				}
			}
			if (scenario == "standalone" || scenario == "running") && (s3Reads != 0 || historyReads != 0) {
				t.Fatal("alternate workflow evidence applied to standalone task")
			}
			if s3Only && historyReads != 0 {
				t.Fatal("valid S3 proof depended on expired history")
			}
			if scenario == "cluster-override" && hostedReads != 1 {
				t.Fatalf("fallback fetched hosted outputs %d times; want one cached read", hostedReads)
			}
			if scenario == "cached-hosted" && hostedReads != 3 {
				t.Fatalf("live observations and cached fallback fetched hosted outputs %d times; want three reads", hostedReads)
			}
			if (scenario == "hosted-retry" || scenario == "hosted-unavailable" || scenario == "hosted-malformed-retry") && hostedReads != 2 {
				t.Fatalf("hosted-output failures were reused instead of retried for the next child: reads=%d", hostedReads)
			}
		})
	}
}
