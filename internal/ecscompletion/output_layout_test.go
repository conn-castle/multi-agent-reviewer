package ecscompletion

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

func TestBrokerCompletesAnAttemptWithAnIncompleteOutputLaunch(t *testing.T) {
	b, request, api, store, raw := brokerFixture(t)
	const path = "providers/codex/review/codexattempt0001/"
	key := "runs/abcdefghijklmnop/" + path + "manifest.json"
	var manifest manifests.ProviderAttempt
	if err := json.Unmarshal(store.objects[key], &manifest); err != nil {
		t.Fatal(err)
	}
	task := base64.RawURLEncoding.EncodeToString([]byte(request.TaskARN))
	manifest.ExecutionEvidence = &reviewer.EvidenceReference{
		Path: path + "evidence/agent-output/0/" + task + "/",
		Gap:  "terminal part unavailable",
	}
	body, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	store.objects[key] = body
	// Derive the callback's digest from the exact updated manifest, using the
	// same independently verified result contract as the native task.
	request.ResultSHA256, err = cloudstage.CompletionResult(context.Background(), "review", raw, store)
	if err != nil {
		t.Fatal(err)
	}
	got, err := b.Handle(context.Background(), request)
	if err != nil || got.TaskARN != request.TaskARN || api.calls != 1 {
		t.Fatalf("callback = %+v, err = %v, task successes = %d", got, err, api.calls)
	}
}
