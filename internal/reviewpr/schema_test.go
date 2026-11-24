package reviewpr

import (
	"encoding/json"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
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
	v := snapshot.Settings.Instances[providerIndex("claude")].Reviewer
	v.Model = "sonnet[1m]"
	v.Reasoning, v.ReviewIntensity = "high", "low"
	snapshot.Settings.Instances[providerIndex("claude")].Reviewer = v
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
	inner["reviewers"] = map[string]any{"claude": map[string]any{"enabled": true, "model": "opus", "reasoning": "high"}}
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
	if err := manifests.DecodeJSON(bothRaw, &decoded); err == nil {
		t.Fatal("runtime accepted an unknown settings field")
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

	reviewSchema := compileSchema(t, compiler, filepath.Join(root, "schemas", findings.SchemaFileName))
	for _, path := range []string{"file.go", ".gitignore", ".github/workflows/ci.yml", "dir/file.name", ".../file", "dir with spaces/file.go"} {
		raw, err := json.Marshal(findings.Review{
			OverallMarkdown: "Looks good.", Event: findings.EventApprove,
			InlineComments: []findings.InlineComment{{Path: path, Line: 1, Side: findings.SideRight, Body: "Check this."}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := validateJSON(reviewSchema, raw); err != nil {
			t.Fatalf("valid relative path %q: %v", path, err)
		}
	}
	normSchema := compileSchema(t, compiler, filepath.Join(root, "schemas", "normalization-attempt-manifest.v7.schema.json"))
	normalizationSchema := compileSchema(t, compiler, filepath.Join(root, "schemas", "extraction-attempt-manifest.v1.schema.json"))
	reviewRaw, err := json.Marshal(findings.Review{
		OverallMarkdown: "Looks good.",
		Event:           findings.EventApprove,
		InlineComments:  []findings.InlineComment{},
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
	providerManifest := LinkedObject{Path: "providers/codex/review/codexattempt0001/manifest.json", SizeBytes: 12, SHA256: strings.Repeat("b", 64)}
	runManifest := LinkedObject{Path: "run-manifest.json", SizeBytes: 12, SHA256: strings.Repeat("a", 64)}
	_, normalizeVersion, err := findings.InstructionFor(findings.OpNormalize)
	if err != nil {
		t.Fatal(err)
	}
	_, groupVersion, err := findings.InstructionFor(findings.OpConsolidate)
	if err != nil {
		t.Fatal(err)
	}
	normalizationSuccess := manifests.NormalizationAttempt{Agent: "codex",
		SchemaVersion:          manifests.NormalizationAttemptSchema,
		RunID:                  "abcdefghijklmnop",
		Provider:               reviewer.Codex,
		ProviderAttemptID:      "codexattempt0001",
		ConsolidationAttemptID: "aggregatenorm000",
		Input:                  &manifests.NormalizationInput{RunManifest: runManifest, ProviderAttempt: providerManifest, Source: native},
		Model:                  "gpt-5.6-luna",
		Reasoning:              "low",
		Outcome:                "success",
		Classification:         "success",
		StartedAt:              "2026-09-04T03:00:00Z",
		CompletedAt:            "2026-09-04T03:01:00Z",
		ElapsedMS:              1000,
		Instruction:            &VersionedObject{Path: "instruction", SizeBytes: 12, SHA256: strings.Repeat("9", 64), Version: normalizeVersion},
		NormalizationOutput:    &RetainedObject{Path: "extraction-output", SizeBytes: 12, SHA256: strings.Repeat("f", 64)},
		CallLog:                &RetainedObject{Path: "call-log", SizeBytes: 12, SHA256: strings.Repeat("b", 64)},
		ExecutionEvidence:      &reviewer.EvidenceReference{Path: "extraction/codex/aggregatenorm000/evidence/call-01/index.json", SizeBytes: 12, SHA256: strings.Repeat("e", 64), Complete: true},
	}
	normalizationManifests := map[string]func(*manifests.NormalizationAttempt){
		"success": func(*manifests.NormalizationAttempt) {},
		"failed after input": func(m *manifests.NormalizationAttempt) {
			m.Outcome, m.Classification, m.NormalizationOutput = "failed", "invalid_output", nil
		},
		"failed before input": func(m *manifests.NormalizationAttempt) {
			*m = manifests.NormalizationAttempt{Agent: "codex", SchemaVersion: m.SchemaVersion, RunID: m.RunID, Provider: m.Provider, ProviderAttemptID: m.ProviderAttemptID, ConsolidationAttemptID: m.ConsolidationAttemptID,
				Outcome: "failed", Classification: "artifact_transfer_failed", StartedAt: m.StartedAt, CompletedAt: m.CompletedAt, ElapsedMS: m.ElapsedMS}
		},
	}
	for name, mutate := range normalizationManifests {
		m := normalizationSuccess
		mutate(&m)
		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := manifests.DecodeNormalizationAttempt(raw); err != nil {
			t.Fatalf("runtime rejected %s Normalize: %v", name, err)
		}
		if err := validateJSON(normalizationSchema, raw); err != nil {
			t.Fatalf("schema rejected %s Normalize: %v", name, err)
		}
	}
	for name, mutate := range map[string]func(map[string]any){
		"success without output":   func(m map[string]any) { delete(m, "extraction_output") },
		"success without evidence": func(m map[string]any) { delete(m, "execution_evidence") },
		"failed with output":       func(m map[string]any) { m["outcome"], m["classification"] = "failed", "invalid_output" },
		"copied native source":     func(m map[string]any) { m["native_output"] = map[string]any{"path": "native-output"} },
	} {
		raw, err := json.Marshal(normalizationSuccess)
		if err != nil {
			t.Fatal(err)
		}
		var obj map[string]any
		if err := json.Unmarshal(raw, &obj); err != nil {
			t.Fatal(err)
		}
		mutate(obj)
		bad, err := json.Marshal(obj)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := manifests.DecodeNormalizationAttempt(bad); err == nil {
			t.Fatalf("runtime accepted %s Normalize", name)
		}
		if err := validateJSON(normalizationSchema, bad); err == nil {
			t.Fatalf("schema accepted %s Normalize", name)
		}
	}

	normalization := LinkedObject{Path: "extraction/codex/aggregatenorm000/manifest.json", SizeBytes: 12, SHA256: strings.Repeat("6", 64)}
	normSuccess, err := stage.EncodeConsolidation(ConsolidationManifest{Agent: "codex",
		SchemaVersion:          consolidationManifestSchema,
		RunID:                  "abcdefghijklmnop",
		ConsolidationAttemptID: "aggregatenorm000",
		Input: &ConsolidationInput{
			RunManifest: runManifest,
			Diff:        LinkedObject{Path: "diff.patch", SizeBytes: 0, SHA256: strings.Repeat("d", 64)},
			Providers: []manifests.ConsolidationProviderInput{{
				Provider:          reviewer.Codex,
				ProviderAttemptID: "codexattempt0001",
				AttemptManifest:   providerManifest,
				NativeOutput:      &native,
				Normalization:     &normalization,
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
		Instruction:          &VersionedObject{Path: "instruction", SizeBytes: 12, SHA256: strings.Repeat("9", 64), Version: groupVersion},
		OutputSchema:         &VersionedObject{Path: "output-schema", SizeBytes: 12, SHA256: strings.Repeat("8", 64), Version: findings.SchemaVersion},
		ConsolidatedOutput:   &RetainedObject{Path: "normalized-output", SizeBytes: 12, SHA256: strings.Repeat("f", 64)},
		CallLog:              &RetainedObject{Path: "call-log", SizeBytes: 12, SHA256: strings.Repeat("b", 64)},
		Warnings:             &RetainedObject{Path: "warnings", SizeBytes: 12, SHA256: strings.Repeat("5", 64)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manifests.DecodeConsolidationAttempt(normSuccess); err != nil {
		t.Fatalf("runtime rejected success normalization: %v", err)
	}
	if err := validateJSON(normSchema, normSuccess); err != nil {
		t.Fatalf("success normalization: %v", err)
	}
	for name, mutate := range map[string]func(map[string]any){
		"missing instruction": func(m map[string]any) { delete(m, "instruction") },
		"missing warnings":    func(m map[string]any) { delete(m, "warnings") },
		"failed with output":  func(m map[string]any) { m["outcome"], m["classification"] = "failed", "invalid_output" },
		"composed model input": func(m map[string]any) {
			m["model_input"] = map[string]any{"path": "model-input", "size_bytes": 12, "sha256": strings.Repeat("7", 64)}
		},
		"successful native without extraction": func(m map[string]any) {
			delete(m["input"].(map[string]any)["providers"].([]any)[0].(map[string]any), "extraction")
		},
	} {
		var obj map[string]any
		if err := json.Unmarshal(normSuccess, &obj); err != nil {
			t.Fatal(err)
		}
		mutate(obj)
		bad, err := json.Marshal(obj)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := manifests.DecodeConsolidationAttempt(bad); err == nil {
			t.Fatalf("runtime accepted normalization with %s", name)
		}
		if err := validateJSON(normSchema, bad); err == nil {
			t.Fatalf("schema accepted normalization with %s", name)
		}
	}

	// A failed normalization blocks consolidation before any model call: the
	// committed failure keeps its input linkage but has no call log.
	blocked, err := stage.EncodeConsolidation(ConsolidationManifest{Agent: "codex",
		SchemaVersion:          consolidationManifestSchema,
		RunID:                  "abcdefghijklmnop",
		ConsolidationAttemptID: "aggregatenorm000",
		Input: &ConsolidationInput{
			RunManifest: runManifest,
			Diff:        LinkedObject{Path: "diff.patch", SizeBytes: 12, SHA256: strings.Repeat("d", 64)},
			Providers: []manifests.ConsolidationProviderInput{{
				Provider:          reviewer.Codex,
				ProviderAttemptID: "codexattempt0001",
				AttemptManifest:   providerManifest,
				NativeOutput:      &native,
			}},
		},
		Model:          "gpt-5.6-luna",
		Reasoning:      "low",
		Outcome:        "failed",
		Classification: "invalid_output",
		Failure:        "reviewer codex extraction failed (invalid_output)",
		StartedAt:      "2026-09-04T03:00:00Z",
		CompletedAt:    "2026-09-04T03:01:00Z",
		ElapsedMS:      1000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manifests.DecodeConsolidationAttempt(blocked); err != nil {
		t.Fatalf("runtime rejected extraction-blocked normalization: %v", err)
	}
	if err := validateJSON(normSchema, blocked); err != nil {
		t.Fatalf("extraction-blocked normalization: %v", err)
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
