// review-retention renews stored review history independently of review admission.
package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"time"

	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/conn-castle/multi-agent-reviewer/internal/awsbody"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/retention"
)

func main() {
	logctx.Start(os.Stdout, "review-retention")
	cfg, err := awsbody.LoadConfig(context.Background())
	cutoff, cutoffErr := time.Parse(time.RFC3339, os.Getenv("MAR_REVIEW_RETENTION_CUTOFF"))
	bucket, owner, table := os.Getenv("MAR_BUCKET"), os.Getenv("MAR_AWS_ACCOUNT"), os.Getenv("MAR_LIFECYCLE_TABLE")
	if bucket == "" || owner == "" || table == "" {
		slog.Error("review_retention_startup_failed", "reason", "artifacts_bucket_account_or_lifecycle_table_unset")
		os.Exit(1)
	}
	if err != nil || cutoffErr != nil {
		slog.Error("review_retention_startup_failed", logctx.CauseOf(errors.Join(err, cutoffErr)).Attr())
		os.Exit(1)
	}
	objects := s3.NewFromConfig(cfg, func(o *s3.Options) {
		o.Retryer = retry.NewStandard(func(r *retry.StandardOptions) {
			r.MaxAttempts = 4
			r.MaxBackoff = 5 * time.Second
		})
	})
	checkpoints := retention.Store{API: dynamodb.NewFromConfig(cfg), Table: table}
	worker := retention.Worker{Objects: objects, Bucket: bucket, Owner: owner, Cutoff: cutoff, Now: time.Now,
		Checkpoints: checkpoints, ArchiveCheckpoints: checkpoints.Archive()}
	lambda.Start(logctx.LambdaWithStart(func(ctx context.Context) error {
		err := worker.Run(ctx)
		if err != nil {
			slog.ErrorContext(ctx, "review_retention_failed", "detail", err.Error(), logctx.CauseOf(err).Attr())
		}
		return err
	}))
}
