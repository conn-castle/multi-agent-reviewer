package taskproof

import (
	"encoding/json"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	st "github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
)

// HistoryStopped extracts only native ECS STOPPED payloads from an owning
// execution's untruncated task completion event. Callback result fields and
// overall workflow success are not termination evidence. Launch coverage must
// be established separately by the caller.
func HistoryStopped(d *st.TaskSucceededEventDetails) (map[string]bool, error) {
	stopped := map[string]bool{}
	if d == nil || !strings.Contains(aws.ToString(d.ResourceType), "ecs") {
		return stopped, nil
	}
	if d.OutputDetails != nil && d.OutputDetails.Truncated {
		return nil, failure.New("task completion history is truncated")
	}
	var obj any
	if json.Unmarshal([]byte(aws.ToString(d.Output)), &obj) != nil {
		return nil, failure.New("task completion history is invalid")
	}
	collectStopped(obj, stopped)
	return stopped, nil
}

func collectStopped(v any, out map[string]bool) {
	switch x := v.(type) {
	case map[string]any:
		if arn, ok := x["TaskArn"].(string); ok && strings.Contains(arn, ":task/") && x["LastStatus"] == "STOPPED" && x["DesiredStatus"] == "STOPPED" && x["StoppedAt"] != nil {
			out[arn] = true
		}
		for _, v := range x {
			collectStopped(v, out)
		}
	case []any:
		for _, v := range x {
			collectStopped(v, out)
		}
	}
}
