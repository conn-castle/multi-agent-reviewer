package webhook

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/deployment"
)

func TestDeploymentConfigurationFailureIsRetryableAndStartsNothing(t *testing.T) {
	starter := &fakeStarter{}
	h := testHandler(starter)
	store := &recordingStore{objects: map[string][]byte{}}
	h.Store = store
	h.Deployment = func(context.Context) (deployment.Snapshot, error) {
		return deployment.Snapshot{}, errors.New("configuration unavailable")
	}
	response, err := h.Handle(context.Background(), signedRequest("synchronize"))
	if err != nil || response.StatusCode != 503 || len(starter.calls) != 0 || store.puts != 0 {
		t.Fatalf("configuration failure hidden: response=%+v starts=%d puts=%d err=%v", response, len(starter.calls), store.puts, err)
	}
}

func TestMissingDeploymentLoaderStartsNothing(t *testing.T) {
	starter := &fakeStarter{}
	h := testHandler(starter)
	store := &recordingStore{objects: map[string][]byte{}}
	h.Store = store
	response, err := h.Handle(context.Background(), signedRequest("synchronize"))
	if err != nil || response.StatusCode != 503 || len(starter.calls) != 0 || store.puts != 0 {
		t.Fatalf("missing deployment wiring accepted: response=%+v starts=%d puts=%d err=%v", response, len(starter.calls), store.puts, err)
	}
}

func testDeployment(context.Context) (deployment.Snapshot, error) {
	return deployment.Snapshot{
		SchemaVersion: 1, ImageRepository: "123456789012.dkr.ecr.us-east-1.amazonaws.com/reviewer",
		Images:    map[string]string{"trusted": "sha256:" + strings.Repeat("a", 64)},
		Tasks:     map[string]deployment.Task{"prepare": {Definition: "arn:aws:ecs:us-east-1:123456789012:task-definition/prepare:1", Image: "trusted", CPU: 256, MemoryMiB: 512, TimeoutSeconds: 900}},
		Functions: map[string]deployment.Function{"webhook": {MemoryMiB: 128, TimeoutSeconds: 8}},
		Workflow:  deployment.Workflow{TimeoutSeconds: 10800, ProviderConcurrency: 40, PlatformVersion: "LATEST"},
	}, nil
}

func TestDeploymentRetentionFailureStartsNothing(t *testing.T) {
	starter := &fakeStarter{}
	h := testHandler(starter)
	var logs bytes.Buffer
	h.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	store := &recordingStore{objects: map[string][]byte{}, putErr: errors.New("storage unavailable")}
	h.Store = store
	h.Deployment = func(context.Context) (deployment.Snapshot, error) {
		return deployment.Snapshot{
			SchemaVersion: 1, ImageRepository: "123456789012.dkr.ecr.us-east-1.amazonaws.com/reviewer",
			Images:    map[string]string{"trusted": "sha256:" + strings.Repeat("a", 64)},
			Tasks:     map[string]deployment.Task{"prepare": {Definition: "arn:aws:ecs:us-east-1:123456789012:task-definition/prepare:1", Image: "trusted", CPU: 256, MemoryMiB: 512, TimeoutSeconds: 900}},
			Functions: map[string]deployment.Function{"webhook": {MemoryMiB: 128, TimeoutSeconds: 8}},
			Workflow:  deployment.Workflow{TimeoutSeconds: 10800, ProviderConcurrency: 40, PlatformVersion: "LATEST"},
		}, nil
	}
	response, err := h.Handle(context.Background(), signedRequest("synchronize"))
	if err != nil || response.StatusCode != 503 || len(starter.calls) != 0 || store.puts != 1 || len(store.objects) != 0 {
		t.Fatalf("retention failure hidden: response=%+v starts=%d puts=%d err=%v", response, len(starter.calls), store.puts, err)
	}
	if !strings.Contains(logs.String(), `"operation":"retain_deployment"`) || !strings.Contains(logs.String(), `"operation":"load_deployment","duration_ms":`) {
		t.Fatalf("cannot distinguish snapshot loading from retention: %s", logs.String())
	}
}
