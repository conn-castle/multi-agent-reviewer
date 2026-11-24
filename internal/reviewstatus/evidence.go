package reviewstatus

import (
	"bytes"
	"context"
	"encoding/json"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"time"
)

// Keep only control-plane timestamps/types, never event input/output, task
// overrides or provider-controlled causes. Repeated reports use unique names.
// Events inside a Map iteration name their reviewer instance so review and
// normalization launch/start/finish timings are attributable per branch.
func retainControlHistory(ctx context.Context, store artifacts.Store, bucket, run string, history []types.HistoryEvent, providers []cloudstage.ProviderWork) error {
	type event struct {
		ID       int64      `json:"id"`
		Previous int64      `json:"previous"`
		Type     string     `json:"type"`
		Time     *time.Time `json:"time"`
		State    string     `json:"state,omitempty"`
		Reviewer string     `json:"reviewer,omitempty"`
	}
	iterations := mapIterations(history)
	events := make([]event, 0, len(history))
	for _, e := range history {
		name := ""
		if e.StateEnteredEventDetails != nil {
			name = aws.ToString(e.StateEnteredEventDetails.Name)
		} else if e.StateExitedEventDetails != nil {
			name = aws.ToString(e.StateExitedEventDetails.Name)
		}
		instance := ""
		if p, ok := iterationReviewer(iterations, e, providers); ok {
			instance = p.ReviewerKey()
		}
		events = append(events, event{e.Id, e.PreviousEventId, string(e.Type), e.Timestamp, name, instance})
	}
	body, err := json.Marshal(struct {
		Version string  `json:"version"`
		Events  []event `json:"events"`
	}{"workflow-timing.v2", events})
	if err != nil {
		return &reviewer.Error{Classification: reviewer.ArtifactTransfer, Phase: "evidence", Message: "workflow timing evidence could not be encoded", Cause: err}
	}
	id, err := artifacts.NewID()
	if err != nil {
		return &reviewer.Error{Classification: reviewer.ArtifactTransfer, Phase: "evidence", Message: "workflow timing evidence could not be named", Cause: err}
	}
	size, sum := artifacts.HashBytes(body)
	if err := store.PutImmutable(ctx, bucket, "runs/"+run+"/status/history/"+id+".json", bytes.NewReader(body), size, sum, "application/json"); err != nil {
		return &reviewer.Error{Classification: reviewer.ArtifactTransfer, Phase: "evidence", Message: "workflow timing evidence could not be retained", Cause: err}
	}
	return nil
}
