package cloudstage

import (
	"context"
	"errors"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/conn-castle/multi-agent-reviewer/internal/awsbody"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubapp"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

type Host struct {
	ResolveIdentity func(context.Context, string, string, int) (prepare.PullIdentity, error)
	CompareChanges  func(context.Context, string, string, string, string) (bool, error)
	EvaluateLicense func(context.Context, LicenseCheckRequest) (LicenseCheckResult, error)
	Progress        reviewprogress.Store
	Schemas         func() (findings.OperationSchemas, error)
	Store           artifacts.Store
	Now             func() time.Time
	Prepare         func(context.Context, prepare.Request, prepare.Deps) (prepare.Result, error)
	Lookup          func(string) (string, bool)
	Mint            func(ctx context.Context, owner, repo string, publication bool) (string, error)
	// Preparation Lambda owns a private workspace and token-scoped runner.
	PrepareRoot   string
	TokenRunner   func(string) prepare.Runner
	CheckAlive    func(context.Context) error
	CapacityCheck func(string, error) bool
	// ReviewerConfig and PrepareRuntime default to StageReviewerConfig and
	// PrepareNativeRuntime. Tests replace them to run the hosted review path
	// without the container's fixed provider paths and native UID.
	ReviewerConfig func(provider string) (reviewer.Config, error)
	PrepareRuntime func() error
	// AuthorizeWrite defaults to the lifecycle check of MAR_LIFECYCLE_TABLE,
	// the same check maintenance.Configure gives the task's AWS clients.
	AuthorizeWrite func(context.Context) error
	// TaskIdentity returns this task's ARN. The container supplies its one
	// identity reader, which reads ECS metadata only until a read succeeds. It
	// defaults to telemetry.TaskARN.
	TaskIdentity func(context.Context) (string, error)
}

// writeCheck returns the lifecycle check for writes outside the AWS SDK, or
// nil where no lifecycle is configured (local runs), as Configure does.
func (h Host) writeCheck(ctx context.Context) (func(context.Context) error, error) {
	if h.AuthorizeWrite != nil {
		return h.AuthorizeWrite, nil
	}
	table, _ := h.Lookup("MAR_LIFECYCLE_TABLE")
	if table == "" {
		return nil, nil
	}
	cfg, err := awsbody.LoadConfig(ctx)
	if err != nil {
		return nil, err
	}
	return maintenance.Store{API: dynamodb.NewFromConfig(cfg), Table: table}.AuthorizeWrite, nil
}

func (h Host) loadProgress(ctx context.Context) (reviewprogress.Store, error) {
	if h.Progress != nil {
		return h.Progress, nil
	}
	table, ok := h.Lookup("MAR_REVIEW_PROGRESS_TABLE")
	if !ok || table == "" {
		return nil, failure.New("MAR_REVIEW_PROGRESS_TABLE is not configured")
	}
	cfg, err := awsbody.LoadConfig(ctx)
	if err != nil {
		return nil, err
	}
	lifecycleTable, _ := h.Lookup("MAR_LIFECYCLE_TABLE")
	return reviewprogress.DynamoStore{API: dynamodb.NewFromConfig(maintenance.Configure(cfg, os.Getenv("MAR_LIFECYCLE_TABLE"))), Table: table, LifecycleTable: lifecycleTable}, nil
}

func (h Host) defaults() Host {
	if h.PrepareRoot == "" {
		h.PrepareRoot = prepareWorkRoot
	}
	if h.Schemas == nil {
		h.Schemas = loadFindingsSchemas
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
	if h.ReviewerConfig == nil {
		h.ReviewerConfig = StageReviewerConfig
	}
	if h.PrepareRuntime == nil {
		h.PrepareRuntime = PrepareNativeRuntime
	}
	if h.TaskIdentity == nil {
		h.TaskIdentity = telemetry.TaskARN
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
		return githubapp.Client{}, "", failure.New("GitHub App private key is not configured")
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
		return 0, failure.New(name + " is not configured")
	}
	n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
	if err != nil || n <= 0 {
		return 0, failure.New(name + " is not configured")
	}
	return n, nil
}

func selectionFor(provider string) stage.Selection {
	if sel, ok := stage.DefaultSelections[provider]; ok {
		return sel
	}
	return stage.DefaultSelections[reviewer.Codex]
}

func runSelection(manifest prepare.Manifest, provider string, expectedProvider ...string) (stage.Selection, error) {
	return RunSelection(manifest, provider, expectedProvider...)
}

// RunSelection verifies and returns the reviewer's frozen selection.
func RunSelection(manifest prepare.Manifest, provider string, expectedProvider ...string) (stage.Selection, error) {
	if !slices.Contains(manifest.ReviewerIDs(), provider) {
		return stage.Selection{}, failure.New("this reviewer was not selected for this run")
	}
	if manifest.Settings == nil {
		if len(expectedProvider) > 0 && expectedProvider[0] != provider {
			return stage.Selection{}, failure.New("this reviewer's provider does not match the settings saved for this run")
		}
		return selectionFor(provider), nil
	}
	item, ok := manifest.Settings.Settings.FindInstance(provider)
	if !ok || !item.Enabled {
		return stage.Selection{}, failure.New("this reviewer is turned off in the settings saved for this run")
	}
	if len(expectedProvider) > 0 && item.Provider != expectedProvider[0] {
		return stage.Selection{}, failure.New("this reviewer's provider does not match the settings saved for this run")
	}
	return item.Selection, nil
}

func writeGHToken(token string) error {
	return os.Setenv("GH_TOKEN", token)
}

// errStageDeadline identifies expiry of the stage's own bound, as distinct
// from orchestration stopping the task (signal cancellation).
var errStageDeadline = errors.New("this step ran out of time")

// ErrLocalExecutionCeiling names a local safety cap, never AWS's original hour.
var ErrLocalExecutionCeiling = errors.New("the review reached its one-hour limit")

func withStageTimeout(ctx context.Context, limit time.Duration) (context.Context, context.CancelFunc) {
	bounded, cancel := context.WithTimeoutCause(ctx, limit, errStageDeadline)
	return logctx.WithStopCause(bounded, "stage_deadline", errStageDeadline), cancel
}

// logEndedDeadline records which bound ended model work, if any: the stage
// deadline, or cancellation by the task runtime (orchestration timeout/stop).
func logEndedDeadline(ctx context.Context, level slog.Level, attrs ...any) {
	if ctx.Err() == nil {
		return
	}
	ended := "task_canceled"
	if errors.Is(context.Cause(ctx), errStageDeadline) {
		ended = "stage_deadline"
	} else if errors.Is(context.Cause(ctx), ErrExecutionDeadline) {
		ended = "execution_deadline"
	} else if errors.Is(context.Cause(ctx), ErrLocalExecutionCeiling) {
		ended = "local_execution_ceiling"
	}
	slog.Log(ctx, level, "stage_deadline_ended_work", append([]any{"deadline", ended}, attrs...)...)
}

func loadFindingsSchemas() (findings.OperationSchemas, error) {
	schemas, err := findings.LoadOperationSchemas("/opt/mar/schemas")
	if err != nil {
		return findings.OperationSchemas{}, reviewerClass(reviewer.Codex, reviewer.LaunchFailed, "schema", "a required MAR schema file is missing; check the MAR worker image")
	}
	return schemas, nil
}

// ExecutionDeadlineFailure is the Lambda error retained by SFN history when
// the original execution's hour is exhausted (including a redrive).
const ExecutionDeadlineFailure = "ExecutionDeadline.timed_out"
const ExecutionDeadlineMessage = "the review reached its one-hour limit; start a new review"

// ExecutionClockSkewAllowance validates remote clocks; it grants no work time.
const ExecutionClockSkewAllowance = 5 * time.Second

// ExecutionContext consumes host-only metadata, derived by SFN from the
// original Execution.StartTime. It is deliberately absent for local stages,
// native login, and asynchronous terminal reporting.
func ExecutionContext(ctx context.Context, value string) (context.Context, context.CancelFunc, error) {
	if value == "" {
		return ctx, func() {}, nil
	}
	deadline, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return ctx, func() {}, &reviewer.Error{Classification: reviewer.InvalidRequest, Phase: "execution_deadline", Message: "the review's end time is invalid; check the logs for this run"}
	}
	// Forward skew is a validation allowance, never additional work time.
	if deadline.After(time.Now().Add(time.Hour + ExecutionClockSkewAllowance)) {
		return ctx, func() {}, &reviewer.Error{Classification: reviewer.InvalidRequest, Phase: "execution_deadline", Message: "the review's end time is more than one hour away; check that the worker's clock is correct"}
	}
	// The timestamp comes from the orchestration clock. Keep the original
	// absolute bound and a local one-hour ceiling; clock skew can only shorten
	// work, never reject a valid timestamp or grant more time.
	local, cancelLocal := context.WithTimeoutCause(ctx, time.Hour, ErrLocalExecutionCeiling)
	local = logctx.WithStopCause(local, "local_execution_ceiling", ErrLocalExecutionCeiling)
	bounded, cancelExecution := WithExecutionDeadline(local, deadline)
	cancel := func() { cancelExecution(); cancelLocal() }
	if !time.Now().Before(deadline) {
		cancel()
		return ctx, func() {}, &reviewer.Error{Classification: reviewer.TimedOut, Phase: "execution_deadline", Message: ExecutionDeadlineMessage, Cause: context.DeadlineExceeded}
	}
	return bounded, cancel, nil
}

// executionDeadlineKey carries the original execution cap across the host and
// Lambda stage contexts without confusing it with an individual stage timeout.
type executionDeadlineKey struct{}

var ErrExecutionDeadline = errors.New("the review reached its one-hour limit")

func WithExecutionDeadline(ctx context.Context, deadline time.Time) (context.Context, context.CancelFunc) {
	if prior, ok := ctx.Value(executionDeadlineKey{}).(time.Time); ok && prior.Before(deadline) {
		deadline = prior
	}
	ctx = context.WithValue(ctx, executionDeadlineKey{}, deadline)
	bounded, cancel := context.WithDeadlineCause(ctx, deadline, ErrExecutionDeadline)
	return logctx.WithStopCause(bounded, "execution_deadline", ErrExecutionDeadline), cancel
}

// ExecutionBound identifies the original cap without confusing it with an
// individual native or Lambda stage's timeout.
func ExecutionBound(ctx context.Context) (time.Time, bool) {
	deadline, ok := ctx.Value(executionDeadlineKey{}).(time.Time)
	return deadline, ok
}

func (h Host) checkAlive(ctx context.Context) error {
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	if h.CheckAlive != nil {
		return h.CheckAlive(ctx)
	}
	return nil
}
