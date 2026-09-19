package main

import (
	"context"
	"errors"
	"log"
	"log/slog"
	"os"
	"strconv"

	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/deployment"
	"github.com/conn-castle/multi-agent-reviewer/internal/hosted"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
	"github.com/conn-castle/multi-agent-reviewer/internal/webhook"
)

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	cfg, err := config.LoadDefaultConfig(context.Background())
	if err != nil {
		log.Fatalf("AWS configuration could not be loaded: %v", err)
	}
	installation, err := strconv.ParseInt(os.Getenv("MAR_GITHUB_INSTALLATION_ID"), 10, 64)
	if err != nil || installation < 0 {
		log.Fatal("GitHub installation configuration is invalid")
	}
	parameters := ssm.NewFromConfig(cfg)
	if os.Getenv("MAR_DEPLOYMENT_PARAMETER") != deployment.Parameter {
		log.Fatal("deployment snapshot parameter configuration is invalid")
	}
	handler := webhook.Handler{SFN: sfn.NewFromConfig(cfg), Machine: os.Getenv("MAR_STATE_MACHINE_ARN"), Bucket: os.Getenv("MAR_BUCKET"), InstallationID: installation,
		Deployment: func(ctx context.Context) (deployment.Snapshot, error) {
			return hosted.LoadDeployment(ctx, parameters, deployment.Parameter)
		},
		Store:    &artifacts.S3{Client: s3.NewFromConfig(cfg)},
		Settings: reviewsettings.DynamoStore{API: dynamodb.NewFromConfig(cfg), Table: os.Getenv("MAR_AUTH_TABLE")},
		Secret: func(ctx context.Context) ([]byte, error) {
			out, err := parameters.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String(os.Getenv("MAR_WEBHOOK_SECRET_PARAMETER")), WithDecryption: aws.Bool(true)})
			if err != nil {
				return nil, err
			}
			if out.Parameter == nil || out.Parameter.Value == nil {
				return nil, errors.New("webhook secret unavailable")
			}
			return []byte(*out.Parameter.Value), nil
		},
	}
	lambda.Start(handler.Handle)
}
