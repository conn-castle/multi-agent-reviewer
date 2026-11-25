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
	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

type withholdingAgent func(findings.Request) error

func (f withholdingAgent) Run(_ context.Context, req findings.Request) error { return f(req) }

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

func TestNormalizationInputWithholdingCommitsSourceIdentity(t *testing.T) {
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
			id := NormalizationIdentity{RunID: testRun, Provider: ids[0].Provider, ProviderAttemptID: ids[0].AttemptID, ConsolidationAttemptID: testNorm}
			work, err := PrepareNormalization(context.Background(), store, testBucket, id)
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			n := withholdingAgent(func(findings.Request) error { calls++; return errors.New("unexpected agent call") })
			piped, err := findings.RunNormalize(context.Background(), n, findings.PipelineWork{Agent: "codex", Model: work.Model, Reasoning: work.Reasoning, WorkDir: t.TempDir()}, work.Source)
			assertRejectedSourceIdentity(t, err, "normalize", []byte(body))
			if calls != 0 || piped.Inspected != nil || len(piped.Normalization) != 0 || len(piped.Log) != 0 {
				t.Fatal("source reached agent/output")
			}
			result := CommitNormalization(context.Background(), NormalizationCommit{Store: store, Now: fixedNow, Work: work, Started: fixedNow(), Result: piped, RunErr: err})
			if !NormalizationCommitted(result) {
				t.Fatalf("commit: %v", result.Err)
			}
			doc, err := manifests.DecodeNormalizeResult(store.objects[store.key(result.ManifestPath)])
			m := doc.Manifest
			if err != nil {
				t.Fatal(err)
			}
			assertRejectedSourceIdentity(t, result.Err, "normalize", []byte(body))
			if m.Classification != string(reviewer.CredentialDetected) || m.Outcome != "failed" || m.DiscardedNormalization == nil || m.DiscardedNormalization.SHA256 != sha([]byte(body)) || m.NormalizationOutput != nil {
				t.Fatal("committed input rejection was demoted or misidentified")
			}
			assertRejectedObjectsSafe(t, store, manifests.NormalizationPath(reviewer.Codex, testNorm, ""))
		}
	}
	if strings.Contains(logs.String(), "hunter2") || strings.Contains(logs.String(), "postgres:") {
		t.Fatal("credential in Normalize operational logs")
	}
}

