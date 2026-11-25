package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	"github.com/conn-castle/multi-agent-reviewer/internal/awsbody"
	"github.com/conn-castle/multi-agent-reviewer/internal/lifecycle"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/agentoutput"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/demo"
	"github.com/conn-castle/multi-agent-reviewer/internal/ecscompletion"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"github.com/conn-castle/multi-agent-reviewer/internal/hosted"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/postgres"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/publish"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewpr"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
	"github.com/conn-castle/multi-agent-reviewer/internal/stageprogress"
)

func main() { os.Exit(runMain(telemetry.TaskARN)) }

func runMain(readTaskARN func(context.Context) (string, error)) int {
	identity := &taskIdentity{read: readTaskARN}
	if len(os.Args) < 2 || (os.Args[1] != "findings" && os.Args[1] != "groups") {
		// Structured diagnostics go to stderr; stdout stays reserved for
		// machine or human output. The submission tools' stderr is read by the
		// model and stays plain.
		logctx.Start(os.Stderr, loggingComponent(os.Args[1:]))
	}
	if len(os.Args) < 2 {
		return commandInvalid("", usageFailure("missing_command", "a command is required; run 'reviewer help' for usage"))
	}
	switch os.Args[1] {
	case "lifecycle-sql":
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		ctx = logctx.With(ctx, "update_operation_id", logctx.Token(os.Getenv("MAR_LIFECYCLE_OPERATION")), "stack_arn", logctx.CloudFormationID(os.Getenv("MAR_INIT_STACK_ARN")))
		ctx, _ = stageprogress.With(ctx, false)
		logctx.Phase(ctx, "task_start")
		attachTaskIdentity(ctx, identity)
		defer telemetry.StartTaskResources(ctx)()
		ctx, cancel := lifecycle.SQLDeadline(ctx)
		defer cancel()
		cfg, e := awsbody.LoadConfig(ctx)
		if e == nil {
			e = lifecycle.RunSQL(ctx, lifecycle.NewAWS(cfg, os.Getenv), os.Getenv)
		}
		if e != nil {
			slog.Error("lifecycle_sql_failed", "reason", lifecycle.SafeDiagnostic(e))
			return 1
		}
		return 0

	case "findings":
		return findings.RunFindingTool(os.Args[2:], os.Stdin, os.Stdout, os.Stderr, os.Getenv)
	case "groups":
		return findings.RunGroupTool(os.Args[2:], os.Stdin, os.Stdout, os.Stderr, os.Getenv)
	case "demo-native":
		return runDemo(os.Args[2:])
	case "review-pr":
		return runReviewPR(os.Args[2:])
	case "review":
		return runReview(os.Args[2:])
	case "normalize":
		return runFindingsAgentCommand(os.Args[2:])
	case "finalize":
		return runPublish(os.Args[2:])
	case "cloud-stage":
		return runCloudStage(os.Args[2:], identity)
	case "hosted-start":
		return runHostedStart(os.Args[2:])
	case "hosted-auth":
		return runHostedAuth(os.Args[2:])
	case "hosted-fixture":
		return runHostedFixture(os.Args[2:])
	case "-h", "--help", "help":
		usage(os.Stdout)
	default:
		// The operator's text is not echoed; the detail names the fix.
		return commandInvalid("", usageFailure("unknown_command", "the command is not recognized; run 'reviewer help' for usage"))
	}
	return 0
}

func usage(w io.Writer) {
	fmt.Fprintf(w, `Usage:
  reviewer demo-native [--providers <provider,...>]
  reviewer demo-native --short-timeout-provider <provider> --timeout <duration>
  reviewer review-pr --repo <owner/name> --pr <number> --bucket <bucket> [--providers <provider,...>]
  reviewer finalize --input <request.json>
  reviewer review --provider --checkout --base --head --output --model --reasoning
  reviewer normalize --input --schema --output --model --reasoning --operation
  reviewer findings add|list|remove|finish
  reviewer groups add|warn|remove|unwarn|list|finish
  reviewer cloud-stage prepare|review|extract|normalize|finalize|auth|catalog|fixture-prepare
  reviewer hosted-start --repo <owner/name> --pr <number> [--providers <provider,...>] [--bucket <bucket>] [--resume-canary]
  reviewer hosted-auth --provider <provider>
  reviewer hosted-fixture [--providers <provider,...>] [--expect-unreconciled-failure] [--launch-failed-provider <provider>] [--usage-limit]
`)
}

// invalidUsage is a MAR-authored command-line error with a stable reason:
// missing_command, unknown_command, flag_parse_failed, missing_required_flag
// or invalid_flags.
type invalidUsage struct {
	reason  string
	message string
}

func (e *invalidUsage) Error() string    { return e.message }
func (e *invalidUsage) AuthoredFailure() {}

func usageFailure(reason, message string) error {
	return &invalidUsage{reason: reason, message: message}
}

// errHelpShown reports that -h printed the command's flags; it is not a failure.
var errHelpShown = errors.New("help shown")

// parseFlags parses args with the flag package's own text output discarded,
// so a parse failure becomes one command_invalid record rather than plain
// stderr text. -h prints the command's flags on stdout.
func parseFlags(fs *flag.FlagSet, args []string) error {
	fs.SetOutput(io.Discard)
	err := fs.Parse(args)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, flag.ErrHelp):
		fmt.Fprintf(os.Stdout, "Usage of reviewer %s:\n", fs.Name())
		fs.SetOutput(os.Stdout)
		fs.PrintDefaults()
		return errHelpShown
	default:
		// The flag package's text echoes the operator's input; only the
		// MAR-authored message is logged.
		return usageFailure("flag_parse_failed", "the flags could not be parsed; run 'reviewer "+fs.Name()+" -h' for the accepted flags")
	}
}

// commandInvalid logs one command_invalid record for a command-line error and
// returns exit status 2. Help output (errHelpShown) returns 0 without a record.
func commandInvalid(command string, err error) int {
	if errors.Is(err, errHelpShown) {
		return 0
	}
	reason := "invalid_flags"
	var usage *invalidUsage
	if errors.As(err, &usage) {
		reason = usage.reason
	}
	attrs := []any{"reason", reason, "detail", reviewer.FailureMessage(err)}
	if command != "" {
		attrs = append([]any{"command", command}, attrs...)
	}
	slog.Error("command_invalid", attrs...)
	return 2
}

