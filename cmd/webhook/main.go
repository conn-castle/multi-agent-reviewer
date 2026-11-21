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

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/awsbody"
	"github.com/conn-castle/multi-agent-reviewer/internal/deployment"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/hosted"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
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
	slog.SetDefault(logctx.New(os.Stdout, "webhook"))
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
		return logctx.Lambda(func(context.Context, events.LambdaFunctionURLRequest) (events.LambdaFunctionURLResponse, error) {
			return events.LambdaFunctionURLResponse{StatusCode: 503, Body: "Installation setup is incomplete. Finish setup in the customer dashboard.", Headers: map[string]string{"Cache-Control": "no-store", "Retry-After": "60"}}, nil
		}), nil
	}
	handler, err := configure(ctx, getenv, loadConfig)
	if err != nil {
		return nil, err
	}
	rawConfig, err := loadConfig(ctx)
	if err != nil {
		return nil, startupFailure(ctx, "aws_config_unavailable", err)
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
func configure(ctx context.Context, getenv func(string) string, loadConfig func(context.Context) (aws.Config, error)) (webhook.Handler, error) {
	fail := func(reason string, cause error) (webhook.Handler, error) {
		return webhook.Handler{}, startupFailure(ctx, reason, cause)
	}
	cfg, err := loadConfig(ctx)
	if err != nil {
		return fail("aws_config_unavailable", err)
	}
	installation, err := strconv.ParseInt(getenv("MAR_GITHUB_INSTALLATION_ID"), 10, 64)
	if err != nil || installation < 0 {
		return fail("installation_config_invalid", err)
	}
	if getenv("MAR_DEPLOYMENT_PARAMETER") != deployment.Parameter {
		return fail("deployment_parameter_invalid", nil)
	}
	rawCfg := cfg
	cfg = maintenance.Configure(cfg, getenv("MAR_LIFECYCLE_TABLE"))
	parameters := ssm.NewFromConfig(cfg)
	queue := sqs.NewFromConfig(cfg)
	secretParameter := getenv("MAR_WEBHOOK_SECRET_PARAMETER")
	life := (*lifecycle.AWS)(nil)
	if getenv("MAR_LIFECYCLE_TABLE") != "" {
		life = lifecycle.NewAWS(rawCfg, getenv)
	}
	return webhook.Handler{Lifecycle: life, KickReplay: func(ctx context.Context) error {
		_, e := awslambda.NewFromConfig(rawCfg).Invoke(ctx, &awslambda.InvokeInput{FunctionName: aws.String(getenv("MAR_LIFECYCLE_REPLAY")), InvocationType: "Event", Payload: []byte(`{}`)})
		return e
	}, SFN: sfn.NewFromConfig(cfg), Machine: getenv("MAR_STATE_MACHINE_ARN"), Bucket: getenv("MAR_BUCKET"), InstallationID: installation,
		Resume: func(ctx context.Context, a reviewstatus.CheckActionRequest) error {
			nonce, err := statusqueue.Nonce()
			if err != nil {
				return err
			}
			_, err = statusqueue.Send(ctx, queue, getenv("MAR_STATUS_QUEUE_URL"), statusqueue.Envelope{Version: statusqueue.Version, Kind: "resume", RequestID: nonce, Event: reviewstatus.Event{CheckAction: &a}})
			return err
		},
		Deployment: func(ctx context.Context) (deployment.Snapshot, error) {
			return hosted.LoadDeployment(ctx, parameters, deployment.Parameter)
		},
		Store:    &artifacts.S3{Client: s3.NewFromConfig(cfg)},
		Settings: reviewsettings.DynamoStore{API: dynamodb.NewFromConfig(cfg), Table: getenv("MAR_AUTH_TABLE")},
		Secret: func(ctx context.Context) ([]byte, error) {
			out, err := parameters.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String(secretParameter), WithDecryption: aws.Bool(true)})
			if err != nil {
				return nil, failure.Wrap("webhook secret could not be read", err)
			}
			if out.Parameter == nil || out.Parameter.Value == nil {
				return nil, failure.New("webhook secret unavailable")
			}
			return []byte(*out.Parameter.Value), nil
		},
	}, nil
}
