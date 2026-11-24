package main

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambdacontext"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
)

func TestManagementStartupWritesJSONInEveryMode(t *testing.T) {
	if os.Getenv("MAR_TEST_MANAGEMENT_STARTUP") == "1" {
		main()
		return
	}
	for mode, component := range map[string]string{
		"": "management", "lifecycle-http": "lifecycle-http", "lifecycle-worker": "lifecycle-worker",
		"lifecycle-failure": "lifecycle-failure", "lifecycle-replay": "lifecycle-replay",
		"lifecycle-schema-provision": "lifecycle-schema-provision", "model-catalog-result": "model-catalog-result",
		"authorize-review": "authorize-review", "history-reader-provision": "history-reader-provision", "lifecycle-unsupported": "management",
	} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestManagementStartupWritesJSONInEveryMode$")
			cmd.Env = append(os.Environ(), "MAR_TEST_MANAGEMENT_STARTUP=1", "MAR_HANDLER_MODE="+mode,
				"AWS_CONFIG_FILE=/dev/null", "AWS_SHARED_CREDENTIALS_FILE=/dev/null", "AWS_PROFILE=absent")
			raw, err := cmd.CombinedOutput()
			if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 1 {
				t.Fatalf("unexpected startup exit: %v %s", err, raw)
			}
			lines := logctxtest.Lines(t, raw)
			logctxtest.RequireCommon(t, lines, component)
			if len(lines) != 1 || lines[0]["msg"] != "management_startup_failed" || lines[0]["level"] != "ERROR" {
				t.Fatalf("unexpected startup logs: %v", lines)
			}
		})
	}
}

func TestLifecycleHTTPInvocationLogsCarryLambdaAndHTTPIdentities(t *testing.T) {
	t.Setenv("AWS_CONFIG_FILE", "/dev/null")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", "/dev/null")
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_DEFAULT_PROFILE", "")
	t.Setenv("AWS_REGION", "us-east-1")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")

	var logs bytes.Buffer
	old := slog.Default()
	t.Setenv("MAR_LOG_LEVEL", "DEBUG")
	logctx.Start(&logs, "lifecycle-http")
	defer slog.SetDefault(old)
	handler, err := invocation("lifecycle-http")
	if err != nil {
		t.Fatal(err)
	}
	ctx := lambdacontext.NewContext(context.Background(), &lambdacontext.LambdaContext{AwsRequestID: "management-invocation"})
	var event events.LambdaFunctionURLRequest
	event.RequestContext.RequestID = "management-http-request"
	if _, err := logctxtest.Invoke(t, ctx, handler, event); err != nil {
		t.Fatal(err)
	}
	lines := logctxtest.Lines(t, logs.Bytes())
	logctxtest.RequireCommon(t, lines, "lifecycle-http")
	for _, line := range lines {
		if line["lambda_request_id"] != "management-invocation" || line["http_request_id"] != "management-http-request" {
			t.Errorf("lost invocation or request identity: %v", line)
		}
	}
}
