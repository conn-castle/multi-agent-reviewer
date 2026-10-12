package main

import (
	"context"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"strings"
)

func scopedRunner(token, root string, run githubcli.Runner) githubcli.Runner {
	return func(ctx context.Context, name string, args []string, opts githubcli.RunOpts) ([]byte, error) {
		var env []string
		for _, pair := range opts.Env {
			key, _, _ := strings.Cut(pair, "=")
			switch key {
			case "GH_TOKEN", "GH_ENTERPRISE_TOKEN", "MAR_DATABASE_URL", "MAR_DATABASE_SECRET", "HOME", "GH_CONFIG_DIR", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "TMPDIR":
				continue
			}
			env = append(env, pair)
		}
		opts.ManageProcessGroup = true
		opts.Env = append(env, "GH_TOKEN="+token, "HOME="+root, "GH_CONFIG_DIR="+root+"/gh", "XDG_CONFIG_HOME="+root+"/xdg", "XDG_STATE_HOME="+root+"/state", "TMPDIR="+root)
		return run(ctx, name, args, opts)
	}
}
