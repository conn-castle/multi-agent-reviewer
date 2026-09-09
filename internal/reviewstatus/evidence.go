package reviewstatus

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"time"
)

// Keep only control-plane timestamps/types, never event input/output, task
// overrides or provider-controlled causes. Repeated reports use unique names.
func retainControlHistory(ctx context.Context, store artifacts.Store, bucket, run string, history []types.HistoryEvent) error {
	type event struct {
		ID       int64      `json:"id"`
		Previous int64      `json:"previous"`
		Type     string     `json:"type"`
		Time     *time.Time `json:"time"`
	}
	events := make([]event, 0, len(history))
	for _, e := range history {
		events = append(events, event{e.Id, e.PreviousEventId, string(e.Type), e.Timestamp})
	}
	body, err := json.Marshal(struct {
		Version string  `json:"version"`
		Events  []event `json:"events"`
	}{"workflow-timing.v1", events})
	if err != nil {
		return err
	}
	id, err := artifacts.NewID()
	if err != nil {
		return err
	}
	size, sum := artifacts.HashBytes(body)
	if err := store.PutImmutable(ctx, bucket, "runs/"+run+"/status/history/"+id+".json", bytes.NewReader(body), size, sum, "application/json"); err != nil {
		return fmt.Errorf("workflow timing evidence could not be retained")
	}
	return nil
}
