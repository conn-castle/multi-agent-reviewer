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
	Automatic  bool
	Settings   *reviewsettings.Snapshot
	Repository string
	PullNumber int
	Providers  []string
	Bucket     string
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
	if opts.Settings != nil {
		if err := opts.Settings.Validate(); err != nil {
			return ExecutionInput{}, err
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
		providerAttempt, err := artifacts.NewID()
		if err != nil {
			return ExecutionInput{}, err
		}
		work = append(work, cloudstage.ProviderWork{
			ReviewerID:        instance.ID,
			Provider:          instance.Provider,
			ProviderAttemptID: providerAttempt,
		})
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

func NewHandoffID() (string, error) {
	buf := make([]byte, 16)
	if _, err := io.ReadFull(rand.Reader, buf); err != nil {
		return "", failure.New("handoff id could not be minted")
	}
	return hex.EncodeToString(buf), nil
}
