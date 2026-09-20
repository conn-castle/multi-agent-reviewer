package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/demo"
	"github.com/conn-castle/multi-agent-reviewer/internal/finalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"github.com/conn-castle/multi-agent-reviewer/internal/hosted"
	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/postgres"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewpr"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	switch os.Args[1] {
	case "findings":
		os.Exit(normalize.RunFindingTool(os.Args[2:], os.Stdin, os.Stdout, os.Stderr, os.Getenv))
	case "demo-native":
		os.Exit(runDemo(os.Args[2:]))
	case "review-pr":
		os.Exit(runReviewPR(os.Args[2:]))
	case "review":
		os.Exit(runReview(os.Args[2:]))
	case "normalize":
		os.Exit(runNormalize(os.Args[2:]))
	case "finalize":
		os.Exit(runFinalize(os.Args[2:]))
	case "cloud-stage":
		os.Exit(runCloudStage(os.Args[2:]))
	case "hosted-start":
		os.Exit(runHostedStart(os.Args[2:]))
	case "hosted-auth":
		os.Exit(runHostedAuth(os.Args[2:]))
	case "hosted-fixture":
		os.Exit(runHostedFixture(os.Args[2:]))
	case "-h", "--help", "help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n", os.Args[1])
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Fprintf(os.Stderr, `Usage:
  reviewer demo-native [--providers <provider,...>]
  reviewer demo-native --short-timeout-provider <provider> --timeout <duration>
  reviewer review-pr --repo <owner/name> --pr <number> --bucket <bucket> [--providers <provider,...>]
  reviewer finalize --input <request.json>
  reviewer review --provider --checkout --context --base --head --output --model --reasoning
  reviewer normalize --input --schema --output --model --reasoning --operation
  reviewer findings add|list|remove|finish
  reviewer cloud-stage prepare|review|normalize|finalize|auth|fixture-prepare
  reviewer hosted-start --repo <owner/name> --pr <number> [--providers <provider,...>] [--bucket <bucket>]
  reviewer hosted-auth --provider <provider>
  reviewer hosted-fixture [--providers <provider,...>] [--expect-finalizer-failure] [--launch-failed-provider <provider>]
`)
}

