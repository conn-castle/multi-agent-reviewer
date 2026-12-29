package main

import (
	"context"
	"errors"
	"fmt"
	awslambda "github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/conn-castle/multi-agent-reviewer/internal/awsbody"
	"github.com/conn-castle/multi-agent-reviewer/internal/lifecycle"
	"github.com/conn-castle/multi-agent-reviewer/internal/lifecycleruntime"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
	"log/slog"
	"os"
	"strconv"
	"strings"

	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/rdsdata"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/deployment"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubonboarding"
	"github.com/conn-castle/multi-agent-reviewer/internal/hosted"
	"github.com/conn-castle/multi-agent-reviewer/internal/licensing"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/management"
	"github.com/conn-castle/multi-agent-reviewer/internal/managementconfig"
	"github.com/conn-castle/multi-agent-reviewer/internal/modelcatalog"
	"github.com/conn-castle/multi-agent-reviewer/internal/postgres"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

const awsConfigFailure = "MAR could not load its AWS settings; check the AWS role and region"

// startupError is a fatal startup failure with a stable log reason. Its
// message is MAR-authored; the cause is kept only for its type.
type startupError struct {
	reason, message string
	cause           error
}

func (e *startupError) Error() string { return e.message }
func (e *startupError) Unwrap() error { return e.cause }

func main() {
	mode := os.Getenv("MAR_HANDLER_MODE")
	logctx.Start(os.Stdout, loggingComponent(mode))
	slog.SetLogLoggerLevel(slog.LevelError)
	handler, err := invocation(mode)
	if err != nil {
		logStartupFailure(slog.Default(), err)
		os.Exit(1)
	}
	lambda.Start(handler)
}

func loggingComponent(mode string) string {
	switch mode {
	case "lifecycle-http", "lifecycle-worker", "lifecycle-failure", "lifecycle-replay", "lifecycle-schema-provision",
		"model-catalog-result", "authorize-review":
		return mode
	default:
		return "management"
	}
}

func invocation(mode string) (lambda.Handler, error) {
	if strings.HasPrefix(mode, "lifecycle-") {
		cfg, e := awsbody.LoadConfig(context.Background())
		if e != nil {
			return nil, &startupError{reason: "aws_config_unavailable", message: awsConfigFailure, cause: e}
		}
		handler, e := lifecycleruntime.Handler(mode, cfg, os.Getenv)
		if e != nil {
			return nil, e
		}
		if mode == "lifecycle-schema-provision" {
			return logctx.LambdaWithStart(handler), nil
		}
		return logctx.Lambda(handler), nil
	}
	if mode == "model-catalog-result" {
		cfg, err := awsbody.LoadConfig(context.Background())
		if err != nil {
			return nil, err
		}
		return logctx.LambdaWithStart(maintenance.Wrap(management.CatalogFailure(modelcatalog.DynamoStore{API: dynamodb.NewFromConfig(maintenance.Configure(cfg, os.Getenv("MAR_LIFECYCLE_TABLE"))), Table: os.Getenv("MAR_AUTH_TABLE")}), cfg, os.Getenv("MAR_LIFECYCLE_TABLE"))), nil
	}
	if mode == "authorize-review" {
		cfg, err := awsbody.LoadConfig(context.Background())
		if err != nil {
			return nil, err
		}
		p := ssm.NewFromConfig(cfg)
		store := management.DynamoStore{API: dynamodb.NewFromConfig(cfg), Table: os.Getenv("MAR_AUTH_TABLE")}
		return logctx.LambdaWithStart(func(ctx context.Context, req management.PaidAuthorization) (management.PaidAuthorizationResult, error) {
			c, err := managementconfig.LoadConfig(ctx, p)
			if err != nil {
				return management.PaidAuthorizationResult{}, err
			}
			allowed, err := management.AuthorizePaid(ctx, c, store, req.SenderID)
			return management.PaidAuthorizationResult{Allowed: allowed}, err
		}), nil
	}
	h, err := load(context.Background())
	if err != nil {
		return nil, err
	}
	rawConfig, err := awsbody.LoadConfig(context.Background())
	if err != nil {
		return nil, &startupError{reason: "aws_config_unavailable", message: awsConfigFailure, cause: err}
	}
	return logctx.Lambda(maintenance.Wrap(management.Invocation(h), rawConfig, os.Getenv("MAR_LIFECYCLE_TABLE"))), nil
}

func load(ctx context.Context) (management.Handler, error) {
	cfg, err := awsbody.LoadConfig(ctx)
	if err != nil {
		return management.Handler{}, &startupError{reason: "aws_config_unavailable", message: awsConfigFailure, cause: err}
	}
	return newHandler(cfg, os.Getenv)
}

func newHandler(cfg aws.Config, getenv func(string) string) (management.Handler, error) {
	rawCfg := cfg
	lifecycleTable, reviewMachine := getenv("MAR_LIFECYCLE_TABLE"), getenv("MAR_REVIEW_MACHINE")
	cfg = maintenance.Configure(cfg, lifecycleTable)
	table := getenv("MAR_AUTH_TABLE")
	if table == "" {
		return management.Handler{}, &startupError{reason: "auth_table_unset", message: "the management sign-in table is not configured"}
	}
	machine := getenv("MAR_CODEX_AUTH_MACHINE")
	if machine == "" && getenv("MAR_BOOTSTRAP") != "1" {
		return management.Handler{}, &startupError{reason: "codex_machine_unset", message: "Codex connection workflow is not configured"}
	}
	if reviewMachine != "" && lifecycleTable == "" {
		return management.Handler{}, &startupError{reason: "lifecycle_table_unset", message: "MAR_LIFECYCLE_TABLE is required when the review workflow is configured"}
	}
	p := ssm.NewFromConfig(cfg)
	appDynamo := dynamodb.NewFromConfig(cfg)
	store := management.DynamoStore{API: appDynamo, Table: table}
	machines := map[string]string{}
	for _, provider := range reviewsettings.Providers {
		machines[provider] = getenv("MAR_" + strings.ToUpper(provider) + "_AUTH_MACHINE")
	}
	appID, _ := strconv.ParseInt(getenv("MAR_GITHUB_APP_ID"), 10, 64)
	installationID, _ := strconv.ParseInt(getenv("MAR_GITHUB_INSTALLATION_ID"), 10, 64)
	h := management.Handler{Store: store, Readiness: githubonboarding.Client{}.InstallationCheck(p, appID, installationID), Connections: &management.Connections{Store: store, Executions: sfn.NewFromConfig(cfg), Parameters: p, Machine: machine, Machines: machines}, GitHub: management.NewGitHub(), Onboarding: githubonboarding.Handler{Parameters: p, GitHub: githubonboarding.Client{}}, Config: func(ctx context.Context) (managementconfig.Config, error) { return managementconfig.LoadConfig(ctx, p) }}
	if lifecycleTable != "" && getenv("MAR_BOOTSTRAP") != "1" {
		h.Lifecycle = &lifecycle.AWS{
			Store:   lifecycle.Store{API: dynamodb.NewFromConfig(rawCfg), Table: lifecycleTable},
			Catalog: lifecycle.Catalog{URL: getenv("MAR_CATALOG_URL")},
		}
		h.LifecycleURL = getenv("MAR_LIFECYCLE_URL")
		h.KickReplay = func(ctx context.Context) error {
			_, e := awslambda.NewFromConfig(rawCfg).Invoke(ctx, &awslambda.InvokeInput{FunctionName: aws.String(getenv("MAR_LIFECYCLE_REPLAY")), InvocationType: "Event", Payload: []byte(`{}`)})
			return e
		}
	}
	installation := githubonboarding.Installation{Parameters: p, Workflow: sfn.NewFromConfig(cfg), Builds: store}
	h.Installation = installation
	if getenv("MAR_BOOTSTRAP") == "1" {
		h.Bootstrap = true
		h.Onboarding = githubonboarding.Handler{Parameters: p, GitHub: githubonboarding.Client{}, Status: installation.Status}
		h.Setup = githubonboarding.BrowserSetup{Parameters: p, Status: installation.Status, Start: installation.ConnectGitHub}
		h.Connections = nil
		h.Readiness = nil
		return h, nil
	}
	// The final AWS update replaces bootstrap before it reports completion;
	// the installation page keeps reporting that work, read-only.
	h.Setup = githubonboarding.BrowserSetup{Parameters: p, Status: installation.Status, Final: true}
	h.Settings = reviewsettings.DynamoStore{API: store.API, Table: table}
	if reviewMachine != "" {
		artifactsStore := &artifacts.S3{Client: s3.NewFromConfig(cfg)}
		executions := sfn.NewFromConfig(cfg)
		githubHTTP := management.NewGitHub().HTTP
		pulls := &management.PullClient{AppID: appID, InstallationID: installationID, HTTP: githubHTTP, PrivateKey: func(ctx context.Context) (string, error) {
			out, err := p.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String(getenv("MAR_GITHUB_PRIVATE_KEY_PARAMETER")), WithDecryption: aws.Bool(true)})
			if err != nil {
				return "", err
			}
			if out == nil || out.Parameter == nil || out.Parameter.Value == nil {
				return "", errors.New("the GitHub App private key is missing")
			}
			return *out.Parameter.Value, nil
		}}
		h.Reviews = &management.ReviewService{History: &postgres.History{API: rdsdata.NewFromConfig(cfg), Cluster: getenv("MAR_HISTORY_CLUSTER_ARN"), Secret: getenv("MAR_HISTORY_SECRET_ARN")}, Executions: executions, Artifacts: artifactsStore, Pulls: pulls, Bucket: getenv("MAR_REVIEW_BUCKET"), Machine: reviewMachine, Outputs: func(ctx context.Context) (hosted.Outputs, error) { return hosted.LoadOutputs(ctx, p) }, Parameters: p}
		h.Reviews.Claims = &reviewprogress.DynamoStore{API: appDynamo, Table: table}
	}
	if machine := getenv("MAR_CATALOG_MACHINE"); machine != "" {
		h.Catalog = &management.ModelCatalog{Store: modelcatalog.DynamoStore{API: dynamodb.NewFromConfig(cfg), Table: table}, Connections: h.Connections, Executions: sfn.NewFromConfig(cfg), Machine: machine, Images: func(ctx context.Context) (map[string]string, error) {
			snapshot, err := hosted.LoadDeployment(ctx, p, deployment.Parameter)
			return snapshot.Images, err
		}}
		if h.Lifecycle != nil {
			h.Catalog.Barrier = h.Lifecycle.Store.Barrier()
		}
	}
	h.Licensing = &management.LicenseConnection{Store: store, Parameters: p, Client: licensing.NewClient()}
	return h, nil
}

func logStartupFailure(logger *slog.Logger, err error) {
	reason := "startup_failed"
	attrs := []any{}
	var startup *startupError
	if errors.As(err, &startup) {
		reason = startup.reason
		attrs = append(attrs, "detail", startup.message)
		if startup.cause != nil {
			attrs = append(attrs, "error_type", fmt.Sprintf("%T", startup.cause))
		}
	}
	logger.Error("management_startup_failed", append([]any{"reason", reason}, attrs...)...)
}
