// Package lambdacode carries the release's Lambda deployment packages inside
// the browser worker. Only the worker may import it: the management function
// is one of the packages, so a package it imports cannot embed them.
package lambdacode

import (
	"embed"

	"github.com/conn-castle/multi-agent-reviewer/internal/install"
)

// cmd/package-lambdas writes the archives before a worker build. The directory
// is embedded, so other builds and tests compile without them.
//
//go:embed all:archives
var archives embed.FS

// Archives returns the embedded deployment packages by name. A worker built
// without cmd/package-lambdas has none; install.StageLambdaCode refuses it.
func Archives() install.LambdaArchives {
	out := install.LambdaArchives{}
	for _, name := range install.LambdaPackages {
		if raw, err := archives.ReadFile("archives/" + name + ".zip"); err == nil {
			out[name] = raw
		}
	}
	return out
}
