package reviewpr

import (
	"strings"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// Options configures review-pr.
type Options struct {
	RepoRoot   string
	Repository string
	PullNumber int
	Bucket     string
	Providers  []string
	Timeout    time.Duration
}

func validateOptions(opts *Options) error {
	if strings.TrimSpace(opts.Repository) == "" {
		return failure.New("repository is required")
	}
	if opts.PullNumber < 1 {
		return failure.New("pull request number is required")
	}
	if !artifacts.ValidBucket(opts.Bucket) {
		return failure.New("S3 bucket name is invalid")
	}
	providers, err := reviewer.SelectIDs(opts.Providers)
	if err != nil {
		return err
	}
	opts.Providers = providers
	if opts.Timeout <= 0 {
		opts.Timeout = reviewer.DefaultTimeout
	}
	return nil
}
