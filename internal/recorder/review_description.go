package recorder

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"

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

func (h *ExecutionHistory) reviewDescription(machine uint8, run string, latestRedrive int32) (*reviewrecord.Description, int32, bool) {
	if len(h.descriptions) == 0 {
		return nil, 0, false
	}
	// The configured namespace orders the live and Resume canary machines.
	var prepareState string
	switch machine {
	case 1:
		prepareState = "ReviewMachinePrepare"
	case 2:
		prepareState = "ResumeCanaryMachinePrepare"
	default:
		return nil, 0, false
	}
	lineage := stateLineage(projectControlHistory(h.events, nil))
	malformed := false
	var redrive int32
	for _, event := range h.events {
		if event.Type == types.HistoryEventTypeExecutionRedriven {
			redrive++
		}
		candidate, ok := h.descriptions[event.Id]
		if !ok || candidate.run != run {
			continue
		}
		entry := lineage.entries[lineage.entry[event.Id]]
		if entry.Type != string(types.HistoryEventTypeTaskStateEntered) || entry.State != prepareState {
			continue
		}
		if candidate.value == nil {
			malformed = malformed || redrive == latestRedrive
			continue
		}
		return candidate.value, redrive, false
	}
	return nil, 0, malformed
}

// storedDescription reads the facts a preparation task observed. Absence is
// ordinary: preparation may not have run or finished, or GitHub reported none.
func (r *recorder) storedDescription(ctx context.Context, run string) (*reviewrecord.Description, bool, outcome) {
	key := artifacts.RunPrefix(run) + "/" + artifacts.PrepareDescriptionPath
	found, err := r.store.ExactObjectExists(ctx, r.bucket, key)
	if err != nil {
		return nil, false, readFailure("probe_review_description", err)
	}
	if !found {
		return nil, false, outcome{}
	}
	body, err := r.readExact(ctx, key, reviewrecord.MaxDescriptionBytes)
	if errors.Is(err, artifacts.ErrSizeLimit) {
		return nil, true, outcome{}
	}
	if err != nil {
		return nil, false, readFailure("read_review_description", err)
	}
	value, err := reviewrecord.DecodeDescription(body)
	return value, err != nil, outcome{}
}

// Read earlier cuts that could have saved this observation. A cut written
// without the observation leaves it eligible for recovery on a redrive.
func (r *recorder) earlierDescriptionCut(ctx context.Context, run, execution string, first, last int32, observation *reviewrecord.Description) (bool, outcome) {
	for redrive := first; redrive < last; redrive++ {
		key := ExecutionEndKey(run, 0, redrive)
		found, err := r.store.ExactObjectExists(ctx, r.bucket, key)
		if err != nil {
			return false, readFailure("probe_earlier_execution_end", err)
		}
		if !found {
			continue
		}
		body, err := r.readExact(ctx, key, MaxExecutionEndBytes)
		if err != nil {
			return false, readFailure("read_earlier_execution_end", err)
		}
		end, err := DecodeExecutionEnd(body, run, 0, redrive)
		if err != nil || end.ExecutionARN != execution || len(end.Description) == 0 {
			continue
		}
		saved, err := reviewrecord.DecodeDescription(end.Description)
		if err == nil && reflect.DeepEqual(saved, observation) {
			return true, outcome{}
		}
	}
	return false, outcome{}
}