func TestConsolidationRetainedSourceWithholdingCommitsSourceIdentity(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	defer slog.SetDefault(previous)
	for _, credential := range []string{`"url": "postgres://admin:hunter2@db"`, `"url": "postgres:\/\/admin:hunter2@db"`} {
		body := credential + "\n\nFinding."
		store := newMemStore()
		ids := seedRun(t, store, nativeFixture{reviewer.Codex, body})
		id := NormalizationIdentity{RunID: testRun, Provider: ids[0].Provider, ProviderAttemptID: ids[0].AttemptID, ConsolidationAttemptID: testNorm}
		work, err := PrepareNormalization(context.Background(), store, testBucket, id)
		if err != nil {
			t.Fatal(err)
		}
		// Simulate a retained normalization with exact identity/range metadata.
		// Its safe artifact contains no original context prose. The encoded
		// native context was missed by the former raw-only source detector.
		doc := (agent{comments: map[string]string{"Finding.": "### Finding\n\nA concern."}}).normalize([]byte(body))
		ref := &reviewer.EvidenceReference{Path: id.path("evidence/call-01/index.json"), Gap: "retained fixture has no native process"}
		// Seed retained records directly: today's CommitNormalization correctly
		// refuses this source, so it cannot create the old successful record.
		manifest := newNormalizationManifest(work, fixedNow())
		manifest.Outcome, manifest.Classification = "success", "success"
		manifest.CompletedAt = fixedNow().Format("2006-01-02T15:04:05Z07:00")
		manifest.ExecutionEvidence = ref
		instruction, version, err := findings.InstructionFor(findings.OpNormalize)
		if err != nil {
			t.Fatal(err)
		}
		instructionObject, err := putNormalizationObject(context.Background(), store, work, manifests.NormalizationInstructionName, []byte(instruction), "text/plain")
		if err != nil {
			t.Fatal(err)
		}
		manifest.Instruction = &VersionedObject{Path: instructionObject.Path, SizeBytes: instructionObject.SizeBytes, SHA256: instructionObject.SHA256, Version: version}
		manifest.NormalizationOutput, err = putNormalizationObject(context.Background(), store, work, manifests.NormalizationOutputName, doc, "application/json")
		if err != nil {
			t.Fatal(err)
		}
		manifest.CallLog, err = putNormalizationObject(context.Background(), store, work, manifests.NormalizationCallLogName, []byte("[]\n"), "application/json")
		if err != nil {
			t.Fatal(err)
		}
		encoded, err := json.Marshal(manifest)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := manifests.DecodeNormalizationAttempt(encoded); err != nil {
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
		_, err = LoadNormalization(context.Background(), store, testBucket, run, providers[0], testNorm)
		var rejectedLoad *NormalizationLoadError
		if !errors.As(err, &rejectedLoad) || rejectedLoad.ReviewerKey != id.ReviewerKey() || rejectedLoad.Reason != NormalizationInvalid || rejectedLoad.Classification != reviewer.CredentialDetected {
			t.Fatalf("source rejection lost Normalize load envelope: %v", err)
		}
		assertRejectedSourceIdentity(t, err, "normalize", []byte(body))
		calls := 0
		n := withholdingAgent(func(findings.Request) error { calls++; return errors.New("unexpected agent call") })
		schemaRoot, err := filepath.Abs(filepath.Join("..", "..", "schemas"))
		if err != nil {
			t.Fatal(err)
		}
		schemas, err := findings.LoadOperationSchemas(schemaRoot)
		if err != nil {
			t.Fatal(err)
		}
		result := ExecuteConsolidate(context.Background(), ConsolidateRequest{Store: store, Now: fixedNow, Bucket: testBucket, RunID: testRun, ConsolidationAttemptID: testNorm, Providers: ids, Schemas: schemas, FindingsAgent: n, WorkDir: t.TempDir()})
		assertRejectedSourceIdentity(t, result.Err, "consolidate", []byte(body))
		if calls != 0 || result.Review != nil {
			t.Fatal("retained credential source reached Consolidate or publication")
		}
		m := loadConsolidation(t, store, result)
		if m.Classification != string(reviewer.CredentialDetected) || m.Outcome != "failed" || m.DiscardedConsolidatedOutput == nil || !artifacts.ValidSHA256(m.DiscardedConsolidatedOutput.SHA256) || m.DiscardedConsolidatedOutput.SHA256 != sha([]byte(body)) || m.RawModelOutputSHA256 != "" || m.ConsolidatedOutput != nil {
			t.Fatal("Consolidate demoted input rejection or fabricated an output identity")
		}
		assertRejectedObjectsSafe(t, store, "normalization/"+testNorm+"/")
		assertRejectedObjectsSafe(t, store, manifests.NormalizationPath(reviewer.Codex, testNorm, ""))
	}
	if strings.Contains(logs.String(), "hunter2") || strings.Contains(logs.String(), "postgres:") {
		t.Fatal("credential in Consolidate operational logs")
	}
}

// Write an old-layout fixture to verify historical credential withholding.
func putNormalizationObject(ctx context.Context, store artifacts.Store, work NormalizationWork, name string, body []byte, contentType string) (*RetainedObject, error) {
	id := work.Identity
	key, err := artifacts.NormalizationKey(id.RunID, id.ReviewerKey(), id.ConsolidationAttemptID, name)
	if err != nil {
		return nil, err
	}
	pin := retainedObject(name, body)
	return pin, store.PutImmutable(ctx, work.Bucket, key, bytes.NewReader(body), pin.SizeBytes, pin.SHA256, contentType)
}
