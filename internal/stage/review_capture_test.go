package stage

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/agentoutput"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

func TestMirrorReviewCaptureScreensSplitRecords(t *testing.T) {
	for _, tc := range []struct {
		name, record, prefix                                        string
		fullTail, unsafe, missingPrefix, uploadFailure, changedTail bool
	}{
		{name: "redaction across full and final parts", record: `{"access_token":"[REDACTED]"}`, prefix: `{"access_token":"[RED`},
		{name: "redaction across two full parts", record: `{"access_token":"[REDACTED]"}`, prefix: `{"access_token":"[RED`, fullTail: true},
		{name: "missing leading part preserves later records", record: `{"access_token":"[REDACTED]"}`, prefix: `{"access_token":"[RED`, missingPrefix: true},
		{name: "failed upload counts as storage loss", record: `{"access_token":"[REDACTED]"}`, prefix: `{"access_token":"[RED`, fullTail: true, uploadFailure: true},
		{name: "screened continuation disappears before upload", record: `{"access_token":"[REDACTED]"}`, prefix: `{"access_token":"[RED`, fullTail: true, changedTail: true},
		{name: "unredacted credential across parts", record: `{"access_token":"synthetic-unsafe"}`, prefix: `{"access_to`, unsafe: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const output = "runs/abcdefghijklmnop/review/codex/codex/providerattempt1/output"
			dir, store := t.TempDir(), newMemStore()
			identity := agentoutput.Invocation{Local: "providerattempt1"}
			capture := reviewer.SealedEvidence{
				Identity: identity,
				Parts:    []agentoutput.PartInfo{},
				Metadata: reviewer.EvidenceIndex{
					Version: "execution-evidence.v1", Operation: "review", Complete: true,
					Chunks: []reviewer.EvidenceChunk{}, Unavailable: []string{},
				},
			}
			var bodies [][]byte
			spool := agentoutput.NewSpool(identity, false, func(part agentoutput.SealedPart) {
				body, info, err := agentoutput.EncodeSealedPart(part)
				if err != nil {
					t.Fatal(err)
				}
				bodies = append(bodies, body)
				capture.Parts = append(capture.Parts, info)
				writeCaptureFixture(t, dir, agentoutput.PartName(info.Sequence), body)
			})
			spool.Add(agentoutput.ScreenedRecord{Stream: "stderr", Data: bytes.Repeat([]byte{'x'}, agentoutput.SealBytes-len(tc.prefix))})
			spool.Add(agentoutput.ScreenedRecord{Stream: "diagnostic-1", Call: 2, Invocation: 1, Redacted: !tc.unsafe, Data: []byte(tc.record)})
			if tc.fullTail {
				spool.Add(agentoutput.ScreenedRecord{Stream: "stdout", Data: bytes.Repeat([]byte{'x'}, agentoutput.SealBytes-(len(tc.record)-len(tc.prefix)))})
			}
			const intact = "safe following record\n"
			if tc.missingPrefix {
				spool.Add(agentoutput.ScreenedRecord{Stream: "stdout", Data: []byte(intact)})
			}
			final, retained, lost := spool.Finish()
			body, _, err := agentoutput.EncodeSealedPart(final)
			if err != nil {
				t.Fatal(err)
			}
			capture.FinalPart, capture.RetainedBytes, capture.DiscardedBytes = body, retained, lost
			handoff, err := json.Marshal(capture)
			if err != nil {
				t.Fatal(err)
			}
			writeCaptureFixture(t, dir, reviewer.LocalCaptureFile, handoff)
			first, _, err := agentoutput.DecodeSealedPart(bodies[0])
			if err != nil || !bytes.Equal(first.Records[1].Data, []byte(tc.prefix)) {
				t.Fatalf("fixture did not split the record at the expected boundary: %v", err)
			}

			if tc.missingPrefix {
				if err := os.Remove(filepath.Join(dir, agentoutput.PartName(1))); err != nil {
					t.Fatal(err)
				}
			}

			if tc.changedTail {
				finish := mirrorLocalCapture(t.Context(), dir, identity.Local, reviewer.SealedCaptureDrainTimeout,
					func(_ context.Context, _ string, _ []byte, info agentoutput.PartInfo) error {
						if info.Sequence == 1 {
							return os.Remove(filepath.Join(dir, agentoutput.PartName(2)))
						}
						return nil
					})
				mirrored, err := finish()
				if err == nil || mirrored.Metadata.Complete || mirrored.RetainedBytes != agentoutput.SealBytes ||
					mirrored.StorageDiscardedBytes != agentoutput.SealBytes ||
					mirrored.RetainedBytes+mirrored.StorageDiscardedBytes != retained {
					t.Fatalf("screened continuation accounting: retained=%d discarded=%d, err=%v", mirrored.RetainedBytes, mirrored.StorageDiscardedBytes, err)
				}
				return
			}

			var sink artifacts.Store = store
			if tc.uploadFailure {
				sink = putFailureStore{store, agentoutput.PartName(1)}
			}
			finish := MirrorReviewCapture(t.Context(), sink, "test-bucket", output, dir, identity.Local)
			mirrored, err := finish()
			if tc.missingPrefix {
				if err == nil || mirrored.Metadata.Complete || len(store.objects) != 0 ||
					mirrored.RetainedBytes != int64(len(intact)) || mirrored.StorageDiscardedBytes != 0 {
					t.Fatalf("missing-part capture accounting: %+v, err=%v", mirrored.Metadata, err)
				}
				part, _, err := agentoutput.DecodeSealedPart(mirrored.FinalPart)
				if err != nil || len(part.Records) != 1 || string(part.Records[0].Data) != intact {
					t.Fatalf("standalone final record was lost: %v", err)
				}
				return
			}
			if tc.uploadFailure {
				if err == nil || mirrored.Metadata.Complete || len(store.objects) != 0 || mirrored.RetainedBytes != 0 ||
					mirrored.StorageDiscardedBytes != retained {
					t.Fatalf("failed upload accounting: retained=%d discarded=%d, err=%v", mirrored.RetainedBytes, mirrored.StorageDiscardedBytes, err)
				}
				return
			}
			if tc.unsafe {
				if err == nil || mirrored.Metadata.Complete || len(store.objects) != 0 || len(mirrored.FinalPart) != 0 || mirrored.RetainedBytes != 0 || mirrored.StorageDiscardedBytes != 0 {
					t.Fatalf("unsafe fragments were accepted: keys=%d complete=%t retained=%d err=%v", len(store.objects), mirrored.Metadata.Complete, mirrored.RetainedBytes, err)
				}
				return
			}
			if err != nil || !mirrored.Metadata.Complete || len(store.objects) != len(bodies) ||
				!bytes.Equal(mirrored.FinalPart, body) || mirrored.RetainedBytes != retained {
				t.Fatalf("screened capture was lost: keys=%d complete=%t retained=%d err=%v", len(store.objects), mirrored.Metadata.Complete, mirrored.RetainedBytes, err)
			}
			for n, want := range bodies {
				if got := store.objects[output+"/"+agentoutput.PartName(n+1)]; !bytes.Equal(got, want) {
					t.Errorf("part %d changed during mirroring", n+1)
				}
			}
		})
	}
}

