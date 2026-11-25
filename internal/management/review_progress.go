package management

import (
	"context"
	"errors"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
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
	agent.Message = attempt.Failure
	if agent.Message == "" && attempt.Classification != "success" {
		agent.Message = attempt.Classification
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
			detail := commit.Manifest.Failure
			if detail == "" {
				detail = commit.Manifest.Classification
			}
			agent.Message = "Normalize failed (" + detail + ")."
		}
	}
	return agent
}
