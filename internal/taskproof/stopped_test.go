package taskproof

import (
	"encoding/json"
	"testing"
	"time"
)

func TestDecodeStoppedRejectsInvalidReceiptWithoutReturningFacts(t *testing.T) {
	const cluster = "arn:aws:ecs:us-east-1:123456789012:cluster/test"
	const task = "arn:aws:ecs:us-east-1:123456789012:task/test/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const group = "arn:aws:states:us-east-1:123456789012:execution:example:run"
	receipt := Stopped{
		Version: "ecs-stopped.v1", Cluster: cluster, Task: task, Group: group,
		Definition: "arn:aws:ecs:us-east-1:123456789012:task-definition/worker:1",
		StoppedAt:  time.Date(2026, 11, 22, 14, 0, 0, 0, time.UTC), StopCode: "EssentialContainerExited",
	}
	raw, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := DecodeStopped(raw, cluster, task, group); err != nil || got != receipt {
		t.Fatalf("valid receipt: got %+v, err %v", got, err)
	}
	if got, err := DecodeStopped(raw, cluster, task, group+"-other"); err == nil || got != (Stopped{}) {
		t.Fatalf("invalid receipt returned facts or lacked an error: %+v, %v", got, err)
	}
}
