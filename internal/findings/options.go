package findings

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"

	"github.com/conn-castle/multi-agent-reviewer/internal/modelcatalog"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

// DiscoverOptions queries Agent Layer's native metadata protocol, without a
// prompt, conversation, model inference, repository sync or custom CLI parser.
func (n DispatchAgent) DiscoverOptions(ctx context.Context, agent string) (choices modelcatalog.Choices, returnedErr error) {
	if !reviewsettings.Known(agent) {
		return choices, classified(reviewer.InvalidRequest, "model-discovery", "unsupported discovery agent")
	}
	binary, err := n.ResolveBinary(agent, "al", "/usr/local/bin/al")
	if err != nil {
		return choices, err
	}
	home, auth, work, checkAuth, err := n.IsolatedInvocationRuntime(agent)
	if err != nil {
		return choices, err
	}
	defer func() { returnedErr = reviewer.CombineRunAuthCheck(returnedErr, checkAuth(ctx, true)) }()
	work, err = filepath.EvalSymlinks(work)
	if err != nil {
		return choices, err
	}
	environment, err := n.DispatchEnvironment(agent, home, auth, work)
	if err != nil {
		return choices, err
	}
	spec := reviewer.ProcessSpec{Path: binary, Args: []string{"dispatch", "options"}, Dir: work, Credential: n.Credential, Limit: 2 << 20, ExtraEnv: append(environment, reviewer.EnvAssignment{Name: "AL_VERSION", Value: agentLayerVersion})}
	if err := prepareAgentDispatchProject(ctx, spec, agent); err != nil {
		return choices, err
	}
	sequence := n.Config.NewProcessSequence(ctx)
	defer func() { returnedErr = sequence.Finish(returnedErr) }()
	result, err := sequence.Run(ctx, spec)
	defer result.Zero()
	if err != nil || result.ExitCode != 0 {
		return choices, reviewer.ClassifyNativeFailure(agent, "model-discovery", result, err)
	}
	var response struct {
		Agents []struct {
			Agent     string `json:"agent"`
			Available bool   `json:"available"`
			Model     struct {
				Source      string   `json:"source"`
				Supported   bool     `json:"supported"`
				Suggestions []string `json:"suggestions"`
			} `json:"model"`
			Reasoning struct {
				Suggestions []string `json:"suggestions"`
			} `json:"reasoning_effort"`
		} `json:"agents"`
	}
	if json.Unmarshal(result.Stdout, &response) != nil {
		return choices, classified(reviewer.InvalidOutput, "model-discovery", "Agent Layer returned invalid option JSON")
	}
	found := false
	for _, option := range response.Agents {
		if option.Agent != agent {
			continue
		}
		if found {
			return choices, classified(reviewer.InvalidOutput, "model-discovery", "Agent Layer returned duplicate provider options")
		}
		found = true
		if !option.Available || !option.Model.Supported || option.Model.Source != "harness" {
			return choices, classified(reviewer.NativeFailed, "model-discovery", "native model discovery is unavailable; retry refresh or check the provider connection")
		}
		choices.Models = option.Model.Suggestions
		choices.Efforts = option.Reasoning.Suggestions
	}
	if !found {
		return choices, classified(reviewer.InvalidOutput, "model-discovery", "Agent Layer omitted provider options")
	}
	// MAR's existing Antigravity controls are native model tiers, while Agent
	// Layer intentionally exposes no independent effort override for that agent.
	if agent == reviewer.Antigravity {
		choices.Efforts = []string{"low", "medium", "high"}
	}
	choices.CLI = os.Getenv("MAR_NATIVE_VERSION")
	if err := choices.Validate(); err != nil {
		return choices, classified(reviewer.InvalidOutput, "model-discovery", "Agent Layer returned invalid model choices")
	}
	return choices, nil
}
