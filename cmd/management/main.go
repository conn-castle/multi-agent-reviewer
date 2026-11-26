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
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/rdsdata"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/branding"
	"github.com/conn-castle/multi-agent-reviewer/internal/deployment"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubonboarding"
	"github.com/conn-castle/multi-agent-reviewer/internal/hosted"
	"github.com/conn-castle/multi-agent-reviewer/internal/licensing"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/management"
	"github.com/conn-castle/multi-agent-reviewer/internal/modelcatalog"
	"github.com/conn-castle/multi-agent-reviewer/internal/postgres"
	"github.com/conn-castle/multi-agent-reviewer/internal/retention"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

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
		"model-catalog-result", "authorize-review", "history-reader-provision":
		return mode
	default:
		return "management"
	}
}

func invocation(mode string) (lambda.Handler, error) {
	if strings.HasPrefix(mode, "lifecycle-") {
		cfg, e := awsbody.LoadConfig(context.Background())
		if e != nil {
			return nil, &startupError{reason: "aws_config_unavailable", message: "management AWS configuration could not be loaded", cause: e}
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
	if mode == "history-reader-provision" {
		cfg, err := awsbody.LoadConfig(context.Background())
		if err != nil {
			return nil, err
		}
		p := readerProvisioning{Secrets: secretsmanager.NewFromConfig(cfg), ReaderSecret: os.Getenv("MAR_HISTORY_READER_SECRET_ARN"), Provisioner: postgres.ReaderProvisioner{
			API: rdsdata.NewFromConfig(cfg), Cluster: os.Getenv("MAR_HISTORY_CLUSTER_ARN"), MasterSecret: os.Getenv("MAR_HISTORY_MASTER_SECRET_ARN"), Database: "mar",
		}}
		return logctx.Lambda(logctx.CloudFormation(p.handle)), nil
	}
	if mode == "authorize-review" {
		cfg, err := awsbody.LoadConfig(context.Background())
		if err != nil {
			return nil, err
		}
		p := ssm.NewFromConfig(cfg)
		store := management.DynamoStore{API: dynamodb.NewFromConfig(cfg), Table: os.Getenv("MAR_AUTH_TABLE")}
		return logctx.LambdaWithStart(func(ctx context.Context, req management.PaidAuthorization) (management.PaidAuthorizationResult, error) {
			c, err := management.LoadConfig(ctx, p)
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
		return nil, &startupError{reason: "aws_config_unavailable", message: "management AWS configuration could not be loaded", cause: err}
	}
	return logctx.Lambda(maintenance.Wrap(management.Invocation(h), rawConfig, os.Getenv("MAR_LIFECYCLE_TABLE"))), nil
}

func load(ctx context.Context) (management.Handler, error) {
	cfg, err := awsbody.LoadConfig(ctx)
	if err != nil {
		return management.Handler{}, &startupError{reason: "aws_config_unavailable", message: "management AWS configuration could not be loaded", cause: err}
	}
	return newHandler(cfg, os.Getenv)
}

// installationComplete treats the durable completed progress record as
// canonical. Step Functions deletes closed execution history after its
// retention period, so absent history or a removed installer workflow cannot
// undo a recorded completion. Newer installer work that is running,
// unconfirmed or failed still means the installation is not complete.
func installationComplete(ctx context.Context, readProgress func(context.Context) (githubonboarding.BrowserProgress, error), status func(context.Context) (githubonboarding.BuildStatus, error)) (bool, string, error) {
	deployed := "The application infrastructure is deployed in your AWS account."
	progress, err := readProgress(ctx)
	missing := errors.Is(err, management.ErrMissing)
	if err != nil && !missing {
		return false, "Installation status could not be read.", err
	}
	current, err := status(ctx)
	if missing {
		// Older installations may have no browser setup records. A browser
		// installation records progress first, so without it only installer
		// work that is still running, unconfirmed or failed means incomplete.
		switch {
		case errors.Is(err, management.ErrMissing):
			return true, deployed, nil
		case err != nil:
			return false, "Installation workflow status could not be read.", err
		case current.State == "" || current.State == "WORKFLOW_MISSING" || current.State == "SUCCEEDED":
			return true, deployed, nil
		default:
			return false, "Installation is not confirmed complete. Open installation progress to check it.", nil
		}
	}
	if err != nil {
		return false, "Installation workflow status could not be read.", err
	}
	switch current.State {
	case "SUCCEEDED":
		// The final worker records completion before its execution succeeds.
		if progress, err = readProgress(ctx); err != nil {
			return false, "Installation status could not be read.", err
		}
	case "", "WORKFLOW_MISSING":
		// No retained installer execution remains; the durable record decides.
	default:
		return false, progress.Message, nil
	}
	return progress.Phase == "complete", progress.Message, nil
}

func newHandler(cfg aws.Config, getenv func(string) string) (management.Handler, error) {
	rawCfg := cfg
	cfg = maintenance.Configure(cfg, getenv("MAR_LIFECYCLE_TABLE"))
	table := getenv("MAR_AUTH_TABLE")
	if table == "" {
		return management.Handler{}, &startupError{reason: "auth_table_unset", message: "management auth table is not configured"}
	}
	machine := getenv("MAR_CODEX_AUTH_MACHINE")
	if machine == "" && getenv("MAR_BOOTSTRAP") != "1" {
		return management.Handler{}, &startupError{reason: "codex_machine_unset", message: "Codex connection workflow is not configured"}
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
	h := management.Handler{Store: store, Readiness: githubonboarding.Client{}.InstallationCheck(p, appID, installationID), Connections: &management.Connections{Store: store, Executions: sfn.NewFromConfig(cfg), Parameters: p, Machine: machine, Machines: machines}, GitHub: management.NewGitHub(), Onboarding: githubonboarding.Handler{Parameters: p, GitHub: githubonboarding.Client{}}, Config: func(ctx context.Context) (management.Config, error) { return management.LoadConfig(ctx, p) }}
	if getenv("MAR_LIFECYCLE_TABLE") != "" && getenv("MAR_BOOTSTRAP") != "1" {
		h.Lifecycle = lifecycle.NewAWS(rawCfg, getenv)
		h.LifecycleURL = getenv("MAR_LIFECYCLE_URL")
		h.KickReplay = func(ctx context.Context) error {
			_, e := awslambda.NewFromConfig(rawCfg).Invoke(ctx, &awslambda.InvokeInput{FunctionName: aws.String(getenv("MAR_LIFECYCLE_REPLAY")), InvocationType: "Event", Payload: []byte(`{}`)})
			return e
		}
	}
	if activated := getenv("MAR_REVIEW_RETENTION_ACTIVATED"); activated != "" {
		var err error
		h.RetentionActivated, err = time.Parse(time.RFC3339, activated)
		if err != nil {
			return management.Handler{}, &startupError{reason: "retention_activation_invalid", message: "review retention activation time is invalid", cause: err}
		}
		checkpoints := retention.Store{API: dynamodb.NewFromConfig(rawCfg), Table: getenv("MAR_LIFECYCLE_TABLE")}
		h.RetentionCheckpoint = checkpoints.Read
		h.ArchiveRetentionCheckpoint = checkpoints.Archive().Read
	}
	h.SetupContext = func(r *http.Request) (branding.Installation, error) {
		return githubonboarding.SetupInstallation(r, p, time.Now())
	}
	h.Installation = func(ctx context.Context) (branding.Installation, error) {
		var identity githubonboarding.BrowserIdentity
		err := githubonboarding.ReadSetup(ctx, p, "identity", &identity)
		// Older installations may have no browser setup identity.
		if errors.Is(err, management.ErrMissing) {
			return branding.Installation{Account: getenv("MAR_AWS_ACCOUNT"), Region: cfg.Region}, nil
		}
		return branding.Installation{Account: identity.Account, Region: identity.Region, Administrator: identity.Admin.Login}, err
	}
	// The installer workflow's state, read by both function modes.
	setupStatus := func(ctx context.Context) (githubonboarding.BuildStatus, error) {
		var identity githubonboarding.BrowserIdentity
		if err := githubonboarding.ReadSetup(ctx, p, "identity", &identity); err != nil {
			return githubonboarding.BuildStatus{}, err
		}
		return githubonboarding.BrowserBuildStatus(ctx, sfn.NewFromConfig(cfg), p, store, identity.Release)
	}
	if getenv("MAR_BOOTSTRAP") == "1" {
		h.Bootstrap = true
		h.Onboarding = githubonboarding.Handler{Parameters: p, GitHub: githubonboarding.Client{}, Status: setupStatus}
		h.Setup = githubonboarding.BrowserSetup{Parameters: p, Status: setupStatus, Start: func(ctx context.Context) error {
			var identity githubonboarding.BrowserIdentity
			if err := githubonboarding.ReadSetup(ctx, p, "identity", &identity); err != nil {
				return err
			}
			var connected string
			if err := githubonboarding.ReadSetup(ctx, p, "github-connected", &connected); err == nil && connected == identity.Release {
				return nil
			} else if err != nil && !errors.Is(err, management.ErrMissing) {
				return err
			}
			return githubonboarding.StartBrowserBuild(ctx, sfn.NewFromConfig(cfg), p, store, identity.Release, "github")
		}}
		h.Connections = nil
		h.Readiness = nil
		h.SetupReady = func(ctx context.Context) (bool, error) {
			var identity githubonboarding.BrowserIdentity
			if err := githubonboarding.ReadSetup(ctx, p, "identity", &identity); err != nil {
				return false, err
			}
			var connected string
			err := githubonboarding.ReadSetup(ctx, p, "github-connected", &connected)
			if errors.Is(err, management.ErrMissing) {
				return false, nil
			}
			return connected == identity.Release, err
		}
		h.CompleteSetup = func(ctx context.Context) error {
			var identity githubonboarding.BrowserIdentity
			if err := githubonboarding.ReadSetup(ctx, p, "identity", &identity); err != nil {
				return err
			}
			config, err := management.LoadConfig(ctx, p)
			if err != nil {
				return err
			}
			if config.Owner.ID != identity.Admin.ID {
				return errors.New("installation administrator does not match AWS approval")
			}
			var connected string
			if err := githubonboarding.ReadSetup(ctx, p, "github-connected", &connected); err != nil {
				return err
			}
			if connected != identity.Release {
				return errors.New("GitHub connection is not complete for this release")
			}
			// Repeating the same confirmation is harmless; it grants no access
			// outside this immutable release/administrator association.
			if err := githubonboarding.WriteSetup(ctx, p, "complete", identity.Release, true); err != nil {
				return err
			}
			return githubonboarding.StartBrowserBuild(ctx, sfn.NewFromConfig(cfg), p, store, identity.Release, "complete")
		}
		return h, nil
	}
	// The final AWS update replaces bootstrap before it reports completion;
	// the installation page keeps reporting that work, read-only.
	h.Setup = githubonboarding.BrowserSetup{Parameters: p, Status: setupStatus, Final: true}
	h.InstallationComplete = func(ctx context.Context) (bool, string, error) {
		return installationComplete(ctx, func(ctx context.Context) (githubonboarding.BrowserProgress, error) {
			var progress githubonboarding.BrowserProgress
			err := githubonboarding.ReadSetup(ctx, p, "progress", &progress)
			return progress, err
		}, setupStatus)
	}
	h.Settings = reviewsettings.DynamoStore{API: store.API, Table: table}
	if machine := getenv("MAR_REVIEW_MACHINE"); machine != "" {
		artifactsStore := &artifacts.S3{Client: s3.NewFromConfig(cfg)}
		executions := sfn.NewFromConfig(cfg)
		githubHTTP := management.NewGitHub().HTTP
		pulls := &management.PullClient{AppID: appID, InstallationID: installationID, HTTP: githubHTTP, PrivateKey: func(ctx context.Context) (string, error) {
			out, err := p.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String(getenv("MAR_GITHUB_PRIVATE_KEY_PARAMETER")), WithDecryption: aws.Bool(true)})
			if err != nil {
				return "", err
			}
			if out == nil || out.Parameter == nil || out.Parameter.Value == nil {
				return "", errors.New("GitHub App private key is absent")
			}
			return *out.Parameter.Value, nil
		}}
		h.Reviews = &management.ReviewService{History: &postgres.History{API: rdsdata.NewFromConfig(cfg), Cluster: getenv("MAR_HISTORY_CLUSTER_ARN"), Secret: getenv("MAR_HISTORY_SECRET_ARN")}, Executions: executions, Artifacts: artifactsStore, Pulls: pulls, Bucket: getenv("MAR_REVIEW_BUCKET"), Machine: machine, Outputs: func(ctx context.Context) (hosted.Outputs, error) { return hosted.LoadOutputs(ctx, p) }, Clients: hosted.Clients{Store: artifactsStore, SSM: p, SFN: executions, Dynamo: store.API}}
		h.Reviews.Claims = &reviewprogress.DynamoStore{API: appDynamo, Table: table}
	}
	if machine := getenv("MAR_CATALOG_MACHINE"); machine != "" {
		h.Catalog = &management.ModelCatalog{Store: modelcatalog.DynamoStore{API: dynamodb.NewFromConfig(cfg), Table: table}, Connections: h.Connections, Executions: sfn.NewFromConfig(cfg), Machine: machine, Images: func(ctx context.Context) (map[string]string, error) {
			snapshot, err := hosted.LoadDeployment(ctx, p, deployment.Parameter)
			return snapshot.Images, err
		}}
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
