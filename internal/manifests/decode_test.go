package manifests

import (
	"bytes"
	"encoding/json"
	"github.com/conn-castle/multi-agent-reviewer/internal/testevidence"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

func TestDecodeConsolidationAttemptRejectsMalformedOptionalFailureMetadata(t *testing.T) {
	validSHA := strings.Repeat("a", 64)
	base := ConsolidationAttempt{Agent: "codex",
		SchemaVersion:          ConsolidationAttemptSchema,
		RunID:                  "abcdefghijklmnop",
		ConsolidationAttemptID: "aggregatenorm000",
		Model:                  "gpt-5.6-luna",
		Reasoning:              "low",
		Outcome:                "failed",
		Classification:         string(reviewer.InvalidOutput),
		StartedAt:              "2026-09-04T04:00:00Z",
		CompletedAt:            "2026-09-04T04:01:00Z",
		ElapsedMS:              1000,
	}
	raw, err := json.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := readConsolidationManifestFixture(t, raw); err != nil {
		t.Fatalf("valid failed attempt rejected: %v", err)
	}
	linked := LinkedObject{Path: "diff.patch", SizeBytes: 4, SHA256: validSHA}
	cases := []struct {
		name string
		mut  func(*ConsolidationAttempt)
	}{
		{"invalid input path", func(m *ConsolidationAttempt) {
			bad := linked
			bad.Path = "../secret"
			m.Input = &ConsolidationInput{
				RunManifest: linked,
				Diff:        bad,
				Providers: []ConsolidationProviderInput{{
					Provider:          reviewer.Codex,
					ProviderAttemptID: "codexattempt0001",
					AttemptManifest:   LinkedObject{Path: ReviewResultPath(reviewer.Codex, reviewer.Codex, "codexattempt0001"), SizeBytes: 4, SHA256: validSHA},
				}},
			}
		}},
		{"invalid instruction version", func(m *ConsolidationAttempt) {
			m.Instruction = &VersionedObject{Path: "instruction", SizeBytes: 4, SHA256: validSHA, Version: "other"}
		}},
		{"invalid output schema path", func(m *ConsolidationAttempt) {
			m.OutputSchema = &VersionedObject{Path: "schema.json", SizeBytes: 4, SHA256: validSHA, Version: "normalized-review.v2"}
		}},
		{"invalid raw digest", func(m *ConsolidationAttempt) {
			m.RawModelOutputSHA256 = "not-a-digest"
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			manifest := base
			tc.mut(&manifest)
			raw, err := json.Marshal(manifest)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := readConsolidationManifestFixture(t, raw); err == nil {
				t.Fatal("malformed optional metadata was accepted")
			}
		})
	}
}

func TestDecodeProviderAttemptRejectsNegativeUnverifiedEvidenceSize(t *testing.T) {
	base := ProviderAttempt{
		CheckoutIntegrity: "unknown",
		SchemaVersion:     ProviderAttemptSchema,
		RunID:             "abcdefghijklmnop",
		Provider:          reviewer.Codex,
		ProviderAttemptID: "codexattempt0001",
		Input: InputIdentity{
			RunManifestPath:      "run-manifest.json",
			RunManifestSHA256:    strings.Repeat("a", 64),
			RunManifestSizeBytes: 1,
		},
		Model:          "gpt-5.6-luna",
		Reasoning:      "low",
		Outcome:        "failed",
		Classification: string(reviewer.InvalidOutput),
		StartedAt:      "2026-09-04T04:00:00Z",
		CompletedAt:    "2026-09-04T04:01:00Z",
		ElapsedMS:      1000,
		ExecutionEvidence: &reviewer.EvidenceReference{
			Path:     ReviewResultPath(reviewer.Codex, reviewer.Codex, "codexattempt0001"),
			Complete: false,
			Gap:      "capture incomplete",
		},
	}
	raw, err := json.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := readProviderManifestFixture(t, raw); err != nil {
		t.Fatalf("incomplete evidence without a digest rejected: %v", err)
	}
	negative := base
	ev := *base.ExecutionEvidence
	ev.SizeBytes = -1
	negative.ExecutionEvidence = &ev
	raw, err = json.Marshal(negative)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := readProviderManifestFixture(t, raw); err == nil {
		t.Fatal("negative unverified evidence size was accepted")
	}
}

func TestDecodeProviderAttemptUnicodeLabel(t *testing.T) {
	m := ProviderAttempt{
		CheckoutIntegrity: "unknown",
		SchemaVersion:     ProviderAttemptSchema, RunID: "abcdefghijklmnop", Provider: reviewer.Codex, ReviewerID: "codex", ProviderAttemptID: "codexattempt0001",
		Input: InputIdentity{RunManifestPath: "run-manifest.json", RunManifestSHA256: strings.Repeat("a", 64), RunManifestSizeBytes: 1},
		Model: "gpt-5.6-luna", Reasoning: "low", Outcome: "failed", Classification: string(reviewer.NativeFailed),
		StartedAt: "2026-09-04T04:00:00Z", CompletedAt: "2026-09-04T04:01:00Z", ElapsedMS: 60000,
	}
	for _, char := range []string{"é", "🧪"} {
		for _, count := range []int{100, 101} {
			m.ReviewerLabel = strings.Repeat(char, count)
			raw, err := json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			got, err := readProviderManifestFixture(t, raw)
			if count == 100 && (err != nil || got.ReviewerLabel != m.ReviewerLabel) {
				t.Fatalf("valid Unicode label did not round trip: %v", err)
			}
			if count == 101 && err == nil {
				t.Fatal("accepted overlong Unicode label")
			}
		}
	}
}

func TestProviderLaunchEvidencePathAndLinkageAreExact(t *testing.T) {
	manifest := ProviderAttempt{
		CheckoutIntegrity: "unknown",
		SchemaVersion:     ProviderAttemptSchema, RunID: "abcdefghijklmnop", Provider: reviewer.Codex, ProviderAttemptID: "codexattempt0001",
		Input: InputIdentity{RunManifestPath: "run-manifest.json", RunManifestSHA256: strings.Repeat("a", 64), RunManifestSizeBytes: 1},
		Model: "gpt-5.6-luna", Reasoning: "low", Outcome: "failed", Classification: string(reviewer.LaunchFailed),
		StartedAt: "2026-09-04T04:00:00Z", CompletedAt: "2026-09-04T04:01:00Z", ElapsedMS: 60000,
		RecordedBy: "orchestration", LaunchEvidence: &LinkedObject{Path: "review/codex/codex/codexattempt0001/evidence/launch/2.json", SizeBytes: 1, SHA256: strings.Repeat("b", 64)},
	}
	for _, bad := range []string{
		"review/codex/codex/codexattempt0001/evidence/launch/../2.json",
		"review/codex/codex/codexattempt0001/evidence/launch/2.json/extra.json",
		"review/codex/codex/codexattempt0001/evidence/launch/02.json",
		"review/codex/codex/codexattempt0001/evidence/launch/3.json",
	} {
		m := manifest
		copy := *manifest.LaunchEvidence
		copy.Path = bad
		m.LaunchEvidence = &copy
		raw, _ := json.Marshal(m)
		if _, err := readProviderManifestFixture(t, raw); err == nil {
			t.Fatalf("unsafe launch path was accepted: %s", bad)
		}
	}
	valid := validLaunchEvidence(t, manifest)
	if err := VerifyProviderLaunchEvidence(valid, manifest); err != nil {
		t.Fatalf("valid evidence linkage rejected: %v", err)
	}
	truncated := []byte(`{"schema_version":"provider-launch-evidence.v1","run_id":"abcdefghijklmnop","provider":"codex","provider_attempt_id":"codexattempt0001","launch_attempt":2}`)
	if err := VerifyProviderLaunchEvidence(truncated, manifest); err == nil {
		t.Fatal("truncated launch evidence was accepted")
	}
	wrong := bytes.Replace(valid, []byte("abcdefghijklmnop"), []byte("wrongrunidentity0"), 1)
	if err := VerifyProviderLaunchEvidence(wrong, manifest); err == nil {
		t.Fatal("wrong-run launch evidence linkage was accepted")
	}
}

func TestLaunchAttemptBoundsMatchSharedContract(t *testing.T) {
	if MaxLaunchAttempt != 2 {
		t.Fatalf("MaxLaunchAttempt=%d want 2", MaxLaunchAttempt)
	}
	for _, name := range []string{"provider-launch-evidence.v1.schema.json", "provider-reconciliation-failure.v2.schema.json"} {
		raw, err := os.ReadFile(filepath.Join("..", "..", "schemas", name))
		if err != nil {
			t.Fatal(err)
		}
		var schema struct {
			Properties struct {
				LaunchAttempt struct {
					Minimum *int `json:"minimum"`
					Maximum *int `json:"maximum"`
				} `json:"launch_attempt"`
			} `json:"properties"`
		}
		if err := json.Unmarshal(raw, &schema); err != nil {
			t.Fatal(err)
		}
		if schema.Properties.LaunchAttempt.Minimum == nil || *schema.Properties.LaunchAttempt.Minimum != 0 || schema.Properties.LaunchAttempt.Maximum == nil || *schema.Properties.LaunchAttempt.Maximum != MaxLaunchAttempt {
			t.Fatalf("%s launch_attempt bounds drifted from MaxLaunchAttempt", name)
		}
	}
}

func TestExtractionEvidenceAndFidelityWarningSchemas(t *testing.T) {
	for _, tc := range []struct {
		version  string
		required []string
	}{
		{NormalizationLaunchEvidenceSchema, []string{"schema_version", "recorded_at", "run_id", "provider", "provider_attempt_id", "normalization_attempt_id", "execution_arn", "error"}},
		{FidelityWarningsSchema, []string{"schema_version", "run_id", "normalization_attempt_id", "warnings"}},
	} {
		t.Run(tc.version, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join("..", "..", "schemas", tc.version+".schema.json"))
			if err != nil {
				t.Fatal(err)
			}
			var schema struct {
				Required   []string
				Properties map[string]struct{ Const any }
			}
			if err := json.Unmarshal(raw, &schema); err != nil {
				t.Fatal(err)
			}
			if schema.Properties["schema_version"].Const != tc.version ||
				!slices.Equal(slices.Sorted(slices.Values(schema.Required)), slices.Sorted(slices.Values(tc.required))) {
				t.Fatalf("schema version or required members differ from the wire contract: %+v", schema)
			}
		})
	}
}

