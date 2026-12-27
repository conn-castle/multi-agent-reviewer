package main

import (
	"context"
	"fmt"
	"github.com/conn-castle/multi-agent-reviewer/internal/awsbody"
	"github.com/conn-castle/multi-agent-reviewer/internal/browserinstall"
	"github.com/conn-castle/multi-agent-reviewer/internal/lambdacode"
	"github.com/conn-castle/multi-agent-reviewer/internal/lifecycle"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/nativebuild"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"time"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "internal-native" {
		ctx, cancel := context.WithTimeout(context.Background(), 26*time.Minute)
		defer cancel()
		if err := nativebuild.RunNativeEngineering(ctx, os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "preparing the review tools failed:", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == zipMigration {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stop()
		if err := migrateLambdas(ctx, os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, zipMigration+":", err)
			os.Exit(1)
		}
		return
	}
	phase := os.Getenv("MAR_BROWSER_PHASE")
	component := "browser-install"
	if phase == "lifecycle" {
		component = "lifecycle-prepare"
	}
	logctx.Start(os.Stdout, component, logctx.CodeBuildBuildID, logctx.Token(os.Getenv("CODEBUILD_BUILD_ID")))
	ctx := logctx.With(context.Background(), "release_id", logctx.Token(os.Getenv("MAR_RELEASE_ID")),
		"installation_id", logctx.Token(os.Getenv("MAR_INSTALLATION_ID")), "execution_arn", logctx.ExecutionARN(os.Getenv("MAR_INSTALL_EXECUTION")),
		"update_operation_id", logctx.Token(os.Getenv("MAR_LIFECYCLE_OPERATION")))
	if phase == "lifecycle" {
		ctx = logctx.With(ctx, "release_id", logctx.Token(os.Getenv("MAR_BUNDLE_ID")))
	}
	logctx.Phase(ctx, "task_start")
	if phase == "lifecycle" {
		// Ends inside the update's 15-minute CodeBuild timeout with its own error.
		ctx, cancel := context.WithTimeout(ctx, 14*time.Minute)
		defer cancel()
		cfg, e := awsbody.LoadConfig(ctx)
		if e == nil {
			e = lifecycle.RunPrepare(ctx, cfg, lambdacode.Archives(), os.Getenv)
		}
		if e != nil {
			slog.Error("lifecycle_prepare_failed", "error_type", fmt.Sprintf("%T", e), "reason", lifecycle.SafeDiagnostic(e))
			os.Exit(1)
		}
		return
	}
	id, err := strconv.ParseInt(os.Getenv("MAR_INITIAL_ADMIN_ID"), 10, 64)
	if err != nil || id <= 0 {
		slog.Error("browser_install_failed", "reason", "administrator_id_invalid")
		os.Exit(1)
	}
	deadline := time.Now().Add(45 * time.Minute)
	parent, err := time.Parse(time.RFC3339Nano, os.Getenv("MAR_INSTALL_DEADLINE"))
	if err != nil {
		slog.Error("browser_install_failed", "reason", "workflow_deadline_invalid")
		os.Exit(1)
	}
	if parent.Before(deadline) {
		deadline = parent
	}
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	err = browserinstall.Run(ctx, browserinstall.Options{LambdaArchives: lambdacode.Archives(), LogLevel: os.Getenv("MAR_LOG_LEVEL"), Installation: os.Getenv("MAR_INSTALLATION_ID"), CacheBucket: os.Getenv("MAR_INSTALL_CACHE_BUCKET"), Account: os.Getenv("MAR_EXPECTED_ACCOUNT"), Region: os.Getenv("AWS_REGION"), AdminID: id, ReleaseID: os.Getenv("MAR_RELEASE_ID"), Token: os.Getenv("MAR_DOWNLOAD_TOKEN"), SetupToken: os.Getenv("MAR_SETUP_TOKEN"), ReleaseSHA: os.Getenv("MAR_RELEASE_SHA256"), WorkerSHA: os.Getenv("MAR_WORKER_SHA256"), Phase: phase, Callback: browserinstall.Callback{RequestID: os.Getenv("MAR_CFN_REQUEST_ID")}})
	if err != nil {
		browserinstall.LogFailure(ctx, err)
		os.Exit(1)
	}
}
