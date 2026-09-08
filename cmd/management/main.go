package main

import (
	"context"
	"log"
	"os"

	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubonboarding"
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
	store := management.DynamoStore{API: dynamodb.NewFromConfig(cfg), Table: table}
	machine := os.Getenv("MAR_CODEX_AUTH_MACHINE")
	if machine == "" {
		log.Fatal("Codex connection workflow is not configured")
	}
	h := management.Handler{Store: store, Connections: &management.Connections{Store: store, Executions: sfn.NewFromConfig(cfg), Parameters: p, Machine: machine}, GitHub: management.NewGitHub(), Onboarding: githubonboarding.Handler{Parameters: p, GitHub: githubonboarding.Client{}}, Config: func(ctx context.Context) (management.Config, error) { return management.LoadConfig(ctx, p) }}
	lambda.Start(management.FunctionURL(h))
}
