package reviewpr

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

func TestManifestsMatchLanguageNeutralSchemas(t *testing.T) {
	root := repoRoot(t)
	compiler := jsonschema.NewCompiler()
	runSchema := compileSchema(t, compiler, filepath.Join(root, "schemas", "run-manifest.v1.schema.json"))
	attemptSchema := compileSchema(t, compiler, filepath.Join(root, "schemas", "provider-attempt-manifest.v1.schema.json"))

	runRaw, err := json.Marshal(prepare.Manifest{
		SchemaVersion:     "run-manifest.v1",
		RunID:             "abcdefghijklmnop",
		Repository:        prepare.RepositoryIdentity{Owner: "acme", Name: "widget", ID: 1},
		PullRequest:       7,
		BaseCommit:        strings.Repeat("a", 40),
		HeadCommit:        strings.Repeat("b", 40),
		MergeBaseCommit:   strings.Repeat("a", 40),
		SelectedProviders: []string{reviewer.Codex, reviewer.Grok},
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

	successRaw, err := encodeAttempt(AttemptManifest{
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

	credRaw, err := encodeAttempt(AttemptManifest{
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

	invalid := []byte(`{"schema_version":"run-manifest.v1","run_id":"bad"}`)
	if err := validateJSON(runSchema, invalid); err == nil {
		t.Fatal("invalid run manifest was accepted")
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
