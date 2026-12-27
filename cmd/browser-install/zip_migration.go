package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/awsbody"
	"github.com/conn-castle/multi-agent-reviewer/internal/lambdacode"
	"github.com/conn-castle/multi-agent-reviewer/internal/lifecycle"
	"github.com/conn-castle/multi-agent-reviewer/internal/lifecycleruntime"
)

// zipMigration is the operator's one-time move of an installation from
// container-image to ZIP Lambda functions; see docs/zip-lambda-migration.md.
const zipMigration = "migrate-lambdas-to-zip"

func migrateLambdas(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet(zipMigration, flag.ContinueOnError)
	account := flags.String("account", "", "AWS account ID of the installation (required)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *account == "" || flags.NArg() != 0 {
		return errors.New("usage: worker " + zipMigration + " -account <AWS account ID>")
	}
	slog.SetLogLoggerLevel(slog.LevelWarn)
	report := func(message string) { fmt.Println(time.Now().Format(time.TimeOnly), message) }
	cfg, err := awsbody.LoadConfig(ctx)
	if err != nil {
		return err
	}
	a, err := lifecycle.OperatorAWS(ctx, cfg, *account)
	if err != nil {
		return err
	}
	moved := func(ctx context.Context, origin string) error {
		return lifecycleruntime.MoveOrigin(ctx, a.SSM, origin)
	}
	worker, err := executableSHA256()
	if err != nil {
		return err
	}
	return lifecycle.MigrateToZip(a, lambdacode.Archives(), worker, moved, report).Run(ctx)
}

func executableSHA256() (string, error) {
	path, err := os.Executable()
	if err != nil {
		return "", err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}
