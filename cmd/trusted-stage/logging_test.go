package main

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/lambdacontext"
	"github.com/aws/aws-sdk-go-v2/aws"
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
