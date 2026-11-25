package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/aws/aws-lambda-go/cfn"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

const retentionCutoffResource = "Custom::ReviewRetentionCutoff"

// This minute falls inside the quiesced first alpha.52 deployment on the
// development installation on November 25. Review writers were paused during
// Apply and reopened at 04:34 UTC, before proof.start at 04:34:58 UTC.
var alpha52FirstDeployment = time.Date(2026, 11, 25, 4, 34, 0, 0, time.UTC)

// The application callback can run well after Assets enabled Object Lock.
// Its timestamp is only the initial health observation.
func (a *AWS) retentionCutoff(ctx context.Context, event cfn.Event) (string, map[string]any, error) {
	physical := event.PhysicalResourceID
	if event.RequestType == cfn.RequestDelete {
		return physical, nil, nil
	}
	if event.RequestType == cfn.RequestUpdate {
		_, dates, ok := strings.Cut(physical, "/")
		activated, cutoff, split := strings.Cut(dates, "/")
		if !ok || !split || !strings.HasPrefix(physical, "mar-review-retention/") {
			return physical, nil, errors.New("review retention cutoff lost its deployment identity")
		}
		return physical, map[string]any{"Activated": activated, "Cutoff": cutoff}, nil
	}
	if event.RequestType != cfn.RequestCreate {
		return physical, nil, errors.New("unsupported review retention cutoff request")
	}
	// Make time for the signed CloudFormation callback if storage is slow.
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	st, err := a.Store.Read(ctx)
	if err != nil {
		return physical, nil, err
	}
	if st.Binding.AppStack != event.StackID {
		return physical, nil, errors.New("review retention cutoff is outside the bound application stack")
	}
	if err := schemaWindow(st); err != nil {
		return physical, nil, err
	}
	rows, err := a.Store.query(ctx, "operation/")
	if err != nil {
		return physical, nil, err
	}
	var operations []Operation
	for _, row := range rows {
		raw, ok := row["data"].(*types.AttributeValueMemberS)
		var op Operation
		if !ok || json.Unmarshal([]byte(raw.Value), &op) != nil {
			// An unreadable record could be an earlier alpha.52 attempt.
			operations = nil
			break
		}
		operations = append(operations, op)
	}
	activated := time.Now().UTC()
	cutoff := reviewRetentionCutoff(activated, operations)
	activationDate, cutoffDate := activated.Format(time.RFC3339), cutoff.Format(time.RFC3339)
	physical = fmt.Sprintf("mar-review-retention/%s/%s", activationDate, cutoffDate)
	return physical, map[string]any{"Activated": activationDate, "Cutoff": cutoffDate}, nil
}

// Use the first local alpha.52 transition if its chronology and quiesced
// Resume are recorded. Ambiguous histories use the first deployment floor so
// that operator updates and lost Assets progress can never move enrollment
// forward. In particular no alpha.54 deployment state is needed.
func reviewRetentionCutoff(observed time.Time, operations []Operation) time.Time {
	var first *Operation
	for i := range operations {
		op := &operations[i]
		if op.Target.Version != "v0.1.0-alpha.52" {
			continue
		}
		if op.Created.IsZero() || op.Updated.IsZero() || op.Updated.Before(op.Created) || op.Updated.After(observed) {
			return alpha52FirstDeployment
		}
		if first != nil && first.Created.Equal(op.Created) {
			return alpha52FirstDeployment
		}
		if first == nil || op.Created.Before(first.Created) {
			first = op
		}
	}
	if first != nil && first.Quiesced && first.Phase == "complete" && first.Step == "resume" {
		// Updated is written before the same transaction reopens both gates.
		at := first.Updated.UTC().Truncate(time.Second)
		if !at.Before(alpha52FirstDeployment) {
			return at
		}
	}
	return alpha52FirstDeployment
}
