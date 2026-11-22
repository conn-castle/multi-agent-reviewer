package recorder

import (
	"context"
	"encoding/json"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewrecord"
)

type descriptionCandidate struct {
	run   string
	value *reviewrecord.Description // nil means the advertised member was invalid
}

// Keep only bounded, screened candidates while the history pages are in
// memory. Attribution uses the cut's complete previous-event chain.
func (h *ExecutionHistory) observeDescription(e types.HistoryEvent) {
	d := e.TaskSucceededEventDetails
	if e.Type != types.HistoryEventTypeTaskSucceeded || d == nil ||
		aws.ToString(d.ResourceType) != "lambda" || aws.ToString(d.Resource) != "invoke" ||
		d.Output == nil || d.OutputDetails != nil && d.OutputDetails.Truncated {
		return
	}
	var envelope struct {
		Payload map[string]json.RawMessage
	}
	if json.Unmarshal([]byte(*d.Output), &envelope) != nil {
		return
	}
	body, present := envelope.Payload["review_description"]
	if !present {
		return
	}
	var run, stage, status, classification string
	if json.Unmarshal(envelope.Payload["run_id"], &run) != nil || !artifacts.ValidID(run) ||
		json.Unmarshal(envelope.Payload["stage"], &stage) != nil || stage != "prepare" ||
		json.Unmarshal(envelope.Payload["status"], &status) != nil || status != cloudstage.StatusRecorded ||
		json.Unmarshal(envelope.Payload["classification"], &classification) != nil || classification != "success" {
		return
	}
	value, _ := reviewrecord.DecodeDescription(body)
	if h.descriptions == nil {
		h.descriptions = map[int64]descriptionCandidate{}
	}
	h.descriptions[e.Id] = descriptionCandidate{run: run, value: value}
}

func (r *recorder) saveDescription(ctx context.Context, machine string, id item, history *ExecutionHistory) outcome {
	if id.generation != 0 || len(history.descriptions) == 0 {
		return outcome{}
	}
	// The namespace is supplied in Review, Fixture, ResumeCanary order.
	// Use the configured machine's bit: its physical name has a CDK suffix.
	var prepareState string
	switch r.machines[machine] {
	case 1:
		prepareState = "ReviewMachinePrepare"
	case 4:
		prepareState = "ResumeCanaryMachinePrepare"
	default:
		return outcome{} // Synthetic fixture preparation has no GitHub facts.
	}
	lineage := stateLineage(projectControlHistory(history.events, nil))
	malformed := false
	for _, event := range history.events {
		candidate, ok := history.descriptions[event.Id]
		if !ok || candidate.run != id.run {
			continue
		}
		entry := lineage.entries[lineage.entry[event.Id]]
		if entry.Type != string(types.HistoryEventTypeTaskStateEntered) || entry.State != prepareState {
			continue
		}
		if candidate.value == nil {
			// A later attempt in a redrive's cumulative history can still
			// carry a valid body.
			malformed = true
			continue
		}
		key := artifacts.RunPrefix(id.run) + "/" + reviewrecord.DescriptionPath
		result := r.save(ctx, key, reviewrecord.MaxDescriptionBytes, candidate.value, func(body []byte) bool {
			// This key binds the run. Later attempts can observe different
			// GitHub facts or a different manifest. The first valid body wins.
			_, err := reviewrecord.DecodeDescription(body)
			return err == nil
		})
		// Keep the end record's outcome classes: quiet retry, Error and
		// retry, or Error and acknowledge.
		if result.err != nil {
			result.operation = "save_review_description/" + result.operation
		}
		return result
	}
	if malformed {
		return refused("validate_review_description", "Prepare result contains an invalid review description")
	}
	return outcome{}
}
