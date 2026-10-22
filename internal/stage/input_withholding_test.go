package stage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

type withholdingAgent func(normalize.Request) error

func (f withholdingAgent) Normalize(_ context.Context, req normalize.Request) error { return f(req) }

func assertRejectedSourceIdentity(t *testing.T, err error, phase string, source []byte) {
	t.Helper()
	var rejected *reviewer.Error
	if !errors.As(err, &rejected) || rejected.Classification != reviewer.CredentialDetected || rejected.Phase != phase || rejected.DiscardedSHA256 != sha(source) {
		t.Fatalf("source rejection lost classification/phase/identity: %v", err)
	}
	if strings.Contains(reviewer.FailureMessage(err), "hunter2") || strings.Contains(err.Error(), "hunter2") {
		t.Fatal("secret in operational error")
	}
}

func assertRejectedObjectsSafe(t *testing.T, store *memStore, prefix string) {
	t.Helper()
	for _, key := range store.keysUnder(prefix) {
		if bytes.Contains(store.objects[key], []byte("hunter2")) {
			t.Fatal("withheld source copied into stage artifacts")
		}
	}
}

func TestExtractionInputWithholdingCommitsSourceIdentity(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	defer slog.SetDefault(previous)
	for _, credential := range []string{`"url": "postgres://admin:hunter2@db"`, `"url": "postgres:\/\/admin:hunter2@db"`} {
		for _, introduction := range []bool{true, false} {
			body := "Finding.\n\n" + credential
			if introduction {
				body = credential + "\n\nFinding."
			}
			store := newMemStore()
			ids := seedRun(t, store, nativeFixture{reviewer.Codex, body})
			id := ExtractionIdentity{RunID: testRun, Provider: ids[0].Provider, ProviderAttemptID: ids[0].AttemptID, NormalizationAttemptID: testNorm}
			work, err := PrepareExtraction(context.Background(), store, testBucket, id)
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			n := withholdingAgent(func(normalize.Request) error { calls++; return errors.New("unexpected agent call") })
			piped, err := normalize.RunExtraction(context.Background(), n, normalize.PipelineWork{Agent: "codex", Model: work.Model, Reasoning: work.Reasoning, WorkDir: t.TempDir()}, work.Source)
			assertRejectedSourceIdentity(t, err, "extract", []byte(body))
			if calls != 0 || piped.Inspected != nil || len(piped.Extraction) != 0 || len(piped.Log) != 0 {
				t.Fatal("source reached agent/output")
			}
			result := CommitExtraction(context.Background(), ExtractionCommit{Store: store, Now: fixedNow, Work: work, Started: fixedNow(), Result: piped, RunErr: err})
			if !ExtractionCommitted(result) {
				t.Fatalf("commit: %v", result.Err)
			}
			m, err := manifests.DecodeExtractionAttempt(store.objects[store.key(result.ManifestPath)])
			if err != nil {
				t.Fatal(err)
			}
			assertRejectedSourceIdentity(t, result.Err, "extract", []byte(body))
			if m.Classification != string(reviewer.CredentialDetected) || m.Outcome != "failed" || m.DiscardedExtraction == nil || m.DiscardedExtraction.SHA256 != sha([]byte(body)) || m.ExtractionOutput != nil {
				t.Fatal("committed input rejection was demoted or misidentified")
			}
			assertRejectedObjectsSafe(t, store, manifests.ExtractionPath(reviewer.Codex, testNorm, ""))
		}
	}
	if strings.Contains(logs.String(), "hunter2") || strings.Contains(logs.String(), "postgres:") {
		t.Fatal("credential in extraction operational logs")
	}
}