func TestMissingLocalCaptureCommitsEmptyPartInventory(t *testing.T) {
	store := newMemStore()
	commit := contractCommit(reviewer.Codex, store)
	m := commit.Manifest
	dir := manifests.ReviewPrefix(m.Provider, m.ReviewerKey(), m.ProviderAttemptID)
	prefix, err := artifacts.RunKey(m.RunID, dir)
	if err != nil {
		t.Fatal(err)
	}
	finish := MirrorReviewCapture(t.Context(), store, commit.Bucket, prefix+"/output", t.TempDir(), m.ProviderAttemptID)
	commit.Capture, err = finish()
	if err != nil {
		t.Fatal(err)
	}
	commit.Capture.Metadata.Provider, commit.Capture.Metadata.Model, commit.Capture.Metadata.Reasoning = m.Provider, m.Model, m.Reasoning
	commit.RunErr = Classified(m.Provider, reviewer.LaunchFailed, "launch", "test container did not start")
	if result := CommitProvider(t.Context(), commit); !ManifestCommitted(result) {
		t.Fatal(result.Err)
	}
	raw := store.objects[prefix+"/"+manifests.ReviewResultFile]
	result, err := manifests.DecodeReviewResult(raw)
	if err != nil || result.Manifest.Outcome != "failed" || result.Capture == nil || result.Capture.Metadata.Gap != "local capture handoff is missing" {
		t.Fatalf("missing capture did not yield a failed result with a gap: %v", err)
	}
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	var wire struct {
		Capture struct {
			Parts json.RawMessage
		}
	}
	if err := json.NewDecoder(zr).Decode(&wire); err != nil {
		t.Fatal(err)
	}
	if string(wire.Capture.Parts) != "[]" {
		t.Fatalf("serialized part inventory = %s, want []", wire.Capture.Parts)
	}
}

