package main

import (
	"context"
	"encoding/json"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewrecord"
)

type preparationResponse struct {
	cloudstage.Outcome
	ReviewDescription json.RawMessage `json:"review_description,omitempty"`
}

func preparationInvocation(ctx context.Context, input preparationInput, mode, scratch string, store artifacts.Store,
	check func(context.Context) error, makeHost func(string) cloudstage.Host) (preparationResponse, error) {
	ctx = maintenance.WithParent(ctx, input.Execution)
	var capture prepare.DescriptionCapture
	if mode == "prepare" {
		ctx = prepare.WithDescriptionCapture(ctx, &capture)
	}
	out, err := handlePreparation(ctx, input, mode, scratch, store, check, makeHost)
	response := preparationResponse{Outcome: out}
	if err == nil && capture.Committed != nil {
		body, encodeErr := json.Marshal(capture.Committed)
		if encodeErr == nil && len(body) <= reviewrecord.MaxDescriptionBytes {
			response.ReviewDescription = body
		}
	}
	return response, err
}