func TestGroupingRetainedSourceWithholdingCommitsSourceIdentity(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	defer slog.SetDefault(previous)
	for _, credential := range []string{`"url": "postgres://admin:hunter2@db"`, `"url": "postgres:\/\/admin:hunter2@db"`} {
		body := credential + "\n\nFinding."
		store := newMemStore()
		ids := seedRun(t, store, nativeFixture{reviewer.Codex, body})
		id := ExtractionIdentity{RunID: testRun, Provider: ids[0].Provider, ProviderAttemptID: ids[0].AttemptID, NormalizationAttemptID: testNorm}
		work, err := PrepareExtraction(context.Background(), store, testBucket, id)
		if err != nil {
			t.Fatal(err)
		}
		// Simulate a retained extraction with exact identity/range metadata.
		// Its safe artifact contains no original context prose. The encoded
		// native context was missed by the former raw-only source detector.
		doc := (agent{comments: map[string]string{"Finding.": "### Finding\n\nA concern."}}).extract([]byte(body))
		ref := &reviewer.EvidenceReference{Path: id.path("evidence/call-01/index.json"), Gap: "retained fixture has no native process"}
		// Seed retained records directly: today's CommitExtraction correctly
		// refuses this source, so it cannot create the old successful record.
		manifest := newExtractionManifest(work, fixedNow())
		manifest.Outcome, manifest.Classification = "success", "success"
		manifest.CompletedAt = fixedNow().Format("2006-01-02T15:04:05Z07:00")
		manifest.ExecutionEvidence = ref
		instruction, version, err := normalize.InstructionFor(normalize.OpExtract)
		if err != nil {
			t.Fatal(err)
		}
		instructionObject, err := putExtractionObject(context.Background(), store, work, manifests.ExtractionInstructionName, []byte(instruction), "text/plain")
		if err != nil {
			t.Fatal(err)
		}
		manifest.Instruction = &VersionedObject{Path: instructionObject.Path, SizeBytes: instructionObject.SizeBytes, SHA256: instructionObject.SHA256, Version: version}
		manifest.ExtractionOutput, err = putExtractionObject(context.Background(), store, work, manifests.ExtractionOutputName, doc, "application/json")
		if err != nil {
			t.Fatal(err)
		}
		manifest.CallLog, err = putExtractionObject(context.Background(), store, work, manifests.ExtractionCallLogName, []byte("[]\n"), "application/json")
		if err != nil {
			t.Fatal(err)
		}
		encoded, err := json.Marshal(manifest)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := manifests.DecodeExtractionAttempt(encoded); err != nil {
			t.Fatal(err)
		}
		store.put(t, id.path("manifest.json"), encoded)
		run, err := LoadRunManifest(context.Background(), store, testBucket, testRun)
		if err != nil {
			t.Fatal(err)
		}
		providers, err := LoadProviderAttempts(context.Background(), store, testBucket, testRun, ids)
		if err != nil {
			t.Fatal(err)
		}
		_, err = LoadExtraction(context.Background(), store, testBucket, run, providers[0], testNorm)
		var rejectedLoad *ExtractionLoadError
		if !errors.As(err, &rejectedLoad) || rejectedLoad.ReviewerKey != id.ReviewerKey() || rejectedLoad.Reason != ExtractionInvalid || rejectedLoad.Classification != reviewer.CredentialDetected {
			t.Fatalf("source rejection lost extraction load envelope: %v", err)
		}
		assertRejectedSourceIdentity(t, err, "extract", []byte(body))
		calls := 0
		n := withholdingAgent(func(normalize.Request) error { calls++; return errors.New("unexpected agent call") })
		schemaRoot, err := filepath.Abs(filepath.Join("..", "..", "schemas"))
		if err != nil {
			t.Fatal(err)
		}
		schemas, err := normalize.LoadOperationSchemas(schemaRoot)
		if err != nil {
			t.Fatal(err)
		}
		result := ExecuteGrouping(context.Background(), GroupingRequest{Store: store, Now: fixedNow, Bucket: testBucket, RunID: testRun, NormalizationAttemptID: testNorm, Providers: ids, Schemas: schemas, Normalizer: n, WorkDir: t.TempDir()})
		assertRejectedSourceIdentity(t, result.Err, "group", []byte(body))
		if calls != 0 || result.Review != nil {
			t.Fatal("retained credential source reached grouping or publication")
		}
		m := loadNormalization(t, store, result)
		if m.Classification != string(reviewer.CredentialDetected) || m.Outcome != "failed" || m.DiscardedNormalizedOutput == nil || !artifacts.ValidSHA256(m.DiscardedNormalizedOutput.SHA256) || m.DiscardedNormalizedOutput.SHA256 != sha([]byte(body)) || m.RawModelOutputSHA256 != "" || m.NormalizedOutput != nil {
			t.Fatal("grouping demoted input rejection or fabricated an output identity")
		}
		assertRejectedObjectsSafe(t, store, "normalization/"+testNorm+"/")
		assertRejectedObjectsSafe(t, store, manifests.ExtractionPath(reviewer.Codex, testNorm, ""))
	}
	if strings.Contains(logs.String(), "hunter2") || strings.Contains(logs.String(), "postgres:") {
		t.Fatal("credential in grouping operational logs")
	}
}
