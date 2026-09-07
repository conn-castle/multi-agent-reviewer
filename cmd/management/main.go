package main

import (
	"context"
	"log"
	"os"

	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/conn-castle/multi-agent-reviewer/internal/management"
)

func main() {
	cfg, err := config.LoadDefaultConfig(context.Background())
	if err != nil {
		log.Fatal("management AWS configuration could not be loaded")
	}
	table := os.Getenv("MAR_AUTH_TABLE")
	if table == "" {
		log.Fatal("management auth table is not configured")
	}
	p := ssm.NewFromConfig(cfg)
	h := management.Handler{Store: management.DynamoStore{API: dynamodb.NewFromConfig(cfg), Table: table}, GitHub: management.NewGitHub(), Config: func(ctx context.Context) (management.Config, error) { return management.LoadConfig(ctx, p) }}
	lambda.Start(management.FunctionURL(h))
}
