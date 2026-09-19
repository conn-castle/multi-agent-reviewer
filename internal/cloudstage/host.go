package cloudstage

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/containerrun"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubapp"
	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
)

type Host struct {
	ResolveIdentity func(context.Context, string, string, int) (prepare.PullIdentity, error)
	Progress        reviewprogress.Store
	Schemas         func() (normalize.OperationSchemas, error)
	Store           artifacts.Store
	Now             func() time.Time
	Prepare         func(context.Context, prepare.Request, prepare.Deps) (prepare.Result, error)
	Lookup          func(string) (string, bool)
	Mint            func(ctx context.Context, owner, repo string, publication bool) (string, error)
}

func (h Host) loadProgress(ctx context.Context) (reviewprogress.Store, error) {
	if h.Progress != nil {
		return h.Progress, nil
	}
	table, ok := h.Lookup("MAR_REVIEW_PROGRESS_TABLE")
	if !ok || table == "" {
		return nil, fmt.Errorf("MAR_REVIEW_PROGRESS_TABLE is not configured")
	}
	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		return nil, err
	}
	return reviewprogress.DynamoStore{API: dynamodb.NewFromConfig(cfg), Table: table}, nil
}

func (h Host) defaults() Host {
	if h.Schemas == nil {
		h.Schemas = loadNormalizationSchemas
	}
	if h.Now == nil {
		h.Now = func() time.Time { return time.Now().UTC() }
	}
	if h.Prepare == nil {
		h.Prepare = prepare.Prepare
	}
	if h.Lookup == nil {
		h.Lookup = os.LookupEnv
	}
	return h
}

func (h Host) loadStore(ctx context.Context) (artifacts.Store, error) {
	if h.Store != nil {
		return h.Store, nil
	}
	store, _, err := artifacts.LoadDefault(ctx)
	return store, err
}

func (h Host) githubClient() (githubapp.Client, string, error) {
	appID, err := parseIntEnv(h.Lookup, "MAR_GITHUB_APP_ID")
	if err != nil {
		return githubapp.Client{}, "", err
	}
	installationID, err := parseIntEnv(h.Lookup, "MAR_GITHUB_INSTALLATION_ID")
	if err != nil {
		return githubapp.Client{}, "", err
	}
	key, ok := h.Lookup("MAR_GITHUB_APP_PRIVATE_KEY")
	if !ok || strings.TrimSpace(key) == "" {
		return githubapp.Client{}, "", fmt.Errorf("GitHub App private key is not configured")
	}
	return githubapp.Client{Config: githubapp.Config{AppID: appID, InstallationID: installationID}}, key, nil
}

func (h Host) mintToken(ctx context.Context, owner, repo string, publication bool) (string, error) {
	if h.Mint != nil {
		return h.Mint(ctx, owner, repo, publication)
	}
	client, key, err := h.githubClient()
	if err != nil {
		return "", err
	}
	client.Config.Owner = owner
	if publication {
		return client.MintPublication(ctx, repo, key)
	}
	return client.Mint(ctx, repo, key)
}

func parseIntEnv(lookup func(string) (string, bool), name string) (int64, error) {
	value, ok := lookup(name)
	if !ok || strings.TrimSpace(value) == "" {
		return 0, fmt.Errorf("%s is not configured", name)
	}
	n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("%s is not configured", name)
	}
	return n, nil
}

func selectionFor(provider string) containerrun.Selection {
	if sel, ok := containerrun.Defaults[provider]; ok {
		return sel
	}
	return containerrun.Defaults[reviewer.Codex]
}

func runSelection(manifest prepare.Manifest, provider string, expectedProvider ...string) (containerrun.Selection, error) {
	if !slices.Contains(manifest.ReviewerIDs(), provider) {
		return containerrun.Selection{}, fmt.Errorf("reviewer is not selected for this run")
	}
	if manifest.Settings == nil {
		if len(expectedProvider) > 0 && expectedProvider[0] != provider {
			return containerrun.Selection{}, fmt.Errorf("reviewer provider does not match run settings")
		}
		return selectionFor(provider), nil
	}
	item, ok := manifest.Settings.Settings.FindInstance(provider)
	if !ok || !item.Enabled {
		return containerrun.Selection{}, fmt.Errorf("reviewer is disabled in run settings")
	}
	if len(expectedProvider) > 0 && item.Provider != expectedProvider[0] {
		return containerrun.Selection{}, fmt.Errorf("reviewer provider does not match run settings")
	}
	return item.Selection, nil
}

func writeGHToken(token string) error {
	return os.Setenv("GH_TOKEN", token)
}

func withStageTimeout(ctx context.Context, limit time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, limit)
}

func loadNormalizationSchemas() (normalize.OperationSchemas, error) {
	schemas, err := normalize.LoadOperationSchemas("/opt/mar/schemas")
	if err != nil {
		return normalize.OperationSchemas{}, reviewerClass(reviewer.Codex, reviewer.LaunchFailed, "schema", "normalized review schema is missing")
	}
	return schemas, nil
}