func runDemo(args []string) int {
	opts, err := parseDemoOptions(args)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	root, err := os.Getwd()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	opts.RepoRoot = root
	result, err := demo.Run(ctx, opts)
	if result.RunDir != "" && err != nil {
		fmt.Fprintln(os.Stderr, err)
		fmt.Fprintln(os.Stderr, "run directory:", result.RunDir)
		return 1
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return result.ExitCode()
}

func parseDemoOptions(args []string) (demo.Options, error) {
	fs := flag.NewFlagSet("demo-native", flag.ContinueOnError)
	providers := fs.String("providers", "", "comma-separated providers to run (default: all)")
	shortProvider := fs.String("short-timeout-provider", "", "run only this provider with a short timeout")
	timeout := fs.Duration("timeout", 0, "timeout used with --short-timeout-provider")
	if err := fs.Parse(args); err != nil {
		return demo.Options{}, err
	}
	providersSet := false
	fs.Visit(func(item *flag.Flag) {
		if item.Name == "providers" {
			providersSet = true
		}
	})
	if *shortProvider == "" && *timeout != 0 {
		return demo.Options{}, errors.New("--timeout requires --short-timeout-provider")
	}
	if *shortProvider != "" && providersSet {
		return demo.Options{}, errors.New("--providers cannot be combined with --short-timeout-provider")
	}
	var selected []string
	if providersSet {
		selected = strings.Split(*providers, ",")
	}
	if *shortProvider != "" && *timeout <= 0 {
		return demo.Options{}, errors.New("--short-timeout-provider requires --timeout")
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
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	root, err := os.Getwd()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	opts.RepoRoot = root
	result, err := reviewpr.Run(ctx, opts, reviewpr.Env{})
	if result.RunDir != "" && err != nil {
		fmt.Fprintln(os.Stderr, err)
		fmt.Fprintln(os.Stderr, "run directory:", result.RunDir)
		return 1
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return result.ExitCode()
}

func parseReviewPROptions(args []string) (reviewpr.Options, error) {
	fs := flag.NewFlagSet("review-pr", flag.ContinueOnError)
	repo := fs.String("repo", "", "GitHub repository as owner/name")
	pr := fs.Int("pr", 0, "pull request number")
	bucket := fs.String("bucket", "", "pre-provisioned development S3 bucket")
	providers := fs.String("providers", "", "comma-separated providers to run (default: all)")
	if err := fs.Parse(args); err != nil {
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
		return reviewpr.Options{}, errors.New("--repo is required")
	}
	if *pr < 1 {
		return reviewpr.Options{}, errors.New("--pr is required")
	}
	if strings.TrimSpace(*bucket) == "" {
		return reviewpr.Options{}, errors.New("--bucket is required")
	}
	return reviewpr.Options{
		Repository: *repo,
		PullNumber: *pr,
		Bucket:     *bucket,
		Providers:  selected,
	}, nil
}

func runFinalize(args []string) int {
	fs := flag.NewFlagSet("finalize", flag.ContinueOnError)
	input := fs.String("input", "", "path to a finalize.json request")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if strings.TrimSpace(*input) == "" {
		fmt.Fprintln(os.Stderr, "--input is required")
		return 2
	}
	raw, err := os.ReadFile(*input)
	if err != nil {
		fmt.Fprintln(os.Stderr, "finalization request could not be read")
		return 1
	}
	req, err := finalize.DecodeRequest(raw)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	store, _, err := artifacts.LoadDefault(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	db, err := postgres.Open(ctx, postgres.URLFromEnv())
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer db.Close()
	pub := finalize.NewGitHubPublisher(githubcli.Run)
	result, err := finalize.Run(ctx, req, finalize.Deps{Store: store, DB: db, Publisher: pub})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Printf("run: %s\n", result.RunID)
	fmt.Printf("outcome: %s\n", result.Outcome)
	if result.Classification != "" {
		fmt.Printf("classification: %s\n", result.Classification)
	}
	if result.Publication != nil {
		status := "published"
		if result.Reused {
			status = "reused"
		}
		fmt.Printf("github: %s %d %s\n", status, result.Publication.ReviewID, result.Publication.URL)
	}
	return 0
}

func runReview(args []string) int {
	fs := flag.NewFlagSet("review", flag.ContinueOnError)
	provider := fs.String("provider", "", "canonical provider id")
	checkout := fs.String("checkout", "", "absolute checkout path")
	contextPath := fs.String("context", "", "absolute context path")
	base := fs.String("base", "", "base commit")
	head := fs.String("head", "", "head commit")
	output := fs.String("output", "", "exclusive native output path")
	model := fs.String("model", "", "native model")
	reasoning := fs.String("reasoning", "", "native reasoning")
	reviewIntensity := fs.String("review-intensity", "", "Claude review intensity: low, medium (default), high; independent of reasoning")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, reviewer.DefaultTimeout)
		defer cancel()
	}

	req := reviewer.ReviewRequest{
		CheckoutPath:    *checkout,
		ContextPath:     *contextPath,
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
			writeStatus(statusPath, "review", err)
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		cfg.ClaudeOAuthToken = token
	}
	err := cfg.ConfigureEvidence(reviewer.EvidenceConfig{Directory: filepath.Join(filepath.Dir(*output), "evidence"), Prefix: "native", Provider: *provider, Model: *model, Reasoning: *reasoning, ReviewIntensity: *reviewIntensity, Operation: "review"})
	if err != nil {
		writeStatus(statusPath, "review", err)
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	adapter, err := reviewer.Lookup(*provider, cfg)
	if err != nil {
		writeStatus(statusPath, "review", err)
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	err = adapter.Review(ctx, req)
	writeStatus(statusPath, "review", err)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

func runNormalize(args []string) int {
	fs := flag.NewFlagSet("normalize", flag.ContinueOnError)
	inputPath := fs.String("input", "", "absolute composed model-input path")
	schemaPath := fs.String("schema", "", "absolute output schema path")
	output := fs.String("output", "", "exclusive normalized output path")
	model := fs.String("model", "", "normalizer model")
	reasoning := fs.String("reasoning", "", "normalizer reasoning")
	operation := fs.String("operation", "", "draft, disposition, or reconcile")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, normalize.DefaultTimeout)
		defer cancel()
	}

	req := normalize.Request{
		InputPath:  *inputPath,
		SchemaPath: *schemaPath,
		OutputPath: *output,
		Model:      *model,
		Reasoning:  *reasoning,
		Operation:  normalize.Operation(*operation),
	}
	statusPath := statusPathFor(*output)
	cfg := reviewer.Config{}
	err := cfg.ConfigureEvidence(reviewer.EvidenceConfig{Directory: filepath.Join(filepath.Dir(*output), "evidence"), Prefix: "native", Provider: reviewer.Codex, Model: *model, Reasoning: *reasoning, Operation: *operation})
	if err == nil {
		err = normalize.NewCodex(cfg).Normalize(ctx, req)
	}
	writeStatus(statusPath, "normalize", err)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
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
		fmt.Fprintln(os.Stderr, "reviewer status could not be encoded; primary classification="+string(status.Classification))
		return
	}
	if writeErr := os.WriteFile(path, append(data, '\n'), 0o600); writeErr != nil {
		fmt.Fprintln(os.Stderr, "reviewer status could not be written; check output-directory permissions and capacity; primary classification="+string(status.Classification))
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

func runCloudStage(args []string) int {
	// Keep machine-readable outcome stdout separate from CloudWatch diagnostics.
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))
	defer slog.SetDefault(previous)
	if len(args) < 1 {
		fmt.Fprintln(os.Stderr, "cloud-stage command is required")
		return 2
	}
	raw, err := cloudstage.RequestFromEnv()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var out cloudstage.Outcome
	switch args[0] {
	case "prepare":
		out, err = cloudstage.Prepare(ctx, raw, cloudstage.Host{})
	case "review":
		out, err = cloudstage.Review(ctx, raw, cloudstage.Host{})
	case "normalize":
		out, err = cloudstage.Normalize(ctx, raw, cloudstage.Host{})
	case "finalize":
		out, err = cloudstage.Finalize(ctx, raw, cloudstage.Host{})
	case "auth":
		out, err = cloudstage.Authenticate(ctx, raw, cloudstage.Host{})
	case "fixture-prepare":
		out, err = cloudstage.FixturePrepare(ctx, raw, cloudstage.Host{})
	default:
		fmt.Fprintf(os.Stderr, "unknown cloud-stage command %q\n", args[0])
		return 2
	}
	if _, writeErr := os.Stdout.Write(cloudstage.EncodeOutcome(out)); writeErr != nil {
		fmt.Fprintln(os.Stderr, "stage outcome could not be written")
		return 1
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

func runHostedStart(args []string) int {
	fs := flag.NewFlagSet("hosted-start", flag.ContinueOnError)
	repo := fs.String("repo", "", "GitHub repository as owner/name")
	pr := fs.Int("pr", 0, "pull request number")
	bucket := fs.String("bucket", "", "artifact bucket (defaults to the deployed bucket)")
	providers := fs.String("providers", "", "comma-separated providers to run (default: reviewers enabled for this repository)")
	if err := fs.Parse(args); err != nil {
		return 2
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
	clients, err := hosted.LoadClients(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	outputs, err := hosted.LoadOutputs(ctx, clients.SSM)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	settings, err := hostedSettings(ctx, clients, outputs, *repo)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	arn, err := hosted.Start(ctx, hosted.StartOptions{
		Settings:   settings,
		Repository: *repo,
		PullNumber: *pr,
		Providers:  selected,
		Bucket:     *bucket,
		Stdout:     os.Stdout,
	}, clients, outputs)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	result, err := hosted.Wait(ctx, clients.SFN, arn)
	fmt.Fprintln(os.Stdout, "review status:", result.Status)
	if result.Output != "" {
		fmt.Fprintln(os.Stdout, "review outcome:", result.Output)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

func hostedSettings(ctx context.Context, clients hosted.Clients, outputs hosted.Outputs, repository string) (*reviewsettings.Snapshot, error) {
	if outputs.SettingsTable == "" {
		return nil, fmt.Errorf("update this installation before configuring a hosted review")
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
		return 0, fmt.Errorf("repository is not accessible")
	}
	if err != nil || status != 200 {
		return 0, fmt.Errorf("GitHub repository identity could not be read")
	}
	var payload struct {
		ID       int64  `json:"id"`
		FullName string `json:"full_name"`
	}
	if json.Unmarshal(body, &payload) != nil || payload.ID < 1 {
		return 0, fmt.Errorf("GitHub repository identity could not be read")
	}
	gotOwner, gotName, parseErr := prepare.ParseRepository(payload.FullName)
	if parseErr != nil || !strings.EqualFold(gotOwner, owner) || !strings.EqualFold(gotName, name) {
		return 0, fmt.Errorf("GitHub repository identity could not be read")
	}
	return payload.ID, nil
}

func runHostedAuth(args []string) int {
	fs := flag.NewFlagSet("hosted-auth", flag.ContinueOnError)
	provider := fs.String("provider", "", "canonical provider id")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	providerID, err := hostedAuthProvider(*provider)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	token := ""
	if providerID == reviewer.Claude {
		// Read before intercepting signals so Ctrl-C still terminates a terminal
		// wait. A submitted line does not require the operator to send EOF.
		token, err = readClaudeSetupToken(os.Stdin)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	clients, err := hosted.LoadClients(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	outputs, err := hosted.LoadOutputs(ctx, clients.SSM)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if err := hosted.Authenticate(ctx, hosted.AuthOptions{
		Provider:       providerID,
		SetupToken:     token,
		Stdout:         os.Stdout,
		ResponseReader: os.Stdin,
	}, clients, outputs); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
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
		return "", fmt.Errorf("Claude setup token could not be read")
	}
	line = strings.TrimRight(line, "\r\n")
	if len(line) > 4096 || strings.TrimSpace(line) == "" {
		return "", fmt.Errorf("Claude setup token is missing or exceeds the size limit")
	}
	return line, nil
}

func runHostedFixture(args []string) int {
	fs := flag.NewFlagSet("hosted-fixture", flag.ContinueOnError)
	providers := fs.String("providers", "", "comma-separated providers to run (default: all)")
	expectFinalizerFailure := fs.Bool("expect-finalizer-failure", false, "prove finalizer-failure aggregation")
	launchFailedProvider := fs.String("launch-failed-provider", "", "exercise a true pre-start image-pull failure for one selected provider")
	if err := fs.Parse(args); err != nil {
		return 2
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
	clients, err := hosted.LoadClients(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	outputs, err := hosted.LoadOutputs(ctx, clients.SSM)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	arn, err := hosted.Start(ctx, hosted.StartOptions{
		Repository:             "acme/widget",
		PullNumber:             1,
		Providers:              selected,
		Fixture:                true,
		ExpectFinalizerFailure: *expectFinalizerFailure,
		LaunchFailedProvider:   *launchFailedProvider,
		Stdout:                 os.Stdout,
	}, clients, outputs)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	result, err := hosted.Wait(ctx, clients.SFN, arn)
	if *expectFinalizerFailure {
		if !result.ProvedFinalizerFailure() {
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
			}
			fmt.Fprintln(os.Stderr, "finalizer-failure aggregation was not proved")
			fmt.Fprintln(os.Stderr, "status:", result.Status)
			return 1
		}
		fmt.Println("fixture status:", result.Status)
		fmt.Println("proved finalizer-failure aggregation")
		return 0
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		fmt.Fprintln(os.Stderr, "status:", result.Status)
		return 1
	}
	fmt.Println("fixture status:", result.Status)
	return 0
}
