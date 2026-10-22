package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/conn-castle/multi-agent-reviewer/internal/branding"
	"github.com/conn-castle/multi-agent-reviewer/internal/deployment"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubonboarding"
	"github.com/conn-castle/multi-agent-reviewer/internal/hosted"
	"github.com/conn-castle/multi-agent-reviewer/internal/licensing"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/management"
	"github.com/conn-castle/multi-agent-reviewer/internal/modelcatalog"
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
	slog.SetDefault(logctx.NewJSONLogger(os.Stdout))
	slog.SetLogLoggerLevel(slog.LevelError)
	if os.Getenv("MAR_HANDLER_MODE") == "model-catalog-result" {
		cfg, err := config.LoadDefaultConfig(context.Background())
		if err != nil {
			logStartupFailure(slog.Default(), err)
			os.Exit(1)
		}
		lambda.Start(management.CatalogFailure(modelcatalog.DynamoStore{API: dynamodb.NewFromConfig(cfg), Table: os.Getenv("MAR_AUTH_TABLE")}))
		return
	}
	if os.Getenv("MAR_HANDLER_MODE") == "authorize-review" {
		cfg, err := config.LoadDefaultConfig(context.Background())
		if err != nil {
			logStartupFailure(slog.Default(), err)
			os.Exit(1)
		}
		p := ssm.NewFromConfig(cfg)
		store := management.DynamoStore{API: dynamodb.NewFromConfig(cfg), Table: os.Getenv("MAR_AUTH_TABLE")}
		lambda.Start(func(ctx context.Context, req management.PaidAuthorization) (management.PaidAuthorizationResult, error) {
			c, err := management.LoadConfig(ctx, p)
			if err != nil {
				return management.PaidAuthorizationResult{}, err
			}
			allowed, err := management.AuthorizePaid(ctx, c, store, req.SenderID)
			return management.PaidAuthorizationResult{Allowed: allowed}, err
		})
		return
	}
	h, err := load(context.Background())
	if err != nil {
		logStartupFailure(slog.Default(), err)
		os.Exit(1)
	}
	lambda.Start(management.Invocation(h))
}

func load(ctx context.Context) (management.Handler, error) {
	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		return management.Handler{}, &startupError{reason: "aws_config_unavailable", message: "management AWS configuration could not be loaded", cause: err}
	}
	return newHandler(cfg, os.Getenv)
}

func newHandler(cfg aws.Config, getenv func(string) string) (management.Handler, error) {
	table := getenv("MAR_AUTH_TABLE")
	if table == "" {
		return management.Handler{}, &startupError{reason: "auth_table_unset", message: "management auth table is not configured"}
	}
	machine := getenv("MAR_CODEX_AUTH_MACHINE")
	if machine == "" && getenv("MAR_BOOTSTRAP") != "1" {
		return management.Handler{}, &startupError{reason: "codex_machine_unset", message: "Codex connection workflow is not configured"}
	}
	p := ssm.NewFromConfig(cfg)
	store := management.DynamoStore{API: dynamodb.NewFromConfig(cfg), Table: table}
	machines := map[string]string{}
	for _, provider := range reviewsettings.Providers {
		machines[provider] = getenv("MAR_" + strings.ToUpper(provider) + "_AUTH_MACHINE")
	}
	appID, _ := strconv.ParseInt(getenv("MAR_GITHUB_APP_ID"), 10, 64)
	installationID, _ := strconv.ParseInt(getenv("MAR_GITHUB_INSTALLATION_ID"), 10, 64)
	h := management.Handler{Store: store, Readiness: githubonboarding.Client{}.InstallationCheck(p, appID, installationID), Connections: &management.Connections{Store: store, Executions: sfn.NewFromConfig(cfg), Parameters: p, Machine: machine, Machines: machines}, GitHub: management.NewGitHub(), Onboarding: githubonboarding.Handler{Parameters: p, GitHub: githubonboarding.Client{}}, Config: func(ctx context.Context) (management.Config, error) { return management.LoadConfig(ctx, p) }}
	h.SetupContext = func(r *http.Request) (branding.Installation, error) {
		return githubonboarding.SetupInstallation(r, p, time.Now())
	}
	h.Installation = func(ctx context.Context) (branding.Installation, error) {
		var identity githubonboarding.BrowserIdentity
		err := githubonboarding.ReadSetup(ctx, p, "identity", &identity)
		// CLI installations have no browser setup identity.
		if errors.Is(err, management.ErrMissing) {
			return branding.Installation{}, nil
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
	h.Settings = reviewsettings.DynamoStore{API: store.API, Table: table}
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
