package reviewpr

import (
	"encoding/json"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

func TestManifestsMatchLanguageNeutralSchemas(t *testing.T) {
	root := repoRoot(t)
	compiler := jsonschema.NewCompiler()
	runSchema := compileSchema(t, compiler, filepath.Join(root, "schemas", "run-manifest.v2.schema.json"))
	attemptSchema := compileSchema(t, compiler, filepath.Join(root, "schemas", "provider-attempt-manifest.v3.schema.json"))

	runRaw, err := json.Marshal(prepare.Manifest{
		SchemaVersion:     prepare.RunManifestSchema,
		RunID:             "abcdefghijklmnop",
		Repository:        prepare.RepositoryIdentity{Owner: "acme", Name: "widget", ID: 1},
		PullRequest:       7,
		BaseCommit:        strings.Repeat("a", 40),
		HeadCommit:        strings.Repeat("b", 40),
		MergeBaseCommit:   strings.Repeat("a", 40),
		SelectedReviewers: []string{reviewer.Codex, reviewer.Grok},
		PreparedAt:        time.Date(2026, 9, 4, 3, 0, 0, 0, time.UTC).Format(time.RFC3339),
		Artifacts: []prepare.Artifact{
			{Path: "checkout.tar.gz", SizeBytes: 12, SHA256: strings.Repeat("c", 64)},
			{Path: "context/README.md", SizeBytes: 8, SHA256: strings.Repeat("d", 64)},
			{Path: "diff.patch", SizeBytes: 4, SHA256: strings.Repeat("e", 64)},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := validateJSON(runSchema, runRaw); err != nil {
		t.Fatalf("run manifest: %v", err)
	}
	var configured prepare.Manifest
	if err := json.Unmarshal(runRaw, &configured); err != nil {
		t.Fatal(err)
	}
	snapshot, err := reviewsettings.Empty().Resolve(1)
	if err != nil {
		t.Fatal(err)
	}
	v := snapshot.Settings.Reviewers["claude"]
	v.Model = "sonnet[1m]"
	v.Reasoning, v.ReviewIntensity = "high", "low"
	snapshot.Settings.Reviewers["claude"] = v
	configured.Settings = &snapshot
	limit := 0
	configured.Settings.Settings.AutomaticFollowups = &limit
	configured.Admission = &reviewprogress.Admission{RunID: configured.RunID, Ordinal: 2, Head: configured.HeadCommit, Base: configured.BaseCommit, Checkpoint: &reviewprogress.Checkpoint{Ordinal: 1, Head: strings.Repeat("c", 40), Base: configured.BaseCommit}}
	configured.ReviewRange = &prepare.ReviewRange{Scope: "incremental", BaseCommit: strings.Repeat("c", 40), Reason: "changes since successful review"}
	configuredRaw, err := json.Marshal(configured)
	if err != nil {
		t.Fatal(err)
	}
	if err := validateJSON(runSchema, configuredRaw); err != nil {
		t.Fatal("settings-bearing manifest rejected", err)
	}
	for _, field := range []string{"selected_providers", "review_ranges"} {
		var obsolete map[string]any
		if err := json.Unmarshal(configuredRaw, &obsolete); err != nil {
			t.Fatal(err)
		}
		obsolete[field] = []string{"codex"}
		raw, err := json.Marshal(obsolete)
		if err != nil {
			t.Fatal(err)
		}
		if err := validateJSON(runSchema, raw); err == nil {
			t.Fatalf("v2 accepted obsolete field %s", field)
		}
	}
	var both map[string]any
	if err := json.Unmarshal(configuredRaw, &both); err != nil {
		t.Fatal(err)
	}
	inner := both["settings"].(map[string]any)["settings"].(map[string]any)
	inner["reviewer_instances"] = []any{map[string]any{"id": "claude", "label": "Claude", "provider": "claude", "enabled": true, "model": "opus", "reasoning": "high"}}
	bothRaw, err := json.Marshal(both)
	if err != nil {
		t.Fatal(err)
	}
	if err := validateJSON(runSchema, bothRaw); err == nil {
		t.Fatal("legacy and instance settings formats were both accepted")
	}
	// Presence of an empty legacy object still specifies both formats. The
	// runtime validator and external schema must agree on that boundary.
	inner["reviewers"] = map[string]any{}
	bothRaw, err = json.Marshal(both)
	if err != nil {
		t.Fatal(err)
	}
	if err := validateJSON(runSchema, bothRaw); err == nil {
		t.Fatal("schema accepted both formats with an empty legacy map")
	}
	var decoded prepare.Manifest
	if err := json.Unmarshal(bothRaw, &decoded); err != nil {
		t.Fatal(err)
	}
	if err := decoded.Settings.Validate(); err == nil {
		t.Fatal("runtime accepted both formats with an empty legacy map")
	}

	for _, badPath := range []string{"..", ".", "../secret", "a/../b", "a/./b", "dir/.."} {
		var runObj map[string]any
		if err := json.Unmarshal(runRaw, &runObj); err != nil {
			t.Fatal(err)
		}
		arts := runObj["artifacts"].([]any)
		firstArt := arts[0].(map[string]any)
		firstArt["path"] = badPath
		badRaw, err := json.Marshal(runObj)
		if err != nil {
			t.Fatal(err)
		}
		if err := validateJSON(runSchema, badRaw); err == nil {
			t.Fatalf("run manifest allowed traversal path: %s", badPath)
		}
	}

	successRaw, err := stage.EncodeAttempt(AttemptManifest{
		SchemaVersion:     attemptManifestSchema,
		RunID:             "abcdefghijklmnop",
		ProviderAttemptID: "codexattempt0001",
		Provider:          reviewer.Codex,
		Input:             InputIdentity{RunManifestPath: "run-manifest.json", RunManifestSHA256: strings.Repeat("f", 64), RunManifestSizeBytes: 32},
		Model:             "gpt-5.6-luna",
		Reasoning:         "low",
		Outcome:           "success",
		Classification:    "success",
		StartedAt:         "2026-09-04T03:00:00Z",
		CompletedAt:       "2026-09-04T03:01:00Z",
		ElapsedMS:         1000,
		NativeOutput:      &RetainedObject{Path: "native-output", SizeBytes: 12, SHA256: strings.Repeat("1", 64)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := validateJSON(attemptSchema, successRaw); err != nil {
		t.Fatalf("success attempt: %v", err)
	}
	var failedWithOutput map[string]any
	if err := json.Unmarshal(successRaw, &failedWithOutput); err != nil {
		t.Fatal(err)
	}
	failedWithOutput["outcome"] = "failed"
	failedWithOutput["classification"] = "native_failed"
	invalidFailed, err := json.Marshal(failedWithOutput)
	if err != nil {
		t.Fatal(err)
	}
	if err := validateJSON(attemptSchema, invalidFailed); err == nil {
		t.Fatal("failed attempt retained a native output")
	}

	var failedWithSuccessClass map[string]any
	if err := json.Unmarshal(successRaw, &failedWithSuccessClass); err != nil {
		t.Fatal(err)
	}
	failedWithSuccessClass["outcome"] = "failed"
	failedWithSuccessClass["classification"] = "success"
	delete(failedWithSuccessClass, "native_output")
	invalidFailedSuccess, err := json.Marshal(failedWithSuccessClass)
	if err != nil {
		t.Fatal(err)
	}
	if err := validateJSON(attemptSchema, invalidFailedSuccess); err == nil {
		t.Fatal("failed attempt allowed success classification")
	}

	credRaw, err := stage.EncodeAttempt(AttemptManifest{
		SchemaVersion:         attemptManifestSchema,
		RunID:                 "abcdefghijklmnop",
		ProviderAttemptID:     "codexattempt0002",
		Provider:              reviewer.Codex,
		Input:                 InputIdentity{RunManifestPath: "run-manifest.json", RunManifestSHA256: strings.Repeat("f", 64), RunManifestSizeBytes: 32},
		Model:                 "gpt-5.6-luna",
		Reasoning:             "low",
		Outcome:               "failed",
		Classification:        "credential_detected",
		StartedAt:             "2026-09-04T03:00:00Z",
		CompletedAt:           "2026-09-04T03:01:00Z",
		ElapsedMS:             1000,
		DiscardedNativeOutput: &DiscardedObject{SHA256: strings.Repeat("2", 64), Reason: "credential_detected"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := validateJSON(attemptSchema, credRaw); err != nil {
		t.Fatalf("credential attempt: %v", err)
	}
	launchRaw, err := stage.EncodeAttempt(AttemptManifest{
		SchemaVersion: attemptManifestSchema, RunID: "abcdefghijklmnop", ProviderAttemptID: "codexattempt0003", Provider: reviewer.Codex,
		Input: InputIdentity{RunManifestPath: "run-manifest.json", RunManifestSHA256: strings.Repeat("f", 64), RunManifestSizeBytes: 32},
		Model: "gpt-5.6-luna", Reasoning: "low", Outcome: "failed", Classification: "launch_failed",
		StartedAt: "2026-09-04T03:00:00Z", CompletedAt: "2026-09-04T03:01:00Z", ElapsedMS: 1000,
		RecordedBy: "orchestration", LaunchEvidence: &LinkedObject{Path: "providers/codex/review/codexattempt0003/evidence/launch/2.json", SizeBytes: 12, SHA256: strings.Repeat("3", 64)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := validateJSON(attemptSchema, launchRaw); err != nil {
		t.Fatalf("orchestration attempt: %v", err)
	}

	invalid := []byte(`{"schema_version":"run-manifest.v2","run_id":"bad"}`)
	if err := validateJSON(runSchema, invalid); err == nil {
		t.Fatal("invalid run manifest was accepted")
	}

	reviewSchema := compileSchema(t, compiler, filepath.Join(root, "schemas", normalize.SchemaFileName))
	for _, path := range []string{"file.go", ".gitignore", ".github/workflows/ci.yml", "dir/file.name", ".../file", "dir with spaces/file.go"} {
		raw, err := json.Marshal(normalize.Review{
			OverallMarkdown: "Looks good.", Event: normalize.EventApprove,
			InlineComments: []normalize.InlineComment{{Path: path, Line: 1, Side: normalize.SideRight, Body: "Check this."}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := validateJSON(reviewSchema, raw); err != nil {
			t.Fatalf("valid relative path %q: %v", path, err)
		}
	}
	normSchema := compileSchema(t, compiler, filepath.Join(root, "schemas", "normalization-attempt-manifest.v6.schema.json"))
	reviewRaw, err := json.Marshal(normalize.Review{
		OverallMarkdown: "Looks good.",
		Event:           normalize.EventApprove,
		InlineComments:  []normalize.InlineComment{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := validateJSON(reviewSchema, reviewRaw); err != nil {
		t.Fatalf("normalized review: %v", err)
	}
	var extraField map[string]any
	if err := json.Unmarshal(reviewRaw, &extraField); err != nil {
		t.Fatal(err)
	}
	extraField["extra"] = true
	badReview, err := json.Marshal(extraField)
	if err != nil {
		t.Fatal(err)
	}
	if err := validateJSON(reviewSchema, badReview); err == nil {
		t.Fatal("normalized review allowed additional properties")
	}

	for _, invalidReview := range []struct {
		name string
		raw  string
	}{
		{name: "empty overall_markdown", raw: `{"overall_markdown":"","event":"APPROVE","inline_comments":[]}`},
		{name: "empty inline body", raw: `{"overall_markdown":"ok","event":"APPROVE","inline_comments":[{"body":"","path":"file.go","line":1,"side":"RIGHT"}]}`},
		{name: "empty inline path", raw: `{"overall_markdown":"ok","event":"APPROVE","inline_comments":[{"body":"ok","path":"","line":1,"side":"RIGHT"}]}`},
		{name: "zero inline line", raw: `{"overall_markdown":"ok","event":"APPROVE","inline_comments":[{"body":"ok","path":"file.go","line":0,"side":"RIGHT"}]}`},
		{name: "negative inline line", raw: `{"overall_markdown":"ok","event":"APPROVE","inline_comments":[{"body":"ok","path":"file.go","line":-1,"side":"RIGHT"}]}`},
		{name: "file_comments field", raw: `{"overall_markdown":"ok","event":"APPROVE","inline_comments":[],"file_comments":[]}`},
		{name: "absolute inline path", raw: `{"overall_markdown":"ok","event":"APPROVE","inline_comments":[{"body":"ok","path":"/etc/passwd","line":1,"side":"RIGHT"}]}`},
		{name: "dotdot inline path", raw: `{"overall_markdown":"ok","event":"APPROVE","inline_comments":[{"body":"ok","path":"../secret","line":1,"side":"RIGHT"}]}`},
		{name: "dotdot segment inline path", raw: `{"overall_markdown":"ok","event":"APPROVE","inline_comments":[{"body":"ok","path":"a/../b","line":1,"side":"RIGHT"}]}`},
		{name: "nul inline path", raw: `{"overall_markdown":"ok","event":"APPROVE","inline_comments":[{"body":"ok","path":"file\u0000.go","line":1,"side":"RIGHT"}]}`},
	} {
		if err := validateJSON(reviewSchema, []byte(invalidReview.raw)); err == nil {
			t.Fatalf("normalized review schema accepted invalid review (%s)", invalidReview.name)
		}
	}

	native := LinkedObject{Path: "providers/codex/review/codexattempt0001/native-output", SizeBytes: 12, SHA256: strings.Repeat("c", 64)}
	normSuccess, err := stage.EncodeNormalization(NormalizationManifest{
		SchemaVersion:          normalizationManifestSchema,
		RunID:                  "abcdefghijklmnop",
		NormalizationAttemptID: "aggregatenorm000",
		Input: &NormalizationInput{
			RunManifest: LinkedObject{Path: "run-manifest.json", SizeBytes: 12, SHA256: strings.Repeat("a", 64)},
			Diff:        LinkedObject{Path: "diff.patch", SizeBytes: 0, SHA256: strings.Repeat("d", 64)},
			ModelInput:  LinkedObject{Path: "model-input", SizeBytes: 12, SHA256: strings.Repeat("7", 64)},
			Providers: []manifests.NormalizationProviderInput{{
				Provider:          reviewer.Codex,
				ProviderAttemptID: "codexattempt0001",
				AttemptManifest:   LinkedObject{Path: "providers/codex/review/codexattempt0001/manifest.json", SizeBytes: 12, SHA256: strings.Repeat("b", 64)},
				NativeOutput:      &native,
			}},
		},
		Model:                "gpt-5.6-luna",
		Reasoning:            "low",
		Outcome:              "success",
		Classification:       "success",
		StartedAt:            "2026-09-04T03:00:00Z",
		CompletedAt:          "2026-09-04T03:01:00Z",
		ElapsedMS:            1000,
		RawModelOutputSHA256: strings.Repeat("e", 64),
		Instruction:          &VersionedObject{Path: "instruction", SizeBytes: 12, SHA256: strings.Repeat("9", 64), Version: normalize.InstructionVersion},
		OutputSchema:         &VersionedObject{Path: "output-schema", SizeBytes: 12, SHA256: strings.Repeat("8", 64), Version: normalize.SchemaVersion},
		ModelInput:           &RetainedObject{Path: "model-input", SizeBytes: 12, SHA256: strings.Repeat("7", 64)},
		NormalizedOutput:     &RetainedObject{Path: "normalized-output", SizeBytes: 12, SHA256: strings.Repeat("f", 64)},
		DraftOutput:          &RetainedObject{Path: "draft-output", SizeBytes: 12, SHA256: strings.Repeat("a", 64)},
		CallLog:              &RetainedObject{Path: "call-log", SizeBytes: 12, SHA256: strings.Repeat("b", 64)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := validateJSON(normSchema, normSuccess); err != nil {
		t.Fatalf("success normalization: %v", err)
	}
	var successWithoutInstruction map[string]any
	if err := json.Unmarshal(normSuccess, &successWithoutInstruction); err != nil {
		t.Fatal(err)
	}
	delete(successWithoutInstruction, "instruction")
	missingInstruction, err := json.Marshal(successWithoutInstruction)
	if err != nil {
		t.Fatal(err)
	}
	if err := validateJSON(normSchema, missingInstruction); err == nil {
		t.Fatal("success normalization omitted instruction identity")
	}
	var failedNormWithOutput map[string]any
	if err := json.Unmarshal(normSuccess, &failedNormWithOutput); err != nil {
		t.Fatal(err)
	}
	failedNormWithOutput["outcome"] = "failed"
	failedNormWithOutput["classification"] = "invalid_output"
	invalidNorm, err := json.Marshal(failedNormWithOutput)
	if err != nil {
		t.Fatal(err)
	}
	if err := validateJSON(normSchema, invalidNorm); err == nil {
		t.Fatal("failed normalization retained normalized output")
	}

	failedInvalidJSON, err := stage.EncodeNormalization(NormalizationManifest{
		SchemaVersion:          normalizationManifestSchema,
		RunID:                  "abcdefghijklmnop",
		NormalizationAttemptID: "aggregatenorm000",
		Input: &NormalizationInput{
			RunManifest: LinkedObject{Path: "run-manifest.json", SizeBytes: 12, SHA256: strings.Repeat("a", 64)},
			Diff:        LinkedObject{Path: "diff.patch", SizeBytes: 12, SHA256: strings.Repeat("d", 64)},
			ModelInput:  LinkedObject{Path: "model-input", SizeBytes: 12, SHA256: strings.Repeat("7", 64)},
			Providers: []manifests.NormalizationProviderInput{{
				Provider:          reviewer.Grok,
				ProviderAttemptID: "grokattempt00000",
				AttemptManifest:   LinkedObject{Path: "providers/grok/review/grokattempt00000/manifest.json", SizeBytes: 12, SHA256: strings.Repeat("b", 64)},
			}},
		},
		Model:                "gpt-5.6-luna",
		Reasoning:            "low",
		Outcome:              "failed",
		Classification:       "invalid_output",
		StartedAt:            "2026-09-04T03:00:00Z",
		CompletedAt:          "2026-09-04T03:01:00Z",
		ElapsedMS:            1000,
		RawModelOutputSHA256: strings.Repeat("e", 64),
		Instruction:          &VersionedObject{Path: "instruction", SizeBytes: 12, SHA256: strings.Repeat("9", 64), Version: normalize.InstructionVersion},
		OutputSchema:         &VersionedObject{Path: "output-schema", SizeBytes: 12, SHA256: strings.Repeat("8", 64), Version: normalize.SchemaVersion},
		ModelInput:           &RetainedObject{Path: "model-input", SizeBytes: 12, SHA256: strings.Repeat("7", 64)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := validateJSON(normSchema, failedInvalidJSON); err != nil {
		t.Fatalf("failed invalid JSON normalization: %v", err)
	}

	var invalidDiscardedOnInvalidOutput map[string]any
	if err := json.Unmarshal(failedInvalidJSON, &invalidDiscardedOnInvalidOutput); err != nil {
		t.Fatal(err)
	}
	invalidDiscardedOnInvalidOutput["discarded_normalized_output"] = map[string]any{
		"sha256": strings.Repeat("2", 64),
		"reason": "credential_detected",
	}
	badDiscardedRaw, err := json.Marshal(invalidDiscardedOnInvalidOutput)
	if err != nil {
		t.Fatal(err)
	}
	if err := validateJSON(normSchema, badDiscardedRaw); err == nil {
		t.Fatal("noncredential failure allowed discarded_normalized_output")
	}

	failureBeforeInput, err := stage.EncodeNormalization(NormalizationManifest{
		SchemaVersion:          normalizationManifestSchema,
		RunID:                  "abcdefghijklmnop",
		NormalizationAttemptID: "aggregatenorm000",
		Model:                  "gpt-5.6-luna",
		Reasoning:              "low",
		Outcome:                "failed",
		Classification:         "artifact_transfer_failed",
		StartedAt:              "2026-09-04T03:00:00Z",
		CompletedAt:            "2026-09-04T03:01:00Z",
		ElapsedMS:              1000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := validateJSON(normSchema, failureBeforeInput); err != nil {
		t.Fatalf("failure before input identity: %v", err)
	}
}

func compileSchema(t *testing.T, compiler *jsonschema.Compiler, path string) *jsonschema.Schema {
	t.Helper()
	schema, err := compiler.Compile(path)
	if err != nil {
		t.Fatal(err)
	}
	return schema
}

func validateJSON(schema *jsonschema.Schema, raw []byte) error {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return err
	}
	return schema.Validate(v)
}

func repoRoot(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Clean(filepath.Join(wd, "../.."))
}
