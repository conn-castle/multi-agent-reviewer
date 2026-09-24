package main

import (
	"context"
	"errors"
	"flag"
	"io"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubonboarding"
	"github.com/conn-castle/multi-agent-reviewer/internal/install"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
)

func github(ctx context.Context, inv *invocation, args []string, _ io.Reader, out io.Writer) error {
	if len(args) == 0 || args[0] != "connect" {
		return usage("usage: mar github connect (--personal <GitHub username> | --organization <GitHub organization>) [--admin <GitHub username>] --account <account> --region <region> [--profile <profile>]")
	}
	inv.command = "github connect"
	f := flag.NewFlagSet("github connect", flag.ContinueOnError)
	f.SetOutput(out)
	var awsOpts install.Options
	var personal, organization, admin string
	f.StringVar(&awsOpts.Account, "account", "", "expected AWS account (required)")
	f.StringVar(&awsOpts.Region, "region", "", "AWS region (required)")
	f.StringVar(&awsOpts.Profile, "profile", "", "AWS profile")
	f.StringVar(&personal, "personal", "", "create the App for this GitHub user")
	f.StringVar(&organization, "organization", "", "create the App for this GitHub organization")
	f.StringVar(&admin, "admin", "", "initial management administrator (defaults to --personal user)")
	if err := f.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return flagError(err)
	}
	if f.NArg() != 0 || awsOpts.Account == "" || awsOpts.Region == "" || (personal == "") == (organization == "") {
		return usage("account, region, and exactly one of --personal or --organization are required")
	}
	inv.account, inv.region = awsOpts.Account, awsOpts.Region
	ctx = logctx.With(ctx, "command", inv.command, "account", safeToken(awsOpts.Account), "region", safeToken(awsOpts.Region))
	owner, ownerType := personal, "User"
	if organization != "" {
		owner, ownerType = organization, "Organization"
	}
	if admin == "" {
		admin = personal
	}
	if admin == "" {
		return usage("--admin is required for an organization App")
	}
	b, err := install.Embedded()
	if err != nil {
		return err
	}
	inv.releaseID = b.ID()
	return githubConnect(ctx, awsOpts, owner, ownerType, admin, b.ID(), out)
}

func githubConnect(ctx context.Context, awsOpts install.Options, owner, ownerType, admin, bundleID string, out io.Writer) error {
	cfg, err := install.AWSConfig(ctx, awsOpts)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 24*time.Hour)
	defer cancel()
	return githubonboarding.Connect(ctx, githubonboarding.ConnectOptions{Owner: owner, OwnerType: ownerType, Admin: admin, BundleID: bundleID, Out: out}, githubonboarding.ConnectClients{SSM: ssm.NewFromConfig(cfg), CFN: cloudformation.NewFromConfig(cfg)})
}
