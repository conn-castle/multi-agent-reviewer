package management

import (
	"context"
	"errors"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
)

func (s *ReviewService) providerProgress(ctx context.Context, req cloudstage.PrepareRequest, p cloudstage.ProviderWork, agent reviewAgent) reviewAgent {
	loaded, err := stage.LoadProviderManifest(ctx, s.Artifacts, s.Bucket, req.RunID, stage.ProviderAttemptIdentity{
		Provider: p.Provider, ReviewerID: p.ReviewerID, AttemptID: p.ProviderAttemptID,
	})
	if errors.Is(err, stage.ErrMissing) {
		return agent
	}
	attempt := loaded.Manifest
	if err != nil {
		operationFailed(ctx, 503, "reviewer_progress_invalid", err, "run_id", req.RunID)
		agent.State, agent.Message = "Status unavailable", "Reviewer progress could not be read. Check GitHub or retry shortly."
		if errors.Is(err, stage.ErrInvalidProviderCommit) {
			agent.Message = "The reviewer result could not be verified. Check GitHub or retry shortly."
		}
		return agent
	}
	agent.Model, agent.Reasoning, agent.State = attempt.Model, attempt.Reasoning, attempt.Outcome
	agent.Duration = reviewDuration(time.Duration(attempt.ElapsedMS) * time.Millisecond)
	if attempt.Classification != "success" {
		agent.Message = failureText(reviewer.ProviderOutcomeText(p.Provider, attempt.Classification, attempt.Failure), attempt.Failure)
	}
	if attempt.Outcome == "success" && artifacts.ValidID(req.ConsolidationAttemptID) {
		id := stage.NormalizationIdentity{RunID: req.RunID, ReviewerID: p.ReviewerID, Provider: p.Provider, ProviderAttemptID: p.ProviderAttemptID, ConsolidationAttemptID: req.ConsolidationAttemptID}
		commit, _, err := stage.LoadNormalizeManifest(ctx, s.Artifacts, s.Bucket, id)
		switch {
		case errors.Is(err, stage.ErrMissing):
		case err != nil:
			operationFailed(ctx, 503, "normalize_progress_invalid", err, "run_id", req.RunID)
			agent.State, agent.Message = "Status unavailable", "Normalize progress could not be verified. Check GitHub or retry shortly."
		case commit.Manifest.Outcome == "failed":
			agent.State = "failed"
			agent.Message = findings.StageHeading("Normalize", commit.Manifest.Agent) + ": " + failureText(stage.NormalizeOutcomeText(commit.Manifest), commit.Manifest.Failure)
		}
	}
	return agent
}

// failureText explains a failed stage as the GitHub Check does: MAR's guidance,
// then the saved diagnostic without its labels.
func failureText(guidance, failure string) string {
	text := guidance + "."
	if failure != "" {
		text += " Details: " + reviewer.DiagnosticText(failure)
	}
	return text
}
