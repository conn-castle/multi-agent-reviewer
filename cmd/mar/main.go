package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/ecs"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/hosted"
	"github.com/conn-castle/multi-agent-reviewer/internal/install"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "mar:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, in io.Reader, out io.Writer) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		fmt.Fprintln(out, `mar — install Multi-Agent Reviewer in your AWS account

Usage:
  mar version
  mar install --account <12 digits> --region <region> [--profile <profile>] [--github-personal <user> | --github-organization <org> --github-admin <user>] [--yes]
  mar verify  --account <12 digits> --region <region> [--profile <profile>]
  mar github connect (--personal <GitHub username> | --organization <GitHub organization>) [--admin <GitHub username>] --account <account> --region <region> [--profile <profile>]
  mar access configure --owner <GitHub username> --client-id <App client ID> --account <account> --region <region> [--profile <profile>] [--replace]

Install uses a packaged release, not a source checkout or local Docker/CDK.
Private images require MAR_RELEASE_USERNAME and MAR_RELEASE_TOKEN in the environment.
Verify runs a credential-free hosted fixture; AWS usage charges apply.
GitHub connect creates and configures the App; the user only approves GitHub's creation and installation screens.
Access configure is the recovery path for adopting an existing App and reads its OAuth client secret from stdin.
Install also updates existing MAR-owned deployments while preserving configuration.
Destructive migrations and uninstallation are not supported.`)
		return nil
	}
	if args[0] == "version" || args[0] == "--version" {
		b, err := install.Embedded()
		if err != nil {
			fmt.Fprintln(out, "mar development (not an installable release)")
		} else {
			fmt.Fprintln(out, "mar", b.Version)
		}
		return nil
	}
	if args[0] == "access" {
		return access(ctx, args[1:], in, out)
	}
	if args[0] == "github" {
		return github(ctx, args[1:], in, out)
	}
	if args[0] != "install" && args[0] != "verify" {
		return fmt.Errorf("unknown command %q; run mar help", args[0])
	}
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	flags.SetOutput(out)
	var opts install.Options
	var githubPersonal, githubOrganization, githubAdmin string
	flags.StringVar(&opts.Account, "account", "", "expected AWS account (required)")
	flags.StringVar(&opts.Region, "region", "", "AWS region (required)")
	flags.StringVar(&opts.Profile, "profile", "", "AWS shared configuration profile")
	if args[0] == "install" {
		flags.BoolVar(&opts.Yes, "yes", false, "confirm resource creation and AWS charges without a prompt")
		flags.StringVar(&githubPersonal, "github-personal", "", "create and install the GitHub App for this user")
		flags.StringVar(&githubOrganization, "github-organization", "", "create and install the GitHub App for this organization")
		flags.StringVar(&githubAdmin, "github-admin", "", "initial management administrator (defaults to --github-personal user)")
	}
	if err := flags.Parse(args[1:]); err != nil {
		if err == flag.ErrHelp {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("unexpected positional arguments")
	}
	if opts.Account == "" || opts.Region == "" {
		return fmt.Errorf("--account and --region are required")
	}
	timeout := 2 * time.Hour
	if args[0] == "install" && (githubPersonal != "" || githubOrganization != "") {
		timeout = 24 * time.Hour
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if args[0] == "install" {
		if githubPersonal != "" && githubOrganization != "" {
			return fmt.Errorf("choose only one of --github-personal or --github-organization")
		}
		if githubOrganization != "" && githubAdmin == "" {
			return fmt.Errorf("--github-admin is required with --github-organization")
		}
		if githubPersonal != "" && githubAdmin == "" {
			githubAdmin = githubPersonal
		}
		b, err := install.Embedded()
		if err != nil {
			return err
		}
		opts.ReleaseUsername = os.Getenv("MAR_RELEASE_USERNAME")
		opts.ReleaseToken = os.Getenv("MAR_RELEASE_TOKEN")
		if err = install.Install(ctx, b, opts, in, out); err != nil {
			return err
		}
		if githubPersonal == "" && githubOrganization == "" {
			return nil
		}
		owner, ownerType := githubPersonal, "User"
		if githubOrganization != "" {
			owner, ownerType = githubOrganization, "Organization"
		}
		return githubConnect(ctx, opts, owner, ownerType, githubAdmin, b.ID(), out)
	}
	cfg, err := install.AWSConfig(ctx, opts)
	if err != nil {
		return err
	}
	clients := hosted.Clients{Store: &artifacts.S3{Client: s3.NewFromConfig(cfg)}, SSM: ssm.NewFromConfig(cfg), SFN: sfn.NewFromConfig(cfg), ECS: ecs.NewFromConfig(cfg)}
	outputs, err := hosted.LoadOutputs(ctx, clients.SSM)
	if err != nil {
		return err
	}
	arn, err := hosted.Start(ctx, hosted.StartOptions{Fixture: true, Stdout: out}, clients, outputs)
	if err != nil {
		return err
	}
	result, err := hosted.Wait(ctx, clients.SFN, arn)
	if err != nil {
		return fmt.Errorf("fixture %s: %w (status %s, error %s)", arn, err, result.Status, result.Error)
	}
	fmt.Fprintln(out, "Hosted fixture succeeded. This verifies infrastructure, not native provider login or GitHub publication.")
	return nil
}