func writeCaptureFixture(t *testing.T, dir, name string, body []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), body, 0o600); err != nil {
		t.Fatal(err)
	}
}

type pacedMirrorStore struct {
	*memStore
}

func (s pacedMirrorStore) PutImmutable(ctx context.Context, bucket, key string, src io.Reader, size int64, sum, content string) error {
	if strings.Contains(key, "/output/") {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(60 * time.Millisecond):
		}
	}
	return s.memStore.PutImmutable(ctx, bucket, key, src, size, sum, content)
}

func TestMirrorReviewCaptureGivesHeldPartsFreshDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		id := agentoutput.Invocation{Local: "providerattempt1"}
		capture := reviewer.SealedEvidence{Identity: id, Metadata: reviewer.EvidenceIndex{
			Version: "execution-evidence.v1", Complete: true, Chunks: []reviewer.EvidenceChunk{}, Unavailable: []string{},
		}}
		spool := agentoutput.NewSpool(id, false, func(part agentoutput.SealedPart) {
			body, info, err := agentoutput.EncodeSealedPart(part)
			if err != nil {
				t.Fatal(err)
			}
			writeCaptureFixture(t, dir, agentoutput.PartName(info.Sequence), body)
			capture.Parts = append(capture.Parts, info)
		})
		block := bytes.Repeat([]byte{'x'}, agentoutput.SealBytes)
		spool.Add(agentoutput.ScreenedRecord{Stream: "stdout", Data: block})
		spool.Add(agentoutput.ScreenedRecord{Stream: "stderr", Data: block[:len(block)-1]})
		spool.Add(agentoutput.ScreenedRecord{Stream: "stdout", Data: []byte("tail")})
		final, kept, _ := spool.Finish()
		var err error
		capture.FinalPart, _, err = agentoutput.EncodeSealedPart(final)
		if err != nil {
			t.Fatal(err)
		}
		capture.RetainedBytes = kept
		blob, err := json.Marshal(capture)
		if err != nil {
			t.Fatal(err)
		}
		writeCaptureFixture(t, dir, reviewer.LocalCaptureFile, blob)

		store := pacedMirrorStore{newMemStore()}
		done := mirrorReviewCapture(t.Context(), store, "test-bucket", "test/output", dir, id.Local, 90*time.Millisecond)
		mirrored, err := done()
		if err != nil || !mirrored.Metadata.Complete || len(store.objects) != 2 || mirrored.RetainedBytes != kept {
			t.Fatalf("held part lost its upload budget: keys=%d retained=%d err=%v", len(store.objects), mirrored.RetainedBytes, err)
		}
	})
}

func TestMirrorPartPutTimeoutUsesSharedCap(t *testing.T) {
	if got := mirrorPutTimeout(128 << 20); got != reviewer.CapturePartPutMax {
		t.Fatalf("max mirror PUT timeout=%v, want %v", got, reviewer.CapturePartPutMax)
	}
}

