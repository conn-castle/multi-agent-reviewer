package reviewstatus

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

func TestJoinDiagnosticsThroughReporter(t *testing.T) {
	for _, tc := range []struct {
		name, decision, results string
		want                    []string
	}{
		{"complete", "passed", `[true,true]`, []string{"recorded", "recorded"}},
		{"blocked", "blocked", `[true,false]`, []string{"recorded", "unreconciled"}},
		{"missing", "blocked", `[true]`, []string{"recorded", "missing"}},
		{"malformed", "blocked", `[null,{"secret":"PRIVATE_PAYLOAD"}]`, []string{"invalid", "invalid"}},
		{"extra", "blocked", `[true,true,false]`, []string{"recorded", "recorded"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.prepared()
			store := &evidenceStore{objects: map[string][]byte{}}
			h.r.Evidence = store
			var logs bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(previous) })
			var event Event
			if err := json.Unmarshal([]byte(`{"execution_arn":"`+executionARN+`","join":{"decision":"`+tc.decision+`","results":`+tc.results+`}}`), &event); err != nil {
				t.Fatal(err)
			}
			if err := h.r.Report(context.Background(), event); err != nil {
				t.Fatal(err)
			}
			found := 0
			for key, raw := range store.objects {
				if !strings.Contains(key, "/status/join/") {
					continue
				}
				found++
				var got struct {
					Decision  string `json:"decision"`
					Execution string `json:"execution_arn"`
					Expected  int    `json:"expected_count"`
					Received  int    `json:"received_count"`
					Instances []struct {
						Outcome  string `json:"outcome"`
						Manifest string `json:"manifest"`
						Attempt  string `json:"attempt_id"`
					} `json:"instances"`
				}
				if err := json.Unmarshal(raw, &got); err != nil {
					t.Fatal(err)
				}
				if got.Decision != tc.decision || got.Execution != executionARN || got.Expected != 2 || got.Received != len(event.Join.Results) || len(got.Instances) != 2 {
					t.Fatalf("wrong evidence: %s", raw)
				}
				for i, want := range tc.want {
					if got.Instances[i].Outcome != want || !strings.Contains(got.Instances[i].Manifest, got.Instances[i].Attempt+"/manifest.json") {
						t.Fatalf("wrong instance evidence: %s", raw)
					}
				}
				if strings.Contains(string(raw), "PRIVATE_PAYLOAD") {
					t.Fatal("raw result leaked")
				}
			}
			if found != 1 || !strings.Contains(logs.String(), `"msg":"review_join"`) || strings.Contains(logs.String(), "PRIVATE_PAYLOAD") {
				t.Fatal("missing or unsafe join log")
			}
		})
	}
}

func TestJoinEvidenceFailureRemainsVisible(t *testing.T) {
	h := newHarness(t)
	h.prepared()
	h.r.Evidence = &evidenceStore{objects: map[string][]byte{}, fail: true}
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	defer slog.SetDefault(previous)
	err := h.r.Report(context.Background(), Event{ExecutionARN: executionARN, Join: &JoinObservation{Decision: "blocked", Results: []json.RawMessage{json.RawMessage(`false`)}}})
	var classified *reviewer.Error
	if !errors.As(err, &classified) || classified.Cause == nil || classified.Classification != reviewer.ArtifactTransfer {
		t.Fatalf("lost transfer cause: %v", err)
	}
	if err == nil || !strings.Contains(err.Error(), "join evidence could not be retained") || !strings.Contains(logs.String(), "review_join_storage_failed") || !strings.Contains(logs.String(), `"msg":"review_join"`) || strings.Contains(logs.String(), "backend secret payload") {
		t.Fatalf("missing or unsafe retention failure: %v %s", err, logs.String())
	}
}

func TestRetainedWorkflowHistoryNamesGateWithoutPayloads(t *testing.T) {
	store := &evidenceStore{objects: map[string][]byte{}}
	err := retainControlHistory(context.Background(), store, "bucket", runID, []types.HistoryEvent{
		{Id: 1, Type: types.HistoryEventTypeChoiceStateEntered, StateEnteredEventDetails: &types.StateEnteredEventDetails{Name: aws.String("ReviewMachineReconciliationGate"), Input: aws.String("PRIVATE_PAYLOAD")}},
		{Id: 2, PreviousEventId: 1, Type: types.HistoryEventTypeChoiceStateExited, StateExitedEventDetails: &types.StateExitedEventDetails{Name: aws.String("ReviewMachineReconciliationGate"), Output: aws.String("PRIVATE_PAYLOAD")}},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range store.objects {
		if !strings.Contains(string(raw), "ReviewMachineReconciliationGate") || strings.Contains(string(raw), "PRIVATE_PAYLOAD") {
			t.Fatal("missing state name or leaked payload")
		}
	}
}
