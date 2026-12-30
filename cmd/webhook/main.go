package main

import (
	"context"
	"fmt"
	awslambda "github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/conn-castle/multi-agent-reviewer/internal/lifecycle"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
	"log/slog"
	"os"
	"strconv"

	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/awsbody"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/hosted"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/management"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewstatus"
	"github.com/conn-castle/multi-agent-reviewer/internal/statusqueue"
	"github.com/conn-castle/multi-agent-reviewer/internal/webhook"
)

func main() {
	os.Exit(run(func(ctx context.Context) (aws.Config, error) {
		return awsbody.LoadConfig(ctx)
	}))
}

func run(loadConfig func(context.Context) (aws.Config, error)) int {
	logctx.Start(os.Stdout, "webhook")
	slog.SetLogLoggerLevel(slog.LevelError)
	handler, err := invocation(context.Background(), os.Getenv, loadConfig)
	if err != nil {
		return 1
	}
	lambda.Start(handler)
	return 0
}

func invocation(ctx context.Context, getenv func(string) string, loadConfig func(context.Context) (aws.Config, error)) (lambda.Handler, error) {
	if getenv("MAR_BOOTSTRAP") == "1" {
		return logctx.Lambda(webhook.SetupIncomplete), nil
	}
	rawConfig, err := loadConfig(ctx)
	if err != nil {
		return nil, startupFailure(ctx, "aws_config_unavailable", err)
	}
	handler, err := configure(ctx, getenv, rawConfig)
	if err != nil {
		return nil, err
	}
	return logctx.Lambda(maintenance.Wrap(handler.Handle, rawConfig, getenv("MAR_LIFECYCLE_TABLE"))), nil
}

func startupFailure(ctx context.Context, reason string, cause error) error {
	attrs := []any{"reason", reason}
	if cause != nil {
		attrs = append(attrs, "error_type", fmt.Sprintf("%T", cause))
	}
	slog.ErrorContext(ctx, "webhook_startup_failed", attrs...)
	return failure.Wrap("webhook startup failed: "+reason, cause)
}

// configure builds the handler from the Lambda environment.
func configure(ctx context.Context, getenv func(string) string, rawCfg aws.Config) (webhook.Handler, error) {
	fail := func(reason string, cause error) (webhook.Handler, error) {
		return webhook.Handler{}, startupFailure(ctx, reason, cause)
	}
	installation, err := strconv.ParseInt(getenv("MAR_GITHUB_INSTALLATION_ID"), 10, 64)
	if err != nil || installation < 0 {
		return fail("installation_config_invalid", err)
	}
	table := getenv("MAR_LIFECYCLE_TABLE")
	if table == "" {
		return fail("lifecycle_table_missing", nil)
	}
	cfg := maintenance.Configure(rawCfg, table)
	parameters := ssm.NewFromConfig(cfg)
	queue := sqs.NewFromConfig(cfg)
	rawLambda := awslambda.NewFromConfig(rawCfg)
	secretParameter := getenv("MAR_WEBHOOK_SECRET_PARAMETER")
	life := lifecycle.Store{API: dynamodb.NewFromConfig(rawCfg), Table: table}
	handler := webhook.Handler{Lifecycle: life, KickReplay: lifecycle.ReplayTrigger(rawLambda, getenv("MAR_LIFECYCLE_REPLAY")),
		Bucket: getenv("MAR_BUCKET"), InstallationID: installation,
		Resume: func(ctx context.Context, a reviewstatus.CheckActionRequest) error {
			nonce, err := statusqueue.Nonce()
			if err != nil {
				return err
			}
			_, err = statusqueue.Send(ctx, queue, getenv("MAR_STATUS_QUEUE_URL"), statusqueue.Envelope{Version: statusqueue.Version, Kind: "resume", RequestID: nonce, Event: reviewstatus.Event{CheckAction: &a}})
			return err
		},
		Store: &artifacts.S3{Client: s3.NewFromConfig(cfg)},
		Secret: func(ctx context.Context) ([]byte, error) {
			secret, _, err := hosted.LoadSecret(ctx, parameters, secretParameter)
			if err != nil {
				return nil, failure.Wrap("webhook secret could not be read", err)
			}
			if secret == nil {
				return nil, failure.New("webhook secret unavailable")
			}
			return []byte(*secret), nil
		},
	}
	if authorizer := getenv("MAR_REVIEW_AUTHORIZER"); authorizer != "" {
		handler.Authorize = management.PaidAuthorizer(rawLambda, authorizer, "review")
	}
	return handler, nil
}
