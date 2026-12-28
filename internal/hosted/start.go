package hosted

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"slices"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

type StartOptions struct {
	Automatic         bool
	Settings          *reviewsettings.Snapshot
	Repository        string
	PullNumber        int
	Providers         []string
	Bucket            string
	Fixture           bool
	UsageLimitFixture bool
	// ResumeCanary builds input for the deployment's resume-canary workflow:
	// live preparation, Checks, recovery and publication on its one configured
	// repository, with fixture reviewers whose Codex review and normalization results
	// hit an injected usage limit on the original attempt only.
	ResumeCanary bool
	// ExpectUnreconciledFailure injects an uncommitted Grok branch. The
	// reconciler cannot prove its outcome, so the fixture execution must fail
	// with provider_reconciliation_failed before normalization.
	ExpectUnreconciledFailure bool
	LaunchFailedProvider      string
}

type ExecutionInput struct {
	LifecycleEpoch         int64                          `json:"lifecycle_epoch,omitempty"`
	StageAgents            *cloudstage.StageAgents        `json:"stage_agents,omitempty"`
	StoredInputPath        string                         `json:"stored_input_path,omitempty"`
	Recovery               *cloudstage.RecoveryReference  `json:"recovery,omitempty"`
	Deployment             *manifests.FixedObjectIdentity `json:"deployment,omitempty"`
	StoredInput            *manifests.FixedObjectIdentity `json:"stored_input,omitempty"`
	Automatic              bool                           `json:"automatic"`
	Settings               *reviewsettings.Snapshot       `json:"settings,omitempty"`
	RunID                  string                         `json:"run_id"`
	Repository             string                         `json:"repository"`
	PullNumber             int                            `json:"pull_number"`
	Bucket                 string                         `json:"bucket"`
	ConsolidationAttemptID string                         `json:"normalization_attempt_id"`
	Providers              []cloudstage.ProviderWork      `json:"providers"`
}

// serviceFailure keeps a fixed MAR message and appends only the allowlisted
// AWS metadata (error code, HTTP status, request ID, transport) rendered by
// artifacts.ServiceFailure. SDK error text is never rendered; the SDK error
// stays reachable through errors.Is/As.
func serviceFailure(ctx context.Context, message, service, operation, resource string, err error) error {
	sf := artifacts.ServiceFailure(ctx, service, operation, resource, err)
	detail, _ := artifacts.ServiceMessage(sf)
	return failure.Wrap(message+": "+detail, sf)
}

func NewExecutionInput(opts StartOptions) (ExecutionInput, error) {
	if opts.ExpectUnreconciledFailure && opts.LaunchFailedProvider != "" {
		return ExecutionInput{}, failure.New("launch-failed and unreconciled-failure fixtures are mutually exclusive")
	}
	if opts.Settings != nil {
		if err := opts.Settings.Validate(); err != nil {
			return ExecutionInput{}, err
		}
		if opts.Fixture {
			return ExecutionInput{}, failure.New("fixture execution cannot use live review settings")
		}
		allowed := opts.Settings.Settings.Enabled()
		if len(allowed) == 0 {
			return ExecutionInput{}, failure.New("all reviewers are disabled for this repository")
		}
		if len(opts.Providers) == 0 {
			opts.Providers = allowed
		}
	}
	providers, err := reviewer.SelectIDs(opts.Providers)
	if err != nil {
		return ExecutionInput{}, err
	}
	if opts.Settings != nil {
		allowed := opts.Settings.Settings.Enabled()
		for _, p := range providers {
			if !slices.Contains(allowed, p) {
				return ExecutionInput{}, failure.New(p + " is disabled in repository settings")
			}
		}
	}
	// Codex's injected failure makes the run recoverable; a successful
	// sibling is what recovery must reuse, so both are required.
	if opts.ResumeCanary && (opts.Fixture || opts.UsageLimitFixture || opts.ExpectUnreconciledFailure || opts.LaunchFailedProvider != "" || opts.Automatic || opts.Settings == nil || !slices.Contains(providers, reviewer.Codex) || len(providers) < 2) {
		return ExecutionInput{}, failure.New("resume canary requires a manual start with repository settings that enable Codex and at least one other reviewer")
	}
	if opts.UsageLimitFixture && (!opts.Fixture || opts.ExpectUnreconciledFailure || opts.LaunchFailedProvider != "" || !slices.Contains(providers, reviewer.Codex)) {
		return ExecutionInput{}, failure.New("usage-limit proof requires an otherwise unmodified fixture with Codex selected")
	}
	if opts.ExpectUnreconciledFailure && !opts.Fixture {
		return ExecutionInput{}, failure.New("unreconciled-failure proof requires a fixture execution")
	}
	if opts.ExpectUnreconciledFailure && !slices.Contains(providers, reviewer.Grok) {
		return ExecutionInput{}, failure.New("unreconciled-failure fixture requires grok in the selected providers")
	}
	if opts.LaunchFailedProvider != "" && (!opts.Fixture || !slices.Contains(providers, opts.LaunchFailedProvider)) {
		return ExecutionInput{}, failure.New("launch-failed fixture provider must be selected")
	}
	runID, err := artifacts.NewID()
	if err != nil {
		return ExecutionInput{}, err
	}
	normAttempt, err := artifacts.NewID()
	if err != nil {
		return ExecutionInput{}, err
	}
	work := make([]cloudstage.ProviderWork, 0, len(providers))
	instances := []reviewsettings.Instance{}
	if opts.Settings != nil {
		for _, item := range opts.Settings.Settings.ReviewerInstances() {
			if item.Enabled && slices.Contains(providers, item.Provider) {
				instances = append(instances, item)
			}
		}
	} else {
		for _, provider := range providers {
			instances = append(instances, reviewsettings.Instance{ID: provider, Provider: provider})
		}
	}
	for _, instance := range instances {
		provider := instance.Provider
		providerAttempt, err := artifacts.NewID()
		if err != nil {
			return ExecutionInput{}, err
		}
		item := cloudstage.ProviderWork{
			ReviewerID:        instance.ID,
			Provider:          provider,
			ProviderAttemptID: providerAttempt,
		}
		if opts.Fixture || opts.ResumeCanary {
			item.ProductOutcome = fixtureOutcome(provider, opts.ExpectUnreconciledFailure, opts.LaunchFailedProvider)
			if opts.UsageLimitFixture || opts.ResumeCanary {
				item.ProductOutcome = "extraction_usage_limit"
				if provider == reviewer.Codex {
					item.ProductOutcome = "usage_limit"
				}
			}
		}
		work = append(work, item)
	}
	return ExecutionInput{
		Automatic:              opts.Automatic,
		Settings:               opts.Settings,
		RunID:                  runID,
		Repository:             opts.Repository,
		PullNumber:             opts.PullNumber,
		Bucket:                 opts.Bucket,
		ConsolidationAttemptID: normAttempt,
		Providers:              work,
	}, nil
}

func fixtureOutcome(provider string, expectUnreconciledFailure bool, launchFailedProvider string) string {
	if provider == launchFailedProvider {
		return "launch_failed"
	}
	if expectUnreconciledFailure && provider == reviewer.Grok {
		return "uncommitted"
	}
	if provider == reviewer.Claude {
		return "native_failed"
	}
	return "success"
}

func NewHandoffID() (string, error) {
	buf := make([]byte, 16)
	if _, err := io.ReadFull(rand.Reader, buf); err != nil {
		return "", failure.New("handoff id could not be minted")
	}
	return hex.EncodeToString(buf), nil
}
