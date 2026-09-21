package reviewstatus

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/aws/aws-lambda-go/lambdacontext"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// JoinObservation is the gate's control-plane result, not native review output.
// RawMessage allows malformed branch values to be diagnosed without logging them.
type JoinObservation struct {
	Decision string            `json:"decision"`
	Results  []json.RawMessage `json:"results"`
}

func (r Reporter) retainJoin(ctx context.Context, execution string, req cloudstage.PrepareRequest, observation JoinObservation) error {
	type instance struct {
		ReviewerID string `json:"reviewer_id"`
		Provider   string `json:"provider"`
		AttemptID  string `json:"attempt_id"`
		Outcome    string `json:"outcome"`
		Manifest   string `json:"manifest"`
	}
	decision := observation.Decision
	if decision != "passed" && decision != "blocked" {
		decision = "invalid"
	}
	instances := make([]instance, 0, len(req.Providers))
	for i, p := range req.Providers {
		outcome := "missing"
		if i < len(observation.Results) {
			switch string(bytes.TrimSpace(observation.Results[i])) {
			case "true":
				outcome = "recorded"
			case "false":
				outcome = "unreconciled"
			default:
				outcome = "invalid"
			}
		}
		// Each selection has its own attempt, including repeated providers.
		path, err := artifacts.RunKey(req.RunID, manifests.ProviderAttemptPath(p.Provider, p.ProviderAttemptID))
		if err != nil {
			return fmt.Errorf("join evidence instance identity is invalid")
		}
		instances = append(instances, instance{p.ReviewerKey(), p.Provider, p.ProviderAttemptID, outcome, path})
	}
	requestID := ""
	if invocation, ok := lambdacontext.FromContext(ctx); ok {
		requestID = invocation.AwsRequestID
	}
	body, err := json.Marshal(struct {
		Version   string     `json:"version"`
		Time      time.Time  `json:"time"`
		Execution string     `json:"execution_arn"`
		RunID     string     `json:"run_id"`
		RequestID string     `json:"lambda_request_id,omitempty"`
		Bucket    string     `json:"bucket"`
		Decision  string     `json:"decision"`
		Expected  int        `json:"expected_count"`
		Received  int        `json:"received_count"`
		Instances []instance `json:"instances"`
	}{"review-join.v1", time.Now().UTC(), execution, req.RunID, requestID, req.Bucket, decision, len(req.Providers), len(observation.Results), instances})
	if err != nil {
		return err
	}
	level := slog.LevelInfo
	if decision != "passed" {
		level = slog.LevelError
	}
	slog.Log(ctx, level, "review_join", "event", json.RawMessage(body))
	if r.Evidence == nil {
		return nil
	}
	id, err := artifacts.NewID()
	if err != nil {
		return err
	}
	size, hash := artifacts.HashBytes(body)
	key := "runs/" + req.RunID + "/status/join/" + id + ".json"
	if err := r.Evidence.PutImmutable(ctx, req.Bucket, key, bytes.NewReader(body), size, hash, "application/json"); err != nil {
		attrs := []any{"execution_arn", execution, "run_id", req.RunID, "key", key, "error_type", fmt.Sprintf("%T", err)}
		if detail, ok := artifacts.ServiceMessage(err); ok {
			attrs = append(attrs, "service_failure", detail)
		}
		slog.ErrorContext(ctx, "review_join_storage_failed", attrs...)
		return &reviewer.Error{Classification: reviewer.ArtifactTransfer, Phase: "evidence", Message: "join evidence could not be retained", Cause: err}
	}
	return nil
}
