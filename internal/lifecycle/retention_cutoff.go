package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/aws/aws-lambda-go/cfn"
)

const retentionCutoffResource = "Custom::ReviewRetentionCutoff"

// The enrollment floor covers reviews written since retention was first enabled.
var reviewRetentionFloor = time.Date(2026, 11, 25, 4, 34, 0, 0, time.UTC)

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
	activationDate := time.Now().UTC().Format(time.RFC3339)
	cutoffDate := reviewRetentionFloor.Format(time.RFC3339)
	physical = fmt.Sprintf("mar-review-retention/%s/%s", activationDate, cutoffDate)
	return physical, map[string]any{"Activated": activationDate, "Cutoff": cutoffDate}, nil
}
