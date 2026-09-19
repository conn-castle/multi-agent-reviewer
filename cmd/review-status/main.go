package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"os"
	"strconv"
	"time"

	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/ecr"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubapp"
	"github.com/conn-castle/multi-agent-reviewer/internal/launchreconcile"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewstatus"
)

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	cfg, err := config.LoadDefaultConfig(context.Background())
	if err != nil {
		log.Fatal("AWS configuration could not be loaded")
	}
	objects := s3.NewFromConfig(cfg)
	if os.Getenv("MAR_HANDLER_MODE") == "reconcile-launch" {
		reconciler := launchreconcile.Reconciler{Store: &artifacts.S3{Client: objects}, ECR: ecr.NewFromConfig(cfg), Identity: os.Getenv("MAR_RECONCILER_IDENTITY")}
		lambda.Start(reconciler.HandleRaw)
		return
	}
	appID, err := strconv.ParseInt(os.Getenv("MAR_GITHUB_APP_ID"), 10, 64)
	if err != nil || appID <= 0 {
		log.Fatal("GitHub App ID is invalid")
	}
	installation, err := strconv.ParseInt(os.Getenv("MAR_GITHUB_INSTALLATION_ID"), 10, 64)
	if err != nil || installation <= 0 {
		log.Fatal("GitHub installation ID is invalid")
	}
	parameters := ssm.NewFromConfig(cfg)
	bucket := os.Getenv("MAR_BUCKET")
	if os.Getenv("MAR_HANDLER_MODE") == "admission" {
		host := cloudstage.Host{
			Store:    &artifacts.S3{Client: objects},
			Progress: reviewprogress.DynamoStore{API: dynamodb.NewFromConfig(cfg), Table: os.Getenv("MAR_REVIEW_PROGRESS_TABLE")},
			Mint: func(ctx context.Context, owner, name string, publication bool) (string, error) {
				key, err := parameters.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String(os.Getenv("MAR_GITHUB_PRIVATE_KEY_PARAMETER")), WithDecryption: aws.Bool(true)})
				if err != nil || key.Parameter == nil || key.Parameter.Value == nil {
					return "", fmt.Errorf("admission GitHub App private key could not be read; check SSM permissions")
				}
				client := githubapp.Client{Config: githubapp.Config{Owner: owner, AppID: appID, InstallationID: installation}}
				return client.Mint(ctx, name, *key.Parameter.Value)
			},
		}
		lambda.Start(func(ctx context.Context, raw json.RawMessage) (cloudstage.AdmissionResult, error) {
			return cloudstage.Admit(ctx, raw, host)
		})
		return
	}
	reporter := reviewstatus.Reporter{
		Progress: reviewprogress.DynamoStore{API: dynamodb.NewFromConfig(cfg), Table: os.Getenv("MAR_REVIEW_PROGRESS_TABLE")},
		Evidence: &artifacts.S3{Client: objects},
		SFN:      sfn.NewFromConfig(cfg), ExecutionPrefix: os.Getenv("MAR_EXECUTION_PREFIX"), Bucket: bucket,
		Read: func(ctx context.Context, key string) ([]byte, error) {
			out, err := objects.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
			if err != nil {
				var api smithy.APIError
				if errors.As(err, &api) && api.ErrorCode() == "NoSuchKey" {
					return nil, nil
				}
				return nil, artifacts.ServiceFailure("S3", "GetObject", key, err)
			}
			defer out.Body.Close()
			raw, err := io.ReadAll(io.LimitReader(out.Body, (1<<20)+1))
			if err != nil || len(raw) > 1<<20 {
				return nil, fmt.Errorf("reporting artifact %s is unreadable or oversized", key)
			}
			return raw, nil
		},
		GitHub: func(ctx context.Context, repository string) (reviewstatus.GitHub, error) {
			owner, name, err := prepare.ParseRepository(repository)
			if err != nil {
				return reviewstatus.GitHub{}, err
			}
			key, err := parameters.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String(os.Getenv("MAR_GITHUB_PRIVATE_KEY_PARAMETER")), WithDecryption: aws.Bool(true)})
			if err != nil || key.Parameter == nil || key.Parameter.Value == nil {
				return reviewstatus.GitHub{}, fmt.Errorf("reporting GitHub App private key could not be read; check SSM permissions")
			}
			client := githubapp.Client{Config: githubapp.Config{Owner: owner, AppID: appID, InstallationID: installation}}
			token, err := client.MintReporting(ctx, name, *key.Parameter.Value)
			return reviewstatus.GitHub{Token: token, AppID: appID}, err
		},
	}
	lambda.Start(func(ctx context.Context, event reviewstatus.Event) (reviewstatus.Result, error) {
		var err error
		var result reviewstatus.Result
		for attempt := 1; attempt <= 3; attempt++ {
			result, err = reporter.ReportResult(ctx, event)
			if err == nil {
				return result, nil
			}
			log.Printf("ERROR review_status_update_failed execution=%s event_execution=%s attempt=%d error=%v", event.ExecutionARN, event.Detail.ExecutionARN, attempt, err)
			if attempt < 3 {
				timer := time.NewTimer(time.Duration(attempt) * time.Second)
				select {
				case <-ctx.Done():
					timer.Stop()
					return result, fmt.Errorf("GitHub reporting deadline exceeded")
				case <-timer.C:
				}
			}
		}
		return result, err
	})
}