func validLaunchEvidence(t *testing.T, manifest ProviderAttempt) []byte {
	t.Helper()
	digest := "sha256:" + strings.Repeat("d", 64)
	image := "123456789012.dkr.ecr.us-east-1.amazonaws.com/mar-images@" + digest
	raw, err := json.Marshal(map[string]any{
		"schema_version": LaunchEvidenceSchema, "recorded_at": "2026-09-12T04:00:00Z",
		"run_id": manifest.RunID, "provider": manifest.Provider, "provider_attempt_id": manifest.ProviderAttemptID,
		"launch_attempt": 2, "execution_arn": "arn:aws:states:us-east-1:123456789012:execution:review:run",
		"error": "States.TaskFailed", "original_request_id": "unavailable",
		"expected_cluster":         "arn:aws:ecs:us-east-1:123456789012:cluster/cluster",
		"expected_task_definition": "arn:aws:ecs:us-east-1:123456789012:task-definition/codex:1",
		"expected_execution_role":  "arn:aws:iam::123456789012:role/task-execution",
		"expected_image":           image,
		"task": map[string]any{
			"task_arn":            "arn:aws:ecs:us-east-1:123456789012:task/cluster/task-id",
			"task_definition_arn": "arn:aws:ecs:us-east-1:123456789012:task-definition/codex:1",
			"cluster_arn":         "arn:aws:ecs:us-east-1:123456789012:cluster/cluster",
			"created_at":          "2026-09-12T03:46:09Z", "started_at": "unavailable",
			"stopped_at": "2026-09-12T03:46:42Z", "stop_code": "TaskFailedToStart",
			"stopped_reason": "CannotPullContainerError", "container_image": image,
			"container_last_status": "STOPPED", "container_started_at": "unavailable",
			"container_exit_code": nil, "container_reason": "CannotPullContainerError",
		},
		"ecr_probe": map[string]any{
			"at": "2026-09-12T04:00:00Z", "identity": "unavailable", "latency_ms": 1,
			"status": "found", "request_id": "request-1", "digest": digest,
		},
		"retryable": true, "retry_reason": "pre-start image pull failed and current image state does not prove deterministic absence",
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func readProviderManifestFixture(t *testing.T, raw []byte) (ProviderAttempt, error) {
	t.Helper()
	return DecodeReviewManifest(bytes.NewReader(testevidence.ManifestPrefix(t, ReviewResultSchema, json.RawMessage(raw))))
}

func readConsolidationManifestFixture(t *testing.T, raw []byte) (ConsolidationAttempt, error) {
	t.Helper()
	return ReadConsolidateManifest(bytes.NewReader(testevidence.ManifestPrefix(t, ConsolidateResultSchema, json.RawMessage(raw))))
}
