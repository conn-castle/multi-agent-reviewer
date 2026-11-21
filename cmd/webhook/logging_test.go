package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambdacontext"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/conn-castle/multi-agent-reviewer/internal/deployment"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
)

func TestWebhookConfigurationFailuresWriteJSON(t *testing.T) {
	if failRead := os.Getenv("MAR_TEST_WEBHOOK_STARTUP"); failRead != "" {
		calls := 0
		os.Exit(run(func(context.Context) (aws.Config, error) {
			calls++
			if failRead == "first" || calls == 2 {
				return aws.Config{}, errors.New("private config failure")
			}
			return aws.Config{Region: "us-east-1"}, nil
		}))
	}
	for _, read := range []string{"first", "second"} {
		t.Run(read, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestWebhookConfigurationFailuresWriteJSON$")
			cmd.Env = append(os.Environ(), "MAR_TEST_WEBHOOK_STARTUP="+read, "MAR_BOOTSTRAP=", "MAR_GITHUB_INSTALLATION_ID=1", "MAR_DEPLOYMENT_PARAMETER="+deployment.Parameter)
			raw, err := cmd.CombinedOutput()
			if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 1 {
				t.Fatalf("unexpected startup exit: %v %s", err, raw)
			}
			lines := logctxtest.Lines(t, raw)
			logctxtest.RequireCommon(t, lines, "webhook")
			if len(lines) != 1 || lines[0]["msg"] != "webhook_startup_failed" || lines[0]["level"] != "ERROR" ||
				lines[0]["reason"] != "aws_config_unavailable" || bytes.Contains(raw, []byte("private config failure")) {
				t.Fatalf("unexpected configuration log: %v", lines)
			}
		})
	}
}

func TestWebhookInvocationLogsCarryLambdaAndHTTPIdentities(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(logctx.New(&logs, "webhook"))
	defer slog.SetDefault(old)
	env := map[string]string{"MAR_GITHUB_INSTALLATION_ID": "1", "MAR_DEPLOYMENT_PARAMETER": deployment.Parameter}
	load := func(context.Context) (aws.Config, error) { return aws.Config{Region: "us-east-1"}, nil }
	ctx := lambdacontext.NewContext(context.Background(), &lambdacontext.LambdaContext{AwsRequestID: "webhook-invocation"})
	handler, err := invocation(ctx, func(k string) string { return env[k] }, load)
	if err != nil {
		t.Fatal(err)
	}
	var event events.LambdaFunctionURLRequest
	event.RequestContext.RequestID = "webhook-http-request"
	if _, err := logctxtest.Invoke(t, ctx, handler, event); err != nil {
		t.Fatal(err)
	}
	lines := logctxtest.Lines(t, logs.Bytes())
	logctxtest.RequireCommon(t, lines, "webhook")
	for _, line := range lines {
		if line["lambda_request_id"] != "webhook-invocation" || line["http_request_id"] != "webhook-http-request" {
			t.Errorf("lost invocation or request identity: %v", line)
		}
	}
}