func TestMirrorFindingsCallResealsVerifiedLocalContinuations(t *testing.T) {
	store := newMemStore()
	identity := agentoutput.Invocation{Local: "localcapture0001"}
	const prefix = "runs/abcdefghijklmnop/consolidate/normalization001/output"
	capture := &reviewer.StepCapture{Identity: identity, Path: "consolidate/normalization001/result.json.gz"}
	cfg := reviewer.EvidenceConfig{Store: store, Bucket: testBucket, Prefix: prefix, Provider: "codex", Model: "fixture", Reasoning: "low", Operation: "group"}
	metadata := reviewer.EvidenceIndex{Version: "execution-evidence.v1", Operation: cfg.Operation, Provider: cfg.Provider,
		Model: cfg.Model, Reasoning: cfg.Reasoning, Complete: true, Chunks: []reviewer.EvidenceChunk{}, Unavailable: []string{}}
	writeCall := func(inputs ...[]byte) string {
		t.Helper()
		dir := t.TempDir()
		result := reviewer.SealedEvidence{Identity: identity, Metadata: metadata, Parts: []agentoutput.PartInfo{}}
		spool := agentoutput.NewSpool(identity, false, func(p agentoutput.SealedPart) {
			body, info, err := agentoutput.EncodeSealedPart(p)
			if err != nil {
				t.Fatal(err)
			}
			result.Parts = append(result.Parts, info)
			writeCaptureFixture(t, dir, agentoutput.PartName(info.Sequence), body)
		})
		for _, body := range inputs {
			spool.Add(agentoutput.ScreenedRecord{Stream: "stdout", Invocation: 1, Data: body})
		}
		p, retained, discarded := spool.Finish()
		body, _, err := agentoutput.EncodeSealedPart(p)
		if err != nil {
			t.Fatal(err)
		}
		result.FinalPart, result.RetainedBytes, result.DiscardedBytes = body, retained, discarded
		raw, err := json.Marshal(result)
		if err != nil {
			t.Fatal(err)
		}
		writeCaptureFixture(t, dir, reviewer.LocalCaptureFile, raw)
		return dir
	}
	prior := bytes.Repeat([]byte{'a'}, 32)
	filler := bytes.Repeat([]byte{'b'}, agentoutput.SealBytes-16)
	split := []byte("a screened record that crosses the local part boundary")
	for i, dir := range []string{writeCall(prior), writeCall(filler, split)} {
		ref, err := MirrorFindingsCall(t.Context(), capture, cfg, dir, i+1)()
		if err != nil || !ref.Complete {
			t.Fatalf("call %d capture=%+v, err=%v", i+1, ref, err)
		}
	}
	result := capture.Finish(nil)
	if err := result.Validate(); err != nil || !result.Metadata.Complete || len(result.Parts) != 1 {
		t.Fatalf("capture did not seal the verified records: retained=%d parts=%d gap=%q error=%v", result.RetainedBytes, len(result.Parts), result.Metadata.Gap, err)
	}
	full, _, err := agentoutput.DecodeSealedPart(store.objects[prefix+"/"+agentoutput.PartName(1)])
	if err != nil {
		t.Fatal(err)
	}
	final, _, err := agentoutput.DecodeSealedPart(result.FinalPart)
	if err != nil {
		t.Fatal(err)
	}
	if len(full.Records) != 2 || full.Records[0].Call != 1 || !bytes.Equal(full.Records[0].Data, prior) ||
		len(final.Records) != 2 || final.Records[1].Call != 2 || final.Records[1].Continued || final.Records[1].Continues ||
		!bytes.Equal(final.Records[1].Data, split) {
		t.Fatal("re-sealing changed the calls or the record split on the private boundary")
	}

	// A verified logical record can span multiple seals. The shared spool
	// should split it at its own boundaries and preserve all of its bytes.
	large := bytes.Repeat([]byte{'c'}, 2*agentoutput.SealBytes+19)
	capture = &reviewer.StepCapture{Identity: identity, Path: capture.Path}
	store = newMemStore()
	cfg.Store = store
	ref, err := MirrorFindingsCall(t.Context(), capture, cfg, writeCall(prior, large), 1)()
	result = capture.Finish(nil)
	if err != nil || !ref.Complete || result.Validate() != nil || !result.Metadata.Complete ||
		result.RetainedBytes != int64(len(prior)+len(large)) || len(result.Parts) != 2 {
		t.Fatalf("large record was not retained: retained=%d parts=%d gap=%q err=%v", result.RetainedBytes, len(result.Parts), result.Metadata.Gap, err)
	}
	var reassembled []byte
	for _, body := range [][]byte{store.objects[prefix+"/"+agentoutput.PartName(1)], store.objects[prefix+"/"+agentoutput.PartName(2)], result.FinalPart} {
		part, _, err := agentoutput.DecodeSealedPart(body)
		if err != nil {
			t.Fatal(err)
		}
		for _, record := range part.Records {
			reassembled = append(reassembled, record.Data...)
		}
	}
	if !bytes.Equal(reassembled, append(prior, large...)) {
		t.Fatal("re-sealing changed the bytes of a record spanning three parts")
	}
}

