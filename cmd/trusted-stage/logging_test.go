package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/lambdacontext"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget/logbudgettest"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
)

func TestPreparationStartupWritesJSON(t *testing.T) {
	if os.Getenv("MAR_TEST_PREP_STARTUP") == "1" {
		main()
		return
	}
	for _, tc := range []struct{ reason, mode, region, profile, component string }{
		{"aws_config_unavailable", "prepare", "", "absent", "prepare"},
		{"region_missing", "fixture-prepare", "", "", "fixture-prepare"},
		{"artifact_config_unavailable", "prepare", " ", "", "prepare"},
		{"handler_mode_invalid", "unrecognized", "us-east-1", "", "trusted-stage"},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestPreparationStartupWritesJSON$")
			cmd.Env = append(os.Environ(), "MAR_TEST_PREP_STARTUP=1", "MAR_HANDLER_MODE="+tc.mode,
				"AWS_CONFIG_FILE=/dev/null", "AWS_SHARED_CREDENTIALS_FILE=/dev/null", "AWS_EC2_METADATA_DISABLED=true",
				"AWS_DEFAULT_REGION=", "AWS_DEFAULT_PROFILE=", "AWS_REGION="+tc.region, "AWS_PROFILE="+tc.profile)
			raw, err := cmd.CombinedOutput()
			if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 1 {
				t.Fatalf("unexpected startup exit: %v %s", err, raw)
			}
			lines := logctxtest.Lines(t, raw)
			logctxtest.RequireCommon(t, lines, tc.component)
			if len(lines) != 1 || lines[0]["level"] != "ERROR" || lines[0]["msg"] != "preparation_startup_failed" || lines[0]["reason"] != tc.reason {
				t.Fatalf("unexpected startup logs: %v", lines)
			}
		})
	}
}

func TestPreparationInvocationLogsCarryLambdaIdentity(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Amz-Target") != "AWSStepFunctions.DescribeExecution" {
			t.Errorf("unexpected AWS request: %v", r.Header)
		}
		w.Header().Set("Content-Type", "application/x-amz-json-1.0")
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `{"__type":"AccessDeniedException","message":"denied"}`)
	}))
	defer server.Close()
	cfg := aws.Config{Region: "us-east-1", BaseEndpoint: aws.String(server.URL), Credentials: aws.AnonymousCredentials{}, HTTPClient: server.Client()}
	now := time.Now()
	event := preparationInput{Execution: "arn:aws:states:us-east-1:123456789012:execution:mar:review", ExecutionDeadline: now.Add(time.Hour).Format(time.RFC3339Nano), StageStartedAt: now}
	for _, mode := range []string{"prepare", "fixture-prepare"} {
		t.Run(mode, func(t *testing.T) {
			var logs bytes.Buffer
			old := slog.Default()
			slog.SetDefault(logctx.New(&logs, mode))
			defer slog.SetDefault(old)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			ctx = lambdacontext.NewContext(ctx, &lambdacontext.LambdaContext{AwsRequestID: "preparation-invocation"})
			if _, err := logctxtest.Invoke(t, ctx, invocation(mode, cfg, nil, ""), event); err == nil {
				t.Fatal("preparation continued after failed workflow check")
			}
			lines := logctxtest.Lines(t, logs.Bytes())
			logctxtest.RequireCommon(t, lines, mode)
			for _, line := range lines {
				if line["lambda_request_id"] != "preparation-invocation" {
					t.Errorf("lost invocation identity: %v", line)
				}
			}
		})
	}
}

type fixturePreparationLogStore struct {
	*memoryStore
	beforeManifest func() error
}

func (s fixturePreparationLogStore) PutImmutable(ctx context.Context, bucket, key string, body io.Reader, size int64, sum, kind string) error {
	if strings.HasSuffix(key, "/run-manifest.json") {
		if err := s.beforeManifest(); err != nil {
			return err
		}
	}
	return s.memoryStore.PutImmutable(ctx, bucket, key, body, size, sum, kind)
}

func TestFixturePreparationCompletionInLambda(t *testing.T) {
	for _, failCommit := range []bool{false, true} {
		t.Run(fmt.Sprintf("fail commit %v", failCommit), func(t *testing.T) {
			t.Setenv("ECS_CONTAINER_METADATA_URI_V4", "")
			var logs bytes.Buffer
			old := slog.Default()
			slog.SetDefault(logctx.New(&logs, "fixture-prepare"))
			defer slog.SetDefault(old)
			memory := &memoryStore{objects: map[string][]byte{}}
			store := fixturePreparationLogStore{memory, func() error {
				if bytes.Contains(logs.Bytes(), []byte(`"msg":"preparation_completion"`)) {
					t.Error("completion preceded the manifest commit")
				}
				if failCommit {
					return errors.New("PRIVATE_WRITE_FAILURE")
				}
				return nil
			}}
			ctx := lambdacontext.NewContext(runtimeContext(t), &lambdacontext.LambdaContext{AwsRequestID: logbudget.RequestID})
			scratch := t.TempDir()
			handler := logctx.Lambda(func(ctx context.Context, input preparationInput) (cloudstage.Outcome, error) {
				return handlePreparation(ctx, input, "fixture-prepare", scratch, store,
					func(context.Context) error { return nil }, func(root string) cloudstage.Host { return cloudstage.Host{PrepareRoot: root} })
			})
			input := inputFor("abcdefghijklmnop")
			response, err := logctxtest.Invoke(t, ctx, handler, input)
			if failCommit {
				if err == nil || bytes.Contains(logs.Bytes(), []byte(`"msg":"preparation_completion"`)) || memory.objects["runs/abcdefghijklmnop/run-manifest.json"] != nil {
					t.Fatalf("failed manifest write: response=%s err=%v logs=%s", response, err, &logs)
				}
				return
			}
			if err != nil || string(response) != `{"run_id":"abcdefghijklmnop","stage":"fixture-prepare","status":"recorded","classification":"success"}` {
				t.Fatalf("fixture response = %s, %v", response, err)
			}
			firstLogs := bytes.Clone(logs.Bytes())
			writes := memory.writes
			response, err = logctxtest.Invoke(t, ctx, handler, input)
			if err != nil || string(response) != `{"status":"recorded","classification":"success"}` || memory.writes != writes ||
				memory.objects["runs/abcdefghijklmnop/preparation.json"] != nil {
				t.Fatalf("fixture replay response = %s, %v, writes=%d want=%d", response, err, memory.writes, writes)
			}
			lines := logctxtest.Lines(t, logs.Bytes())
			logctxtest.RequireCommon(t, lines, "fixture-prepare")
			completions := 0
			for _, line := range lines {
				switch line["msg"] {
				case "heartbeat":
					t.Fatalf("Lambda ran a container heartbeat: %v", line)
				case "preparation_completion":
					completions++
					if line["level"] != "INFO" || line["lambda_request_id"] != logbudget.RequestID ||
						line["run_id"] != "abcdefghijklmnop" || line["status"] != "recorded" {
						t.Fatalf("fixture completion = %v", line)
					}
					if _, ok := line["review_range"]; ok {
						t.Fatalf("fixture completion included a review range: %v", line)
					}
				}
			}
			if completions != 1 {
				t.Fatalf("fixture commit and replay wrote %d completion lines", completions)
			}
			logbudgettest.Check(t, logbudget.PrepareLambda, firstLogs)
		})
	}
}
