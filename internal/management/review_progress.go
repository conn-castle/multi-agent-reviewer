package management

import (
	"bytes"
	"context"
	"errors"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
)

func (s *ReviewService) providerProgress(ctx context.Context, req cloudstage.PrepareRequest, p cloudstage.ProviderWork, agent reviewAgent) reviewAgent {
	key, err := artifacts.RunKey(req.RunID, manifests.ProviderAttemptPath(p.Provider, p.ProviderAttemptID))
	if err != nil {
		agent.State, agent.Message = "Status unavailable", "The reviewer artifact identity is invalid."
		return agent
	}
	found, probed, err := artifacts.ProbeExists(ctx, s.Artifacts, s.Bucket, key)
	if err != nil || !probed {
		operationFailed(ctx, 503, "reviewer_progress_unavailable", err, "run_id", req.RunID)
		agent.State, agent.Message = "Status unavailable", "Reviewer progress could not be read. Check GitHub or retry shortly."
		return agent
	}
	if !found {
		return agent
	}
	var body bytes.Buffer
	_, _, err = s.Artifacts.GetExact(ctx, s.Bucket, key, &body, artifacts.MaxManifestBytes)
	var attempt manifests.ProviderAttempt
	if err == nil {
		attempt, err = manifests.DecodeProviderAttempt(body.Bytes())
	}
	if err == nil && (attempt.RunID != req.RunID || attempt.Provider != p.Provider || attempt.ProviderAttemptID != p.ProviderAttemptID || attempt.ReviewerKey() != p.ReviewerKey()) {
		err = errors.New("reviewer artifact differs from execution")
	}
	if err != nil {
		operationFailed(ctx, 503, "reviewer_progress_invalid", err, "run_id", req.RunID)
		agent.State, agent.Message = "Status unavailable", "The reviewer result could not be verified. Check GitHub or retry shortly."
		return agent
	}
	agent.Model, agent.Reasoning, agent.State = attempt.Model, attempt.Reasoning, attempt.Outcome
	agent.Duration = reviewDuration(time.Duration(attempt.ElapsedMS) * time.Millisecond)
	agent.Message = attempt.Failure
	if agent.Message == "" && attempt.Classification != "success" {
		agent.Message = attempt.Classification
	}
	return agent
}