// workingDirectory returns the current directory as a MAR-authored failure
// when it cannot be determined.
func workingDirectory() (string, error) {
	root, err := os.Getwd()
	if err != nil {
		return "", failure.Wrap("the working directory could not be determined", err)
	}
	return root, nil
}

func runDemo(args []string) int {
	opts, err := parseDemoOptions(args)
	if err != nil {
		return commandInvalid("demo-native", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	root, err := workingDirectory()
	if err != nil {
		slog.Error("demo_native_failed", append([]any{"reason", "working_directory_unavailable"}, failureAttrs(err)...)...)
		return 1
	}
	opts.RepoRoot = root
	result, err := demo.Run(ctx, opts)
	return demoExit(result, err)
}

// demoExit logs demo_native_failed, with the run's stable reason, only for a
// run that ended before completion; a completed run already recorded its
// failure, once, in demo_native_completed.
func demoExit(result demo.Result, err error) int {
	if err != nil {
		if !result.Completed {
			slog.Error("demo_native_failed", append([]any{"reason", earlyReason(result.Reason), "run_id", result.RunID, "run_dir", result.RunDir}, failureAttrs(err)...)...)
		}
		return 1
	}
	return result.ExitCode()
}

func parseDemoOptions(args []string) (demo.Options, error) {
	fs := flag.NewFlagSet("demo-native", flag.ContinueOnError)
	providers := fs.String("providers", "", "comma-separated providers to run (default: all)")
	shortProvider := fs.String("short-timeout-provider", "", "run only this provider with a short timeout")
	timeout := fs.Duration("timeout", 0, "timeout used with --short-timeout-provider")
	if err := parseFlags(fs, args); err != nil {
		return demo.Options{}, err
	}
	providersSet := false
	fs.Visit(func(item *flag.Flag) {
		if item.Name == "providers" {
			providersSet = true
		}
	})
	if *shortProvider == "" && *timeout != 0 {
		return demo.Options{}, usageFailure("invalid_flags", "--timeout requires --short-timeout-provider")
	}
	if *shortProvider != "" && providersSet {
		return demo.Options{}, usageFailure("invalid_flags", "--providers cannot be combined with --short-timeout-provider")
	}
	var selected []string
	if providersSet {
		selected = strings.Split(*providers, ",")
	}
	if *shortProvider != "" && *timeout <= 0 {
		return demo.Options{}, usageFailure("missing_required_flag", "--short-timeout-provider requires --timeout")
	}
	return demo.Options{
		Providers:            selected,
		ShortTimeoutProvider: *shortProvider,
		Timeout:              *timeout,
	}, nil
}

func runReviewPR(args []string) int {
	opts, err := parseReviewPROptions(args)
	if err != nil {
		return commandInvalid("review-pr", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	root, err := workingDirectory()
	if err != nil {
		slog.Error("review_pr_failed", append([]any{"reason", "working_directory_unavailable"}, failureAttrs(err)...)...)
		return 1
	}
	opts.RepoRoot = root
	result, err := reviewpr.Run(ctx, opts, reviewpr.Env{})
	return reviewPRExit(result, err)
}

// reviewPRExit logs review_pr_failed, with the run's stable reason, only for
// a run that ended before completion; a completed run already recorded its
// failure, once, in review_pr_completed.
func reviewPRExit(result reviewpr.Result, err error) int {
	if err != nil {
		if !result.Completed {
			slog.Error("review_pr_failed", append([]any{"reason", earlyReason(result.Reason), "run_id", result.RunID, "run_dir", result.RunDir}, failureAttrs(err)...)...)
		}
		return 1
	}
	return result.ExitCode()
}

// earlyReason is the stable reason of a run that ended before completion.
// Every early return names its reason; "unclassified" marks a missing one
// instead of dropping the field.
func earlyReason(reason string) string {
	if reason == "" {
		return "unclassified"
	}
	return reason
}

func parseReviewPROptions(args []string) (reviewpr.Options, error) {
	fs := flag.NewFlagSet("review-pr", flag.ContinueOnError)
	repo := fs.String("repo", "", "GitHub repository as owner/name")
	pr := fs.Int("pr", 0, "pull request number")
	bucket := fs.String("bucket", "", "pre-provisioned development S3 bucket")
	providers := fs.String("providers", "", "comma-separated providers to run (default: all)")
	if err := parseFlags(fs, args); err != nil {
		return reviewpr.Options{}, err
	}
	providersSet := false
	fs.Visit(func(item *flag.Flag) {
		if item.Name == "providers" {
			providersSet = true
		}
	})
	var selected []string
	if providersSet {
		selected = strings.Split(*providers, ",")
	}
	if strings.TrimSpace(*repo) == "" {
		return reviewpr.Options{}, usageFailure("missing_required_flag", "--repo is required")
	}
	if *pr < 1 {
		return reviewpr.Options{}, usageFailure("missing_required_flag", "--pr is required")
	}
	if strings.TrimSpace(*bucket) == "" {
		return reviewpr.Options{}, usageFailure("missing_required_flag", "--bucket is required")
	}
	return reviewpr.Options{
		Repository: *repo,
		PullNumber: *pr,
		Bucket:     *bucket,
		Providers:  selected,
	}, nil
}

// publishDB is the Publish task's history database with its connection closer.
type publishDB interface {
	publish.Database
	Close()
}

// publishDeps are the external boundaries of the finalize retry command.
type publishDeps struct {
	LoadStore    func(context.Context) (artifacts.Store, error)
	OpenDB       func(context.Context) (publishDB, error)
	NewPublisher func() publish.Publisher
	// Timeout bounds the whole attempt, as review-pr and the hosted stage do.
	Timeout time.Duration
}

func runPublish(args []string) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return publishCommand(ctx, args, os.Stdout, publishDeps{
		LoadStore: func(ctx context.Context) (artifacts.Store, error) {
			store, _, err := artifacts.LoadDefault(ctx)
			if err != nil {
				return nil, err
			}
			return store, nil
		},
		OpenDB: func(ctx context.Context) (publishDB, error) {
			db, err := postgres.Open(ctx, postgres.URLFromEnv())
			if err != nil {
				return nil, err
			}
			return db, nil
		},
		NewPublisher: func() publish.Publisher { return publish.NewGitHubPublisher(githubcli.Run) },
		Timeout:      publish.DefaultTimeout,
	})
}

// publishCommand retries one publication from a finalize.json request. Every
// failure is one finalize_failed record with a stable reason; the result is
// printed to out.
func publishCommand(ctx context.Context, args []string, out io.Writer, deps publishDeps) int {
	fs := flag.NewFlagSet("finalize", flag.ContinueOnError)
	input := fs.String("input", "", "path to a finalize.json request")
	if err := parseFlags(fs, args); err != nil {
		return commandInvalid("finalize", err)
	}
	if strings.TrimSpace(*input) == "" {
		return commandInvalid("finalize", usageFailure("missing_required_flag", "--input is required"))
	}
	logctx.Phase(ctx, "task_start", "command", "finalize", "process_id", os.Getpid())
	raw, err := os.ReadFile(*input)
	if err != nil {
		reason, detail := "request_unreadable", "finalization request could not be read"
		switch {
		case errors.Is(err, os.ErrNotExist):
			reason, detail = "request_not_found", "finalization request not found"
		case errors.Is(err, os.ErrPermission):
			reason, detail = "request_permission_denied", "finalization request not readable"
		}
		slog.Error("finalize_failed", "reason", reason, "detail", detail)
		return 1
	}
	req, err := publish.DecodeRequest(raw)
	if err != nil {
		slog.Error("finalize_failed", append([]any{"reason", "request_invalid"}, failureAttrs(err)...)...)
		return 1
	}
	// Every record logged with ctx (Publish task, S3, GitHub) carries the run.
	ctx = logctx.With(ctx, "run_id", req.RunID)
	// The retry path has the same bound as review-pr and the hosted stage, so
	// a hung GitHub or PostgreSQL call cannot hold it forever.
	ctx, cancel := context.WithTimeout(ctx, deps.Timeout)
	defer cancel()
	store, err := deps.LoadStore(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "finalize_failed", append([]any{"reason", "artifact_store_unavailable"}, failureAttrs(err)...)...)
		return 1
	}
	logctx.Phase(ctx, "open_database", "command", "finalize")
	db, err := deps.OpenDB(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "finalize_failed", append([]any{"reason", "database_unavailable"}, failureAttrs(err)...)...)
		return 1
	}
	defer db.Close()
	result, err := publish.Run(ctx, req, publish.Deps{Store: store, DB: db, Publisher: deps.NewPublisher()})
	if err != nil {
		slog.ErrorContext(ctx, "finalize_failed", append([]any{"reason", "finalization_failed"}, failureAttrs(err)...)...)
		return 1
	}
	fmt.Fprintf(out, "run: %s\n", result.RunID)
	fmt.Fprintf(out, "outcome: %s\n", result.Outcome)
	if result.Classification != "" {
		fmt.Fprintf(out, "classification: %s\n", result.Classification)
	}
	if result.Publication != nil {
		status := "published"
		if result.Reused {
			status = "reused"
		}
		fmt.Fprintf(out, "github: %s %d %s\n", status, result.Publication.ReviewID, result.Publication.URL)
	}
	return 0
}

func runReview(args []string) int {
	fs := flag.NewFlagSet("review", flag.ContinueOnError)
	provider := fs.String("provider", "", "canonical provider id")
	checkout := fs.String("checkout", "", "absolute checkout path")
	base := fs.String("base", "", "base commit")
	head := fs.String("head", "", "head commit")
	output := fs.String("output", "", "exclusive native output path")
	model := fs.String("model", "", "native model")
	reasoning := fs.String("reasoning", "", "native reasoning")
	reviewIntensity := fs.String("review-intensity", "", "Claude review intensity: low, medium (default), high; independent of reasoning")
	invocation := fs.String("capture-invocation", "", "local Review capture invocation identity")
	if err := parseFlags(fs, args); err != nil {
		return commandInvalid("review", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if _, ok := ctx.Deadline(); !ok {
		bounded, cancel := context.WithTimeout(ctx, reviewer.DefaultTimeout)
		ctx = logctx.WithDeadlineStopReason(bounded, ctx, "native_timeout")
		defer cancel()
	}

	req := reviewer.ReviewRequest{
		CheckoutPath:    *checkout,
		BaseCommit:      *base,
		HeadCommit:      *head,
		OutputPath:      *output,
		Model:           *model,
		Reasoning:       *reasoning,
		ReviewIntensity: *reviewIntensity,
	}
	cfg := reviewer.Config{}
	statusPath := statusPathFor(*output)
	if *provider == reviewer.Claude && os.Getenv("MAR_CLAUDE_SETUP_TOKEN_FILE") != "" {
		token, err := reviewer.LoadClaudeSetupToken(os.Getenv("MAR_CLAUDE_SETUP_TOKEN_FILE"))
		if err != nil {
			return reviewFailed(statusPath, *provider, err)
		}
		cfg.ClaudeOAuthToken = token
	}
	if *invocation == "" {
		id, err := artifacts.NewID()
		if err != nil {
			return commandInvalid("review", errors.New("local capture invocation identity could not be created"))
		}
		*invocation = id
	}
	if !artifacts.ValidID(*invocation) {
		return commandInvalid("review", errors.New("invalid local capture invocation identity"))
	}
	err := cfg.ConfigureEvidence(reviewer.EvidenceConfig{Directory: filepath.Join(filepath.Dir(*output), "evidence"), Prefix: "output", Provider: *provider, Model: *model, Reasoning: *reasoning, ReviewIntensity: *reviewIntensity, Operation: "review",
		Sealed: &reviewer.SealedCaptureConfig{Identity: agentoutput.Invocation{Local: *invocation}}})
	if err != nil {
		return reviewFailed(statusPath, *provider, err)
	}
	adapter, err := reviewer.Lookup(*provider, cfg)
	if err != nil {
		return reviewFailed(statusPath, *provider, err)
	}
	ctx, progress := stageprogress.With(ctx, true)
	logctx.Phase(ctx, "launch_provider")
	ticks, stopTicks := newHeartbeatTicker()
	defer stopTicks()
	done := make(chan struct{})
	defer close(done)
	telemetry.LogHeartbeat(ctx, progress, 1)
	go runHeartbeat(ctx, progress, ticks, done)
	if err := adapter.Review(ctx, req); err != nil {
		return reviewFailed(statusPath, *provider, err)
	}
	writeStatus(statusPath, "review", nil)
	return 0
}

// reviewFailed writes the structured status.json and logs one review_failed
// record; the error chain itself is never printed.
func reviewFailed(statusPath, provider string, err error) int {
	writeStatus(statusPath, "review", err)
	attrs := failureAttrs(err)
	if reviewsettings.Known(provider) {
		attrs = append([]any{"provider", provider}, attrs...)
	}
	slog.Error("review_failed", attrs...)
	return 1
}

func runFindingsAgentCommand(args []string) int {
	fs := flag.NewFlagSet("normalize", flag.ContinueOnError)
	agent := fs.String("agent", reviewer.Codex, "native agent for the controlled stage")
	inputPath := fs.String("input", "", "absolute composed model-input path")
	schemaPath := fs.String("schema", "", "absolute output schema path")
	output := fs.String("output", "", "exclusive normalized output path")
	model := fs.String("model", "", "normalizer model")
	reasoning := fs.String("reasoning", "", "normalizer reasoning")
	invocation := fs.String("capture-invocation", "", "local capture invocation identity")
	operation := fs.String("operation", "", "extract or group")
	if err := parseFlags(fs, args); err != nil {
		return commandInvalid("normalize", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if _, ok := ctx.Deadline(); !ok {
		bounded, cancel := context.WithTimeout(ctx, findings.DefaultTimeout)
		ctx = logctx.WithDeadlineStopReason(bounded, ctx, "native_timeout")
		defer cancel()
	}

	req := findings.Request{
		Agent:      *agent,
		InputPath:  *inputPath,
		SchemaPath: *schemaPath,
		OutputPath: *output,
		Model:      *model,
		Reasoning:  *reasoning,
		Operation:  findings.Operation(*operation),
	}
	statusPath := statusPathFor(*output)
	cfg := reviewer.Config{}
	var err error
	if *agent == reviewer.Claude && os.Getenv("MAR_CLAUDE_SETUP_TOKEN_FILE") != "" {
		cfg.ClaudeOAuthToken, err = reviewer.LoadClaudeSetupToken(os.Getenv("MAR_CLAUDE_SETUP_TOKEN_FILE"))
	}
	if err == nil {
		evidence := reviewer.EvidenceConfig{Directory: filepath.Join(filepath.Dir(*output), "evidence"), Prefix: "output", Provider: *agent, Model: *model, Reasoning: *reasoning, Operation: *operation}
		if *invocation != "" {
			if !artifacts.ValidID(*invocation) {
				return commandInvalid("normalize", errors.New("invalid local capture invocation identity"))
			}
			evidence.Sealed = &reviewer.SealedCaptureConfig{Identity: agentoutput.Invocation{Local: *invocation}}
		}
		err = cfg.ConfigureEvidence(evidence)
	}
	if err == nil {
		err = findings.NewDispatch(cfg).Run(ctx, req)
	}
	writeStatus(statusPath, "normalize", err)
	if err != nil {
		attrs := failureAttrs(err)
		if op := findings.Operation(*operation); op == findings.OpNormalize || op == findings.OpConsolidate {
			attrs = append([]any{"operation", *operation}, attrs...)
		}
		slog.Error("normalize_failed", attrs...)
		return 1
	}
	return 0
}

func statusPathFor(output string) string {
	if output == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(output), "status.json")
}

func writeStatus(path, phase string, err error) {
	if path == "" {
		return
	}
	status := reviewStatus{Classification: reviewer.Classify(err)}
	if err != nil {
		var classified *reviewer.Error
		if errors.As(err, &classified) {
			status.DiscardedSHA256 = classified.DiscardedSHA256
			status.Phase = classified.Phase
			status.Message = classified.Message
			status.ExitCode = classified.ExitCode
			status.Signal = classified.Signal
		} else {
			status.Phase = phase
			status.Message = phase + " failed"
		}
	}
	data, marshalErr := json.MarshalIndent(status, "", "  ")
	if marshalErr != nil {
		slog.Error("reviewer_status_unwritten", "reason", "encode_failed", "phase", phase, "classification", string(status.Classification),
			"detail", "reviewer status could not be encoded")
		return
	}
	if writeErr := os.WriteFile(path, append(data, '\n'), 0o600); writeErr != nil {
		slog.Error("reviewer_status_unwritten", "reason", "write_failed", "phase", phase, "classification", string(status.Classification),
			"detail", "reviewer status could not be written; check output-directory permissions and capacity", "error_types", artifacts.CauseTypes(writeErr))
	}
}

type reviewStatus struct {
	DiscardedSHA256 string                  `json:"discarded_sha256,omitempty"`
	Classification  reviewer.Classification `json:"classification"`
	Phase           string                  `json:"phase,omitempty"`
	Message         string                  `json:"message,omitempty"`
	ExitCode        *int                    `json:"exit_code,omitempty"`
	Signal          string                  `json:"signal,omitempty"`
}

// cloudStages dispatches `reviewer cloud-stage <stage>`. Its keys are also the
// process components, so every dispatched stage names itself in its logs.
var cloudStages = map[string]func(context.Context, []byte, cloudstage.Host) (cloudstage.Outcome, error){
	"prepare":         cloudstage.Prepare,
	"review":          cloudstage.Review,
	"extract":         cloudstage.Normalize,
	"normalize":       cloudstage.Consolidate,
	"finalize":        cloudstage.Publish,
	"auth":            cloudstage.Authenticate,
	"catalog":         cloudstage.RefreshCatalog,
	"fixture-prepare": cloudstage.FixturePrepare,
}

// Only known commands can supply a process component.
func loggingComponent(args []string) string {
	if len(args) > 0 && args[0] == "lifecycle-sql" {
		return args[0]
	}
	if len(args) > 1 && args[0] == "cloud-stage" {
		if _, ok := cloudStages[args[1]]; ok {
			return args[1]
		}
	}
	return "reviewer"
}

// taskIdentity owns the container's task ARN. Read returns the ARN once any
// read has found it and reads ECS metadata again, within the caller's context,
// only while none has. The first successful read adds task_arn to the process
// logger if the ARN passes the log field screen.
type taskIdentity struct {
	read func(context.Context) (string, error)
	mu   sync.Mutex
	arn  string
}

func (t *taskIdentity) Read(ctx context.Context) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.arn != "" {
		return t.arn, nil
	}
	arn, err := t.read(ctx)
	if err == nil && arn != "" {
		t.arn = arn
		if screened := logctx.ECSTaskARN(arn); screened != "" {
			slog.SetDefault(slog.Default().With(logctx.TaskARN, screened))
		}
	}
	return arn, err
}

// attachTaskIdentity makes the best-effort startup read and warns once when
// ECS metadata is configured but the read fails.
func attachTaskIdentity(ctx context.Context, identity *taskIdentity) (string, error) {
	arn, err := identity.Read(ctx)
	if err != nil && os.Getenv("ECS_CONTAINER_METADATA_URI_V4") != "" {
		slog.WarnContext(ctx, "task_identity_unavailable", "reason", "metadata_read_failed", "error_type", fmt.Sprintf("%T", err))
	}
	return arn, err
}

// runCloudStage writes only the outcome JSON to stdout. Every diagnostic,
// including the classified stage_failure record, is a JSON log on stderr
// (installed by main); the error chain itself is never printed.
func runCloudStage(args []string, identity *taskIdentity) int {
	signalCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx := logctx.WithStopReason(signalCtx, "task_canceled", func(_ context.Context, cause error) bool {
		signalCause := context.Cause(signalCtx)
		return signalCause != nil && signalCause != context.Canceled && errors.Is(cause, signalCause)
	})
	if len(args) < 1 {
		slog.Error("stage_command_invalid", "reason", "missing_command")
		return 2
	}
	raw, err := cloudstage.RequestFromEnv()
	run, recognized := cloudStages[args[0]]
	var progress *stageprogress.Progress
	if recognized {
		ctx, progress = stageprogress.With(ctx, args[0] == "review")
		progress.LogAgentHeartbeats = args[0] == "extract" || args[0] == "normalize"
	}
	stageAttrs := cloudstage.StageLogAttrs(raw)
	heartbeatBase := ctx
	if recognized {
		ctx = cloudstage.WorkContext(ctx, args[0], raw, os.Getenv("MAR_LIFECYCLE_PARENT"))
		if args[0] == "auth" && err == nil {
			if auth, decodeErr := cloudstage.DecodeAuth(raw); decodeErr == nil {
				ctx = logctx.With(ctx, logctx.Provider, auth.Provider, "attempt_id", auth.AttemptID)
			}
		}
		logctx.Phase(ctx, "task_start")
	}
	taskARN, taskErr := attachTaskIdentity(heartbeatBase, identity)
	ctx = logctx.With(ctx, logctx.TaskARN, logctx.LogTaskARN(taskARN))
	if args[0] != "finalize" {
		defer telemetry.StartTaskResources(ctx, stageAttrs...)()
	}
	if recognized {
		ticks, stopTicks := newHeartbeatTicker()
		defer stopTicks()
		done := make(chan struct{})
		defer close(done)
		var heartbeatAttrs []any
		for i := 0; i < len(stageAttrs); i += 2 {
			key := stageAttrs[i]
			if key == logctx.RunID || ((args[0] == "review" || progress.LogAgentHeartbeats) && err == nil &&
				(key == logctx.Provider || key == logctx.ReviewerID || key == logctx.ProviderAttemptID || key == "normalization_attempt_id")) {
				heartbeatAttrs = append(heartbeatAttrs, key, stageAttrs[i+1])
			}
		}
		heartbeatCtx := logctx.With(heartbeatBase, heartbeatAttrs...)
		telemetry.LogHeartbeat(heartbeatCtx, progress, 1)
		go runHeartbeat(heartbeatCtx, progress, ticks, done)
	}
	if err != nil {
		slog.Error("stage_request_invalid", failureAttrs(err)...)
		return 2
	}
	if table := os.Getenv("MAR_LIFECYCLE_TABLE"); table != "" {
		cfg, gateErr := awsbody.LoadConfig(ctx)
		if gateErr == nil {
			gateErr = taskErr
			if gateErr == nil {
				gateErr = (maintenance.Store{API: dynamodb.NewFromConfig(cfg), Table: table}).AuthorizeTask(ctx, ecs.NewFromConfig(cfg), os.Getenv("MAR_LIFECYCLE_PARENT"), os.Getenv("MAR_LIFECYCLE_WRITER"), taskARN)
			}
		}
		if gateErr != nil {
			slog.Error("stage_maintenance_registration_failed", "reason", "registered_native_owner_required")
			return 1
		}
	}
	var out cloudstage.Outcome
	if args[0] != "auth" {
		var cancel context.CancelFunc
		ctx, cancel, err = cloudstage.ExecutionContext(ctx, os.Getenv("MAR_EXECUTION_DEADLINE"))
		defer cancel()
		if err != nil {
			// Late startup must retain the original execution's classified
			// outcome before callback setup can reject the same expired bound.
			_ = os.Unsetenv(ecscompletion.TokenEnv)
			out = cloudstage.Outcome{Stage: args[0], Status: args[0] + "_failed", Classification: string(reviewer.Classify(err)), Phase: "execution_deadline", Message: reviewer.FailureMessage(err)}
			slog.Error("stage_failure", "classification", out.Classification, "phase", out.Phase, "message", out.Message)
			if _, writeErr := os.Stdout.Write(cloudstage.EncodeOutcome(out)); writeErr != nil {
				slog.Error("stage_outcome_write_failed", "reason", "stdout_write_failed")
			}
			return 1
		}
	}
	ctx, finishCompletion, completion, beginErr := ecscompletion.Begin(ctx)
	if beginErr != nil {
		slog.Error("stage_completion_setup_failed", "reason", "invalid_completion_bound")
		return 1
	}
	defer finishCompletion()
	if !recognized {
		slog.Error("stage_command_invalid", "reason", "unknown_command")
		return 2
	}
	// Sign-in and completion use the same identity: neither repeats a read
	// that already succeeded, and each reads again while none has.
	out, err = run(ctx, raw, cloudstage.Host{TaskIdentity: identity.Read})
	if err == nil && completion != nil {
		if completionErr := completion.Complete(ctx, identity.Read, args[0], raw); completionErr != nil {
			slog.ErrorContext(ctx, "stage_completion_failed", append([]any{"reason", "trusted_completion_unavailable"}, failureAttrs(completionErr)...)...)
			err = completionErr
		}
	}
	if _, writeErr := os.Stdout.Write(cloudstage.EncodeOutcome(out)); writeErr != nil {
		slog.Error("stage_outcome_write_failed", append([]any{"status", out.Status, "reason", "stdout_write_failed"}, cloudstage.StageLogAttrs(raw)...)...)
		return 1
	}
	if err != nil {
		return 1
	}
	return 0
}

// hostedFailed logs one hosted_command_failed record: the command, a stable
// reason, the MAR-authored detail and any allowlisted AWS metadata. Records
// logged with ctx also carry its correlation (execution_arn, run_id).
func hostedFailed(ctx context.Context, command, reason string, err error, attrs ...any) int {
	base := append([]any{"command", command, "reason", reason}, attrs...)
	slog.ErrorContext(ctx, "hosted_command_failed", append(base, failureAttrs(err)...)...)
	return 1
}

// hostedSetup loads the AWS clients and the hosted operational configuration,
// logging a hosted_command_failed record for either failure.
func hostedSetup(ctx context.Context, command string) (hosted.Clients, hosted.Outputs, bool) {
	clients, err := hosted.LoadClients(ctx)
	if err != nil {
		hostedFailed(ctx, command, "aws_config_unavailable", err)
		return hosted.Clients{}, hosted.Outputs{}, false
	}
	outputs, err := hosted.LoadOutputs(ctx, clients.SSM)
	if err != nil {
		hostedFailed(ctx, command, "hosted_outputs_unavailable", err)
		return hosted.Clients{}, hosted.Outputs{}, false
	}
	return clients, outputs, true
}

func runHostedStart(args []string) int {
	const command = "hosted-start"
	fs := flag.NewFlagSet(command, flag.ContinueOnError)
	repo := fs.String("repo", "", "GitHub repository as owner/name")
	pr := fs.Int("pr", 0, "pull request number")
	bucket := fs.String("bucket", "", "artifact bucket (defaults to the deployed bucket)")
	providers := fs.String("providers", "", "comma-separated providers to run (default: reviewers enabled for this repository)")
	resumeCanary := fs.Bool("resume-canary", false, "start the deployment's resume canary on its configured repository: fixture reviewers (Codex and at least one other) with an injected Codex usage limit, no provider or model calls")
	if err := parseFlags(fs, args); err != nil {
		return commandInvalid(command, err)
	}
	// Missing required flags are usage errors, reported before any AWS or
	// GitHub call.
	if strings.TrimSpace(*repo) == "" {
		return commandInvalid(command, usageFailure("missing_required_flag", "--repo is required"))
	}
	if *pr < 1 {
		return commandInvalid(command, usageFailure("missing_required_flag", "--pr is required"))
	}
	providersSet := false
	fs.Visit(func(item *flag.Flag) {
		if item.Name == "providers" {
			providersSet = true
		}
	})
	var selected []string
	if providersSet {
		selected = strings.Split(*providers, ",")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	clients, outputs, ok := hostedSetup(ctx, command)
	if !ok {
		return 1
	}
	settings, err := hostedSettings(ctx, clients, outputs, *repo)
	if err != nil {
		return hostedFailed(ctx, command, "settings_unavailable", err)
	}
	if *resumeCanary {
		return startResumeCanary(ctx, clients, outputs, hosted.StartOptions{
			Settings: settings, Repository: *repo, PullNumber: *pr, Providers: selected, Bucket: *bucket, ResumeCanary: true, Stdout: os.Stdout,
		})
	}
	return startHostedReview(ctx, clients, outputs, hosted.StartOptions{
		Settings:   settings,
		Repository: *repo,
		PullNumber: *pr,
		Providers:  selected,
		Bucket:     *bucket,
		Stdout:     os.Stdout,
	})
}

// startHostedReview starts the hosted review and waits for its outcome,
// returning the process exit status.
func startHostedReview(ctx context.Context, clients hosted.Clients, outputs hosted.Outputs, opts hosted.StartOptions) int {
	const command = "hosted-start"
	started, err := hosted.Start(ctx, opts, clients, outputs)
	if errors.Is(err, reviewsettings.ErrTooManyReviewers) {
		// An invalid roster the owner must fix in review settings; nothing
		// was retained or started.
		return hostedFailed(ctx, command, "too_many_reviewers", err, "max_enabled_reviewers", reviewsettings.MaxEnabledReviewers)
	}
	if err != nil {
		// A failure after the run ID was minted keeps its correlation.
		return hostedFailed(logctx.With(ctx, "run_id", started.RunID), command, "start_failed", err)
	}
	ctx = logctx.With(ctx, "execution_arn", started.ARN, "run_id", started.RunID)
	slog.InfoContext(ctx, "hosted_review_started", "normalization_attempt_id", started.ConsolidationAttemptID, "providers", len(started.Providers))
	return reviewVerdict(ctx, clients.SFN, clients.Store, started, os.Stdout)
}

// startResumeCanary starts the eligible usage-limit failure that recovery
// qualification resumes from GitHub.
func startResumeCanary(ctx context.Context, clients hosted.Clients, outputs hosted.Outputs, opts hosted.StartOptions) int {
	const command = "hosted-start"
	started, err := hosted.Start(ctx, opts, clients, outputs)
	if err != nil {
		return hostedFailed(logctx.With(ctx, "run_id", started.RunID), command, "start_failed", err)
	}
	ctx = logctx.With(ctx, "execution_arn", started.ARN, "run_id", started.RunID)
	slog.InfoContext(ctx, "hosted_resume_canary_started", "normalization_attempt_id", started.ConsolidationAttemptID, "providers", len(started.Providers))
	verify := func(ctx context.Context, result hosted.WaitResult) error {
		return hosted.VerifyFixture(ctx, clients.Store, started, result, opts)
	}
	return resumeCanaryVerdict(ctx, clients.SFN, verify, started, opts.Repository, opts.PullNumber, os.Stdout)
}

// resumeCanaryVerdict passes when the injected outcomes are committed. That
// proves only the retained artifacts: Check reporting failures are isolated
// from the workflow, so the Check and its Resume action are confirmed on
// GitHub before anyone chooses it.
func resumeCanaryVerdict(ctx context.Context, api hosted.SFNAPI, verify func(context.Context, hosted.WaitResult) error, started hosted.Started, repository string, pull int, out io.Writer) int {
	status := fixtureVerdict(ctx, api, verify, started, false, out)
	if status == 0 {
		fmt.Fprintf(out, "injected usage-limit artifacts verified for run %s. Next, confirm on GitHub that %s#%d has a Multi-Agent Review Check for this run with \"Review incomplete — action required\" and Resume review. If it is missing, investigate the run's review_status_update_failed and review_resume_unavailable records; do not treat this run as ready.\n", started.RunID, repository, pull)
	}
	return status
}

// reviewVerdict waits for a started live review and passes only when every
// reviewer and consolidation committed success. A SUCCEEDED execution can
// still have failed reviewers or published nothing.
func reviewVerdict(ctx context.Context, api hosted.SFNAPI, store artifacts.Store, started hosted.Started, out io.Writer) int {
	const command = "hosted-start"
	result, err := hosted.Wait(ctx, api, started.ARN)
	fmt.Fprintln(out, "review status:", result.Status)
	if result.Error != "" {
		// The Step Functions error name only; Cause can hold raw task text.
		fmt.Fprintln(out, "review error:", stepFunctionsName(result.Error))
	}
	if result.Output != "" {
		fmt.Fprintln(out, "review outcome:", result.Output)
	}
	if err != nil {
		reason := "execution_unobserved"
		if result.Failed() {
			reason = "execution_failed"
		}
		return hostedFailed(ctx, command, reason, err, "status", stepFunctionsName(result.Status), "error", stepFunctionsName(result.Error))
	}
	outcomes, err := hosted.VerifyReview(ctx, store, started)
	var incomplete []string
	for _, outcome := range outcomes {
		line := outcome.Component + ": " + outcome.Classification
		if outcome.Failure != "" {
			line += " — " + outcome.Failure
		}
		fmt.Fprintln(out, line)
		if outcome.Classification != string(reviewer.Success) {
			incomplete = append(incomplete, outcome.Component+" "+outcome.Classification)
		}
	}
	if err != nil {
		fmt.Fprintln(out, "review verification failed:", reviewer.FailureMessage(err))
		return hostedFailed(ctx, command, "verification_failed", err)
	}
	if len(incomplete) > 0 {
		err := failure.New("hosted review incomplete: " + strings.Join(incomplete, ", "))
		fmt.Fprintln(out, err.Error())
		return hostedFailed(ctx, command, "review_incomplete", err)
	}
	return 0
}

func hostedSettings(ctx context.Context, clients hosted.Clients, outputs hosted.Outputs, repository string) (*reviewsettings.Snapshot, error) {
	if outputs.SettingsTable == "" {
		return nil, failure.New("update this installation before configuring a hosted review")
	}
	owner, name, err := prepare.ParseRepository(repository)
	if err != nil {
		return nil, err
	}
	id, err := githubRepositoryID(ctx, owner, name, githubcli.Client{}.Get)
	if err != nil {
		return nil, err
	}
	doc, err := (reviewsettings.DynamoStore{API: clients.Dynamo, Table: outputs.SettingsTable}).Load(ctx)
	if err != nil {
		return nil, err
	}
	snapshot, err := doc.Resolve(id)
	return &snapshot, err
}

func githubRepositoryID(ctx context.Context, owner, name string, get func(context.Context, string) (int, []byte, error)) (int64, error) {
	status, body, err := get(ctx, "repos/"+owner+"/"+name)
	if status == 404 {
		return 0, failure.New("repository is not accessible; check the repository name and that gh is signed in with access to it")
	}
	if err != nil || status != 200 {
		return 0, failure.Wrap("GitHub repository identity could not be read; check gh authentication and retry", err)
	}
	var payload struct {
		ID       int64  `json:"id"`
		FullName string `json:"full_name"`
	}
	if json.Unmarshal(body, &payload) != nil || payload.ID < 1 {
		return 0, failure.New("GitHub repository identity could not be read; GitHub returned an unexpected response")
	}
	gotOwner, gotName, parseErr := prepare.ParseRepository(payload.FullName)
	if parseErr != nil || !strings.EqualFold(gotOwner, owner) || !strings.EqualFold(gotName, name) {
		return 0, failure.New("GitHub repository identity could not be read; GitHub returned a different repository")
	}
	return payload.ID, nil
}

func runHostedAuth(args []string) int {
	const command = "hosted-auth"
	fs := flag.NewFlagSet(command, flag.ContinueOnError)
	provider := fs.String("provider", "", "canonical provider id")
	if err := parseFlags(fs, args); err != nil {
		return commandInvalid(command, err)
	}
	if strings.TrimSpace(*provider) == "" {
		return commandInvalid(command, usageFailure("missing_required_flag", "--provider is required"))
	}
	background := context.Background()
	providerID, err := hostedAuthProvider(*provider)
	if err != nil {
		// An unknown --provider value is a command-line error like any other
		// invalid flag: command_invalid, exit 2, before any AWS call.
		return commandInvalid(command, usageFailure("invalid_flags", reviewer.FailureMessage(err)))
	}
	logctx.Phase(background, "task_start", "command", command, logctx.Provider, providerID)
	token := ""
	if providerID == reviewer.Claude {
		// Read before intercepting signals so Ctrl-C still terminates a terminal
		// wait. A submitted line does not require the operator to send EOF.
		token, err = readClaudeSetupToken(os.Stdin)
		if err != nil {
			return hostedFailed(background, command, "setup_token_unreadable", err, "provider", providerID)
		}
		// Reject a malformed token before any AWS call; hosted.Authenticate
		// enforces the same check before it overwrites the stored token.
		if !reviewer.ValidClaudeSetupToken(token) {
			return hostedFailed(background, command, "setup_token_invalid",
				failure.New("the Claude setup token is invalid; run claude setup-token and paste the sk-ant-oat01- token it prints"), "provider", providerID)
		}
	}
	ctx, stop := signal.NotifyContext(background, os.Interrupt, syscall.SIGTERM)
	defer stop()
	clients, outputs, ok := hostedSetup(ctx, command)
	if !ok {
		return 1
	}
	var attemptID, taskARN string
	if err := hosted.Authenticate(ctx, hosted.AuthOptions{
		Provider:       providerID,
		SetupToken:     token,
		Stdout:         os.Stdout,
		ResponseReader: os.Stdin,
		Progress: func(attempt, task string) {
			attemptID, taskARN = attempt, task
			authStarted(ctx, providerID, attempt, task)
		},
	}, clients, outputs); err != nil {
		attrs := []any{"provider", providerID}
		if attemptID != "" {
			attrs = append(attrs, "attempt_id", attemptID, "task_arn", taskARN)
		}
		return hostedFailed(ctx, command, hosted.AuthFailureReason(err), err, attrs...)
	}
	return 0
}

// authStarted records the started auth task, so the operator can find its
// provider_auth_progress records and task log stream.
func authStarted(ctx context.Context, provider, attemptID, taskARN string) {
	slog.InfoContext(ctx, "hosted_auth_started", "provider", provider, "attempt_id", attemptID, "task_arn", taskARN)
}

func hostedAuthProvider(raw string) (string, error) {
	ids, err := reviewer.SelectIDs([]string{raw})
	if err != nil {
		return "", err
	}
	return ids[0], nil
}

func readClaudeSetupToken(r io.Reader) (string, error) {
	line, err := bufio.NewReader(io.LimitReader(r, 4098)).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", failure.Wrap("the Claude setup token could not be read from stdin", err)
	}
	line = strings.TrimRight(line, "\r\n")
	if strings.TrimSpace(line) == "" {
		return "", failure.New("the Claude setup token is missing; paste it on stdin")
	}
	if len(line) > 4096 {
		return "", failure.New("the Claude setup token exceeds the 4096-byte size limit")
	}
	return line, nil
}

func runHostedFixture(args []string) int {
	const command = "hosted-fixture"
	fs := flag.NewFlagSet(command, flag.ContinueOnError)
	providers := fs.String("providers", "", "comma-separated providers to run (default: all)")
	usageLimitFixture := fs.Bool("usage-limit", false, "inject Codex native and extraction usage limits without provider calls")
	expectUnreconciledFailure := fs.Bool("expect-unreconciled-failure", false, "prove that an uncommitted Grok branch fails the execution with provider_reconciliation_failed while its siblings commit")
	launchFailedProvider := fs.String("launch-failed-provider", "", "exercise a true pre-start image-pull failure for one selected provider")
	if err := parseFlags(fs, args); err != nil {
		return commandInvalid(command, err)
	}
	providersSet := false
	fs.Visit(func(item *flag.Flag) {
		if item.Name == "providers" {
			providersSet = true
		}
	})
	var selected []string
	if providersSet {
		selected = strings.Split(*providers, ",")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	clients, outputs, ok := hostedSetup(ctx, command)
	if !ok {
		return 1
	}
	opts := hosted.StartOptions{
		Repository:                "acme/widget",
		PullNumber:                1,
		Providers:                 selected,
		Fixture:                   true,
		UsageLimitFixture:         *usageLimitFixture,
		ExpectUnreconciledFailure: *expectUnreconciledFailure,
		LaunchFailedProvider:      *launchFailedProvider,
		Stdout:                    os.Stdout,
	}
	started, err := hosted.Start(ctx, opts, clients, outputs)
	if err != nil {
		// A failure after the run ID was minted keeps its correlation.
		return hostedFailed(logctx.With(ctx, "run_id", started.RunID), command, "start_failed", err)
	}
	ctx = logctx.With(ctx, "execution_arn", started.ARN, "run_id", started.RunID)
	slog.InfoContext(ctx, "hosted_fixture_started", "normalization_attempt_id", started.ConsolidationAttemptID, "providers", len(started.Providers))
	verify := func(ctx context.Context, result hosted.WaitResult) error {
		return hosted.VerifyFixture(ctx, clients.Store, started, result, opts)
	}
	return fixtureVerdict(ctx, clients.SFN, verify, started, opts.ExpectUnreconciledFailure, os.Stdout)
}

// fixtureVerdict waits for a started fixture execution and passes only when
// its committed artifacts verify. An execution status alone is not a verdict.
// Every outcome line names the terminal status, the Step Functions error name
// and the execution; Cause, which can hold raw task text, is never printed.
func fixtureVerdict(ctx context.Context, api hosted.SFNAPI, verify func(context.Context, hosted.WaitResult) error, started hosted.Started, expectUnreconciled bool, out io.Writer) int {
	result, waitErr := hosted.Wait(ctx, api, started.ARN)
	status := fmt.Sprintf("fixture status: %s error: %s execution: %s", stepFunctionsName(result.Status), stepFunctionsName(result.Error), started.ARN)
	fail := func(reason, verdict string, err error) int {
		fmt.Fprintln(out, status)
		fmt.Fprintln(out, verdict)
		attrs := []any{"reason", reason, "execution_arn", started.ARN, "run_id", started.RunID, "status", stepFunctionsName(result.Status), "error", stepFunctionsName(result.Error)}
		if err != nil {
			attrs = append(attrs, failureAttrs(err)...)
		}
		slog.ErrorContext(ctx, "hosted_fixture_failed", attrs...)
		return 1
	}
	if waitErr != nil && !result.Failed() {
		return fail("execution_unobserved", "fixture execution could not be observed to completion: "+reviewer.FailureMessage(waitErr), waitErr)
	}
	if expectUnreconciled && !result.ProvedUnreconciledFailure() {
		return fail("unreconciled_failure_not_proved", "unreconciled-failure aggregation was not proved", nil)
	}
	if !expectUnreconciled && result.Failed() {
		return fail("execution_failed", "fixture execution did not succeed", nil)
	}
	if err := verify(ctx, result); err != nil {
		return fail("verification_failed", "fixture verification failed: "+reviewer.FailureMessage(err), err)
	}
	fmt.Fprintln(out, status)
	if expectUnreconciled {
		fmt.Fprintln(out, "proved unreconciled-failure aggregation; sibling manifests are committed")
	} else {
		fmt.Fprintln(out, "fixture verified: provider and normalization manifests match the injected outcomes")
	}
	return 0
}

var stepFunctionsToken = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)

// stepFunctionsName prints a Step Functions status or error name only in its
// documented shape; anything else is external text and is withheld.
func stepFunctionsName(value string) string {
	switch {
	case value == "":
		return "none"
	case stepFunctionsToken.MatchString(value):
		return value
	default:
		return "unrecognized"
	}
}

// failureAttrs describes a terminal failure without its raw error text: the
// MAR-authored detail, the classification and phase when the error carries
// them, the allowlisted AWS metadata of a service failure, and the error type chain.
func failureAttrs(err error) []any {
	attrs := []any{"detail", reviewer.FailureMessage(err), "error_types", artifacts.CauseTypes(err)}
	var classified *reviewer.Error
	var publishErr *publish.Error
	switch {
	case errors.As(err, &classified):
		attrs = append(attrs, "classification", string(classified.Classification), "phase", classified.Phase)
	case errors.As(err, &publishErr):
		attrs = append(attrs, "phase", publishErr.Phase)
	}
	if d, ok := artifacts.ServiceDetails(err); ok {
		attrs = append(attrs, d.LogAttr())
	}
	if errors.Is(err, context.DeadlineExceeded) {
		attrs = append(attrs, "deadline_exceeded", true)
	}
	return attrs
}