func TestMirrorFindingsCallCountsUnfinishedVerifiedPrefix(t *testing.T) {
	dir := t.TempDir()
	identity := agentoutput.Invocation{Local: "localcapture0001"}
	capture := &reviewer.StepCapture{Identity: identity, Path: "consolidate/normalization001/result.json.gz"}
	cfg := reviewer.EvidenceConfig{Store: newMemStore(), Provider: "codex", Model: "fixture", Reasoning: "low", Operation: "group"}
	// Part two verifies the split in part one but ends with another split.
	// With no terminal handoff, only part one reaches the shared capture.
	spool := agentoutput.NewSpool(identity, false, func(part agentoutput.SealedPart) {
		body, info, err := agentoutput.EncodeSealedPart(part)
		if err != nil {
			t.Fatal(err)
		}
		writeCaptureFixture(t, dir, agentoutput.PartName(info.Sequence), body)
	})
	const prefixBytes = 4
	filler := bytes.Repeat([]byte{'x'}, agentoutput.SealBytes-prefixBytes)
	for _, data := range [][]byte{filler, []byte("split record"), bytes.Repeat([]byte{'y'}, agentoutput.SealBytes)} {
		spool.Add(agentoutput.ScreenedRecord{Stream: "stdout", Invocation: 1, Data: data})
	}
	ref, err := MirrorFindingsCall(t.Context(), capture, cfg, dir, 1)()
	result := capture.Finish(nil)
	if ref.Complete || result.Metadata.Complete || result.StorageDiscardedBytes != prefixBytes || result.RetainedBytes != int64(len(filler)) {
		t.Fatalf("unfinished prefix accounting: ref=%+v, discarded=%d, retained=%d, err=%v", ref, result.StorageDiscardedBytes, result.RetainedBytes, err)
	}
	if err := result.Validate(); err != nil {
		t.Fatal(err)
	}
}

// Run the offline consumer on the native capture writer's actual stream names.
func TestSealedReviewResultStreamsInOfflineDiagnostics(t *testing.T) {
	store := newMemStore()
	id := seedRun(t, store, nativeFixture{provider: reviewer.Codex})[0]
	path := manifests.ReviewResultPath(id.Provider, id.Provider, id.AttemptID)
	key := store.key(path)
	review, err := manifests.DecodeReviewResult(store.objects[key])
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	var capture reviewer.SealedEvidence
	cfg := reviewer.Config{Evidence: &reviewer.EvidenceConfig{
		Directory: dir, Prefix: "output", Provider: id.Provider, Operation: "review",
		Model: review.Manifest.Model, Reasoning: review.Manifest.Reasoning,
		Sealed: &reviewer.SealedCaptureConfig{
			Identity: agentoutput.Invocation{Local: id.AttemptID}, Result: &capture,
		},
	}}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	sequence := cfg.NewProcessSequence(ctx)
	result, err := sequence.Run(ctx, reviewer.ProcessSpec{
		Path: "/bin/sh", Args: []string{"-c", "printf 'fixture stdout\\n'; printf 'fixture stderr\\n' >&2; exit 1"},
		Dir: dir, Limit: 4096,
	})
	sequence.Record(result, "", err)
	if err := sequence.Finish(err); reviewer.Classify(err) != reviewer.NativeFailed {
		t.Fatalf("expected the fixture process to fail: %v", err)
	}
	review.Capture = &capture
	store.objects[key], err = manifests.EncodeReviewResult(review)
	if err != nil {
		t.Fatal(err)
	}
	download := t.TempDir()
	for name, body := range store.objects {
		file := filepath.Join(download, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, body, 0600); err != nil {
			t.Fatal(err)
		}
	}
	script := filepath.Join("..", "..", "scripts", "review-diagnostics.mjs")
	run := filepath.Join(download, "runs", testRun)
	output, err := exec.CommandContext(ctx, "node", script, run).CombinedOutput()
	if err != nil {
		t.Fatalf("offline diagnostics rejected the sealed result: %v\n%s", err, output)
	}
	var report struct {
		Captures []struct {
			Path, Integrity string
			Complete        bool
			Uploads         []struct {
				Stream     string
				Invocation int
			}
			Process struct{ Samples int } `json:"process_diagnostics"`
		}
	}
	if err := json.Unmarshal(output, &report); err != nil {
		t.Fatal(err)
	}
	if len(report.Captures) != 1 {
		t.Fatalf("offline diagnostics did not report one capture: %s", output)
	}
	evidence := report.Captures[0]
	if evidence.Path != path || !evidence.Complete || evidence.Integrity != "verified" || evidence.Process.Samples == 0 {
		t.Fatalf("offline diagnostics did not verify the capture: %s", output)
	}
	var streams []string
	for _, upload := range evidence.Uploads {
		if upload.Invocation != 1 {
			t.Fatalf("stream %q has unexpected invocation %d", upload.Stream, upload.Invocation)
		}
		streams = append(streams, upload.Stream)
	}
	slices.Sort(streams)
	if got := slices.Compact(streams); !slices.Equal(got, []string{"invocation", "process", "stderr", "stdout"}) {
		t.Fatalf("offline stream names: %v", got)
	}
}
