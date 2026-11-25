package reviewindex_test

import (
	"bytes"
	"encoding/json"
	"os"
	"path"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/agentoutput"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/hosted"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// Lay out the same synthetic attempts using the historical storage format.
// Rebind the warning and callback pins to the exact fixture bytes.
func historicalFindings(t *testing.T, s fixtureStore, i hosted.ExecutionInput) {
	t.Helper()
	refs := map[string]manifests.LinkedObject{}
	replace := func(key string) {
		t.Helper()
		if err := os.Remove(s.path(key)); err != nil {
			t.Fatal(err)
		}
	}
	for pos, p := range i.Providers {
		rel := manifests.NormalizeResultPath(p.ReviewerKey(), i.ConsolidationAttemptID)
		key := runKey(i.RunID, rel)
		doc, err := manifests.DecodeNormalizeResult(storedBytes(t, s, key))
		if err != nil {
			t.Fatal(err)
		}
		m := doc.Manifest
		path := func(name string) string {
			return manifests.NormalizationPath(p.ReviewerKey(), i.ConsolidationAttemptID, name)
		}
		for name, body := range map[string][]byte{m.Instruction.Path: doc.Instruction, m.CallLog.Path: doc.CallLog, m.NormalizationOutput.Path: doc.Findings} {
			put(t, s, runKey(i.RunID, path(name)), body)
		}
		evidence := path("evidence/call-01/index.json")
		pin := put(t, s, runKey(i.RunID, evidence), encode(t, doc.Capture.Metadata))
		m.ExecutionEvidence = &reviewer.EvidenceReference{Path: evidence, SizeBytes: pin.SizeBytes, SHA256: pin.SHA256, Complete: doc.Capture.Metadata.Complete, Gap: doc.Capture.Metadata.Gap}
		rel = manifests.NormalizationAttemptPath(p.ReviewerKey(), i.ConsolidationAttemptID)
		pin = put(t, s, runKey(i.RunID, rel), encode(t, m))
		refs[p.ReviewerKey()] = manifests.LinkedObject{Path: rel, SizeBytes: pin.SizeBytes, SHA256: pin.SHA256}
		replace(key)
		req := cloudstage.NormalizeRequest{RunID: i.RunID, Bucket: testBucket, ReviewerID: p.ReviewerKey(), Provider: p.Provider, ProviderAttemptID: p.ProviderAttemptID, ConsolidationAttemptID: i.ConsolidationAttemptID, Fixture: true}
		replaceCallback(t, s, i.RunID, taskARN(20+pos), callDigest(t, s, "extract", req))
	}
	key := runKey(i.RunID, manifests.ConsolidateResultPath(i.ConsolidationAttemptID))
	doc, err := manifests.DecodeConsolidateResult(storedBytes(t, s, key))
	if err != nil {
		t.Fatal(err)
	}
	m := doc.Manifest
	m.ExecutionEvidence = nil
	for pos := range m.Input.Providers {
		p := &m.Input.Providers[pos]
		pin := refs[p.ReviewerKey()]
		p.Normalization = &pin
	}
	warnings, err := manifests.DecodeFidelityWarnings(doc.Warnings)
	if err != nil {
		t.Fatal(err)
	}
	for pos := range warnings.Warnings {
		w := &warnings.Warnings[pos]
		w.Normalization = refs[manifests.ReviewerKey(w.Provider, w.ReviewerID)]
	}
	var calls []findings.CallRecord
	if err := json.Unmarshal(doc.CallLog, &calls); err != nil || len(calls) == 0 || doc.Capture == nil || len(doc.Capture.Calls) != len(calls) {
		t.Fatalf("expected captured Consolidate calls: %v", err)
	}
	rel := manifests.ConsolidationAttemptPath(i.ConsolidationAttemptID)
	for n, c := range doc.Capture.Calls {
		evidence := path.Dir(rel) + "/evidence/" + calls[n].CallID + "/index.json"
		pin := put(t, s, runKey(i.RunID, evidence), encode(t, c.Metadata))
		calls[n].ExecutionEvidence = &reviewer.EvidenceReference{Path: evidence, SizeBytes: pin.SizeBytes,
			SHA256: pin.SHA256, Complete: c.Metadata.Complete, Gap: c.Metadata.Gap}
	}

	doc.CallLog = encode(t, calls)
	logPin := put(t, s, runKey(i.RunID, manifests.ConsolidationCallLogPath(i.ConsolidationAttemptID)), doc.CallLog)
	m.CallLog.SizeBytes, m.CallLog.SHA256 = logPin.SizeBytes, logPin.SHA256
	legacy := map[string][]byte{
		manifests.ConsolidationInstructionPath(i.ConsolidationAttemptID): doc.Instruction,
		manifests.ConsolidationSchemaPath(i.ConsolidationAttemptID):      doc.OutputSchema,
		manifests.ConsolidationOutputPath(i.ConsolidationAttemptID):      doc.Output,
	}
	for path, body := range legacy {
		put(t, s, runKey(i.RunID, path), body)
	}
	warningsPin := put(t, s, runKey(i.RunID, manifests.ConsolidationWarningsPath(i.ConsolidationAttemptID)), encode(t, warnings))
	m.Warnings.SizeBytes, m.Warnings.SHA256 = warningsPin.SizeBytes, warningsPin.SHA256
	put(t, s, runKey(i.RunID, manifests.ConsolidationAttemptPath(i.ConsolidationAttemptID)), encode(t, m))
	replace(key)
	req := cloudstage.ConsolidateRequest{RunID: i.RunID, Bucket: testBucket, Repository: i.Repository, PullNumber: i.PullNumber,
		ConsolidationAttemptID: i.ConsolidationAttemptID, Providers: i.Providers}
	replaceCallback(t, s, i.RunID, taskARN(30), callDigest(t, s, "normalize", req))
}

func addConsolidateRetry(t *testing.T, s fixtureStore, i hosted.ExecutionInput) {
	t.Helper()
	rel := manifests.ConsolidateResultPath(i.ConsolidationAttemptID)
	key := runKey(i.RunID, rel)
	doc, err := manifests.DecodeConsolidateResult(storedBytes(t, s, key))
	if err != nil {
		t.Fatal(err)
	}
	var calls []findings.CallRecord
	if err := json.Unmarshal(doc.CallLog, &calls); err != nil || len(calls) != 1 || len(doc.Capture.Calls) != 1 {
		t.Fatalf("expected one fixture call: %v", err)
	}
	first, last := calls[0], calls[0]
	first.Classification, first.Output, first.OutputSHA256 = "native_failed", "", ""
	last.Sequence, last.CallID = 2, "consolidate-call-02"
	firstCapture, lastCapture := doc.Capture.Calls[0], doc.Capture.Calls[0]
	lastCapture.Call = 2
	for n, capture := range []*reviewer.CallCaptureMetadata{&firstCapture, &lastCapture} {
		start := time.Date(2026, 1, 2, 3, n, 0, 0, time.UTC)
		finish, elapsed := start.Add(2*time.Second), int64(2000)
		capture.Metadata.NativeStarted, capture.Metadata.NativeFinished, capture.Metadata.NativeElapsedMS = &start, &finish, &elapsed
	}
	firstRef, lastRef := firstCapture.Reference(rel), lastCapture.Reference(rel)
	first.ExecutionEvidence, last.ExecutionEvidence = &firstRef, &lastRef
	doc.Capture.Metadata = lastCapture.Metadata
	doc.Capture.Calls = []reviewer.CallCaptureMetadata{firstCapture, lastCapture}
	doc.CallLog, err = findings.EncodeCallLog([]findings.CallRecord{first, last})
	if err != nil {
		t.Fatal(err)
	}
	doc.Manifest.CallLog.SizeBytes, doc.Manifest.CallLog.SHA256 = artifacts.HashBytes(doc.CallLog)
	raw, err := doc.EncodeCommit(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.path(key), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	req := cloudstage.ConsolidateRequest{RunID: i.RunID, Bucket: testBucket, Repository: i.Repository, PullNumber: i.PullNumber,
		ConsolidationAttemptID: i.ConsolidationAttemptID, Providers: i.Providers}
	replaceCallback(t, s, i.RunID, taskARN(30), callDigest(t, s, "normalize", req))
}

func TestFindingsResultIndexParity(t *testing.T) {
	url, conn := database(t)
	s := fixtureStore{t.TempDir()}
	i := completeRun(t, s)
	addConsolidateRetry(t, s, i)
	// A surviving full part with no pin is visible even when a result exists.
	folder := manifests.NormalizePrefix(i.Providers[0].ReviewerKey(), i.ConsolidationAttemptID)
	partKey := runKey(i.RunID, folder+"/output/000001.gz")
	var part agentoutput.SealedPart
	spool := agentoutput.NewSpool(agentoutput.Invocation{Local: "localcapture0001"}, false, func(p agentoutput.SealedPart) { part = p })
	spool.Add(agentoutput.ScreenedRecord{Stream: "stdout", Call: 1, Data: bytes.Repeat([]byte("a"), agentoutput.SealBytes)})
	raw, _, err := agentoutput.EncodeSealedPart(part)
	if err != nil {
		t.Fatal(err)
	}
	put(t, s, partKey, raw)
	hasIssue(t, runLoad(t, url, s, false), partKey, "sealed_capture_without_verified_inventory")
	const attempts = `SELECT jsonb_agg(to_jsonb(s) - 'sources' ORDER BY step_folder)::text
		FROM mar_index.steps s WHERE kind IN ('normalize','consolidate')`
	const findings = `SELECT jsonb_agg(to_jsonb(f) - 'sources' ORDER BY step_folder, selection_id)::text FROM mar_index.findings f`
	const warnings = `SELECT jsonb_agg(to_jsonb(w) - 'sources' ORDER BY warning_ordinal)::text FROM mar_index.warnings w`
	const timing = `SELECT jsonb_agg((to_jsonb(t) - 'sources') ORDER BY timing_key)::text
		FROM mar_index.timing t WHERE scope='step' AND kind IN ('native','manifest')`
	var current [4]string
	for n, q := range []string{attempts, findings, warnings, timing} {
		if err := conn.QueryRow(t.Context(), q).Scan(&current[n]); err != nil || !json.Valid([]byte(current[n])) || current[n] == "null" {
			t.Fatalf("stored facts %q: %v", current[n], err)
		}
	}
	get(t, conn, true, `SELECT EXISTS (SELECT 1 FROM mar_index.timing WHERE kind='native' AND elapsed_ms=2000)`)
	historicalFindings(t, s, i)
	runLoad(t, url, s, true)
	for n, q := range []string{attempts, findings, warnings, timing} {
		get(t, conn, current[n], q)
	}
}
