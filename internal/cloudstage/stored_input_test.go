package cloudstage

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifactstest"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

func TestStoredInputHydratesAllInstancesAndRejectsIdentityOrContentChanges(t *testing.T) {
	input := PrepareRequest{RunID: "abcdefghijklmnop", Bucket: "mar-dev-bucket", Repository: "acme/widget", PullNumber: 7, ConsolidationAttemptID: "normalattempt001"}
	settings := reviewsettings.Defaults()
	settings.Instances = []reviewsettings.Instance{}

	settings.Normalize = &reviewsettings.AgentSelection{Agent: "claude", Selection: reviewsettings.Selection{Model: "haiku", Reasoning: "medium"}}
	settings.Consolidate = &reviewsettings.AgentSelection{Agent: "codex", Selection: reviewsettings.Selection{Model: "luna", Reasoning: "high"}}
	for i := 0; i < reviewsettings.MaxEnabledReviewers; i++ {
		id := fmt.Sprintf("opus-%02d", i)
		settings.Instances = append(settings.Instances, reviewsettings.Instance{ID: id, Label: "Identical comparison reviewer", Provider: "claude", Reviewer: reviewsettings.Reviewer{Enabled: true, Selection: reviewsettings.Selection{Model: "opus", Reasoning: "high", ReviewIntensity: "medium"}}})
		input.Providers = append(input.Providers, ProviderWork{ReviewerID: id, Provider: "claude", ProviderAttemptID: fmt.Sprintf("claudeattempt%03d", i)})
	}
	input.Settings = &reviewsettings.Snapshot{Revision: 5, RepositoryID: 42, Settings: settings}
	body, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	size, sum := artifacts.HashBytes(body)
	ref := &manifests.FixedObjectIdentity{SizeBytes: size, SHA256: sum}
	store := &memStore{Store: artifactstest.Store{Objects: map[string][]byte{"runs/" + input.RunID + "/" + StoredInputPath: body}}}
	compact := input
	scheduled := input
	scheduled.Settings = nil
	scheduled.StoredInput = ref
	scheduledRaw, _ := json.Marshal(scheduled)
	if decoded, err := DecodeExecutionInput(scheduledRaw); err != nil || len(decoded.Providers) != reviewsettings.MaxEnabledReviewers {
		t.Fatal("compact workflow schedule rejected", err)
	}
	if _, err := DecodePrepare(scheduledRaw); err == nil {
		t.Fatal("stage request accepted conflicting inline schedule")
	}
	compact.Settings = nil
	compact.Providers = nil
	compact.StoredInput = ref
	compact.StageAgents = StageAgentsFor(input.Settings)
	compact.Admission = &manifests.FixedObjectIdentity{SizeBytes: 1, SHA256: sum}
	raw, _ := json.Marshal(compact)
	decoded, err := DecodePrepare(raw)
	if err != nil {
		t.Fatal(err)
	}
	if err = decoded.hydrate(context.Background(), store); err != nil || len(decoded.Providers) != reviewsettings.MaxEnabledReviewers || len(decoded.Settings.Settings.Instances) != reviewsettings.MaxEnabledReviewers {
		t.Fatal("lost immutable list", err)
	}
	if decoded.Admission == nil || *decoded.Admission != *compact.Admission {
		t.Fatal("hydration lost admission handoff")
	}
	// Fixed-name references cannot redirect the consumer to another object.
	var withPath map[string]any
	if err := json.Unmarshal(scheduledRaw, &withPath); err != nil {
		t.Fatal(err)
	}
	withPath["stored_input"].(map[string]any)["path"] = StoredInputPath
	badRaw, _ := json.Marshal(withPath)
	if _, err := DecodeExecutionInput(badRaw); err == nil {
		t.Fatal("obsolete path field accepted")
	}
	norm := ConsolidateRequest{RunID: input.RunID, Bucket: input.Bucket, Repository: input.Repository, PullNumber: 7, ConsolidationAttemptID: input.ConsolidationAttemptID, StoredInput: ref}
	if err = norm.hydrate(context.Background(), store); err != nil || len(norm.Providers) != reviewsettings.MaxEnabledReviewers {
		t.Fatal("normalization lost inputs", err)
	}
	final := PublishRequest{RunID: input.RunID, Bucket: input.Bucket, Repository: input.Repository, PullNumber: 7, ConsolidationAttemptID: input.ConsolidationAttemptID, StoredInput: ref}
	if err = final.hydrate(context.Background(), store); err != nil || len(final.Providers) != reviewsettings.MaxEnabledReviewers {
		t.Fatal("Publish lost inputs", err)
	}
	wrongRoute := compact
	wrongRoute.StageAgents = &StageAgents{Normalize: "codex", Consolidate: "claude"}
	if err = wrongRoute.hydrate(context.Background(), store); err == nil {
		t.Fatal("accepted routing that differs from frozen stage selections")
	}
	if decoded.Settings.Settings.NormalizeSelection() != *settings.Normalize || decoded.Settings.Settings.ConsolidateSelection() != *settings.Consolidate {
		t.Fatal("hydration changed independent model or reasoning selections")
	}
	compact.PullNumber = 8
	if err = compact.hydrate(context.Background(), store); err == nil {
		t.Fatal("accepted mismatched PR")
	}
	compact.PullNumber = 7
	store.Objects["runs/"+input.RunID+"/"+StoredInputPath] = append(body, ' ')
	if err = compact.hydrate(context.Background(), store); err == nil {
		t.Fatal("accepted altered immutable descriptor")
	}
}
