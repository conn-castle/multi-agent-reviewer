package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/install"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/management"
	"golang.org/x/term"
)

func access(ctx context.Context, inv *invocation, args []string, in io.Reader, out io.Writer) error {
	if len(args) == 0 || args[0] != "configure" {
		return usage("usage: mar access configure --owner <GitHub username> --client-id <existing App client ID> --account <account> --region <region> [--profile <profile>] [--replace]")
	}
	inv.command = "access configure"
	f := flag.NewFlagSet("access configure", flag.ContinueOnError)
	f.SetOutput(out)
	var opts install.Options
	var owner, clientID string
	var replace bool
	f.StringVar(&opts.Account, "account", "", "expected AWS account (required)")
	f.StringVar(&opts.Region, "region", "", "AWS region (required)")
	f.StringVar(&opts.Profile, "profile", "", "AWS profile")
	f.StringVar(&owner, "owner", "", "GitHub username of installation owner")
	f.StringVar(&clientID, "client-id", "", "OAuth client ID of the existing review GitHub App")
	f.BoolVar(&replace, "replace", false, "reset all access to this owner and invalidate all sessions")
	if err := f.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return flagError(err)
	}
	if f.NArg() != 0 || !management.ValidUsername(owner) || clientID == "" || opts.Account == "" || opts.Region == "" {
		return usage("owner username, client ID, account and region are required; no positional arguments")
	}
	inv.account, inv.region = opts.Account, opts.Region
	ctx = logctx.With(ctx, "command", inv.command, "account", safeToken(opts.Account), "region", safeToken(opts.Region))
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	cfg, err := install.AWSConfig(ctx, opts)
	if err != nil {
		return err
	}
	return accessConfigure(ctx, ssm.NewFromConfig(cfg), management.NewGitHub(), owner, clientID, replace, in, out)
}

// accessConfigure configures or recovers management sign-in (the OAuth owner
// and client secret) for an existing App. It does not connect an App for
// reviews. management returns MAR-authored failures with stable reasons.
func accessConfigure(ctx context.Context, p management.Parameters, g management.GitHub, owner, clientID string, replace bool, in io.Reader, out io.Writer) error {
	if replace {
		fmt.Fprintln(out, "Replacing management configuration: all existing sessions and additional access grants will become invalid.")
	}
	fmt.Fprintln(out, "Enter the OAuth client secret from the SAME GitHub App used for reviews (not its private key):")
	clientSecret, err := readSecret(in)
	if err != nil {
		return categorize("client_secret_invalid", err)
	}
	setup, err := management.Configure(ctx, p, g, owner, clientID, clientSecret, replace)
	if err != nil {
		return categorize("access_configure_failed", err)
	}
	fmt.Fprintf(out, "Management configuration saved for @%s (GitHub ID %d). Live GitHub sign-in has not yet been verified.\nSet this Callback URL in that GitHub App: %s/auth/callback\nOpen: %s\n", setup.Owner.Login, setup.Owner.ID, setup.Origin, setup.Origin)
	return nil
}

func readSecret(in io.Reader) (string, error) {
	var raw []byte
	var err error
	if f, ok := in.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		raw, err = term.ReadPassword(int(f.Fd()))
	} else {
		reader := bufio.NewReader(io.LimitReader(in, 514))
		raw, err = reader.ReadBytes('\n')
		if errors.Is(err, io.EOF) {
			err = nil
		}
	}
	if err != nil || len(raw) > 513 {
		return "", failure.New("client secret could not be read (maximum 512 characters)")
	}
	s := strings.TrimSpace(string(raw))
	if s == "" || len(s) > 512 || strings.ContainsAny(s, "\r\n\x00") {
		return "", failure.New("client secret must be one nonempty line")
	}
	return s, nil
}
