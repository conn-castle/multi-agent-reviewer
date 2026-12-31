package reviewer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
)

func TestPrimaryCauseSurvivesSecondaryCaptureFailure(t *testing.T) {
	for _, primary := range []error{context.Canceled, context.DeadlineExceeded, classified(Codex, "review", UsageLimit, "limit")} {
		joined := WithSecondary(primary, classified(Codex, "evidence", InvalidOutput, "capture incomplete"))
		if Classify(joined) != Classify(primary) || !errors.Is(joined, primary) || !strings.Contains(joined.Error(), "capture incomplete") {
			t.Fatalf("masked primary/secondary: %v", joined)
		}
	}
	primary := classified(Codex, "review", NativeFailed, "native failure")
	if Classify(WithSecondary(primary, context.DeadlineExceeded)) != NativeFailed {
		t.Fatal("diagnostic timeout replaced native cause")
	}
}

// A declared secondary stays reachable on the joined error but never describes
// the primary, however the join is later wrapped or combined.
func TestPrimaryFailureHidesOnlyDeclaredSecondaries(t *testing.T) {
	primary := classified(Codex, "review", NativeFailed, "native failure")
	joined := WithSecondary(primary, context.DeadlineExceeded)
	if joined.Error() != errors.Join(primary, context.DeadlineExceeded).Error() || !errors.Is(joined, context.DeadlineExceeded) {
		t.Fatalf("secondary join changed its public text or reachability: %v", joined)
	}
	extra := errors.New("independent cause")
	for name, err := range map[string]error{
		"direct":           joined,
		"wrapped":          fmt.Errorf("stage ended: %w", joined),
		"inside cause":     &Error{Classification: NativeFailed, Phase: "review", Cause: joined},
		"in ordinary join": errors.Join(extra, joined, errors.New("other")),
		"nested":           WithSecondary(joined, context.Canceled),
	} {
		t.Run(name, func(t *testing.T) {
			view := PrimaryFailure(err)
			var typed *Error
			if errors.Is(view, context.DeadlineExceeded) || errors.Is(view, context.Canceled) || !errors.As(view, &typed) || Classify(view) != NativeFailed {
				t.Fatalf("primary view = %v (%T)", view, view)
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatal("original error lost its secondary")
			}
			if name == "in ordinary join" && !errors.Is(view, extra) {
				t.Fatal("ordinary joined cause was dropped from the primary")
			}
		})
	}
	plain := errors.Join(primary, context.DeadlineExceeded)
	if PrimaryFailure(plain) != plain || PrimaryFailure(nil) != nil {
		t.Fatal("errors without declared secondaries must be returned unchanged")
	}
}

type blockedEvidenceStore struct {
	artifacts.Store
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (s *blockedEvidenceStore) PutImmutable(ctx context.Context, _ string, _ string, _ io.Reader, _ int64, _ string, _ string) error {
	s.once.Do(func() { close(s.started) })
	select {
	case <-s.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestEvidenceStorageDoesNotHoldNativePipeMutex(t *testing.T) {
	store := &blockedEvidenceStore{started: make(chan struct{}), release: make(chan struct{})}
	c := startEvidence(context.Background(), &EvidenceConfig{Store: store, Bucket: "test", Prefix: "output", Sealed: &SealedCaptureConfig{Identity: testCaptureIdentity()}})
	w := c.stream("stdout")
	w.Write(fullEvidencePart())
	select {
	case <-store.started:
	case <-time.After(time.Second):
		t.Fatal("uploader did not start")
	}
	written := make(chan struct{})
	go func() { w.Write([]byte("safe next record\n")); close(written) }()
	select {
	case <-written:
	case <-time.After(time.Second):
		close(store.release)
		t.Fatal("S3 write blocked native pipe")
	}
	close(store.release)
	if err := c.finish(ProcessResult{}, nil); err != nil {
		t.Fatal(err)
	}
}

func TestStreamGapDoesNotOverwriteWhenCapReached(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(logctx.New(&logs, "extract"))
	t.Cleanup(func() { slog.SetDefault(previous) })
	dir := t.TempDir()
	c := startEvidence(context.Background(), &EvidenceConfig{Directory: dir, Prefix: "output", Provider: Codex, Operation: "extract",
		RunID: "abcdefghijklmnop", ReviewerID: "backend", AttemptID: "codexattempt0001", ConsolidationAttemptID: "aggregatenorm000"})
	c.mu.Lock()
	for i := 0; i < 63; i++ {
		c.gap("earlier gap " + strings.Repeat("x", i+1))
	}
	stderr := c.stream("stderr").(*evidenceStream)
	stderr.offset = 99
	c.streamGap("last retained gap", stderr)
	stdout := c.stream("stdout").(*evidenceStream)
	stdout.offset = 123
	c.streamGap("later overflow", stdout)
	c.mu.Unlock()
	if err := c.finish(ProcessResult{}, nil); err == nil {
		t.Fatal("expected retained gap failure")
	}
	var gaps []map[string]any
	for _, record := range logctxtest.Lines(t, logs.Bytes()) {
		switch record["msg"] {
		case "execution_evidence_gap_limit":
			t.Fatalf("duplicated cap record: %v", record)
		case "execution_evidence_gap":
			gaps = append(gaps, record)
		}
	}
	if len(gaps) != 64 {
		t.Fatalf("logged %d gaps, want 64", len(gaps))
	}
	for i, record := range gaps[:63] {
		if record["level"] != "ERROR" || record["reason"] != "earlier gap "+strings.Repeat("x", i+1) ||
			record["gap_count"] != nil || record["limit_reached"] != nil {
			t.Fatalf("gap %d: %v", i, record)
		}
	}
	last := gaps[63]
	for key, want := range map[string]any{"level": "ERROR", "operation": "extract", "provider": "codex", "prefix": "output",
		"run_id": "abcdefghijklmnop", "reviewer_id": "backend", "provider_attempt_id": "codexattempt0001",
		"normalization_attempt_id": "aggregatenorm000", "gap_count": float64(64), "limit_reached": true,
		"reason": "last retained gap", "stream": "stderr", "invocation": float64(stderr.invocation), "offset_bytes": float64(99)} {
		if last[key] != want {
			t.Fatalf("%s=%v want %v in %v", key, last[key], want, last)
		}
	}
	got := c.index.Gaps[63]
	if got.Reason != "last retained gap" || got.Stream != "stderr" || got.Offset != 99 || len(c.index.Gaps) != 64 {
		t.Fatalf("overwrote capped gap: %+v n=%d", got, len(c.index.Gaps))
	}
}

func TestContinuationGapKeepsInvocationLocalOffset(t *testing.T) {
	dir := t.TempDir()
	c := startEvidence(context.Background(), &EvidenceConfig{Directory: dir, Prefix: "output"})
	c.invocation = 1
	overflow := strings.Repeat("x", 4<<20+1) + "\n"
	if _, err := c.stream("stdout").Write([]byte(overflow)); err != nil {
		t.Fatal(err)
	}
	c.invocation = 2
	if _, err := c.stream("stdout").Write([]byte(strings.Repeat("y", 4<<20+1) + "\n")); err != nil {
		t.Fatal(err)
	}
	if err := c.finish(ProcessResult{}, nil); err == nil {
		t.Fatal("expected gap failure")
	}
	if len(c.index.Gaps) != 2 {
		t.Fatalf("continuation gap dropped: %+v", c.index.Gaps)
	}
	first, second := c.index.Gaps[0], c.index.Gaps[1]
	if first.Reason != second.Reason || first.Stream != "stdout" || second.Stream != "stdout" {
		t.Fatalf("unexpected gap identity: %+v", c.index.Gaps)
	}
	if first.Invocation != 1 || second.Invocation != 2 {
		t.Fatalf("gap invocations: %+v", c.index.Gaps)
	}
	if first.Offset == 0 || second.Offset == 0 {
		t.Fatalf("missing stream-local offsets: %+v", c.index.Gaps)
	}
}

func TestGapDeduplicatesIdenticalMessages(t *testing.T) {
	dir := t.TempDir()
	c := startEvidence(context.Background(), &EvidenceConfig{Directory: dir, Prefix: "output"})
	c.mu.Lock()
	for i := 0; i < 8; i++ {
		c.gap("native diagnostic file could not be read safely")
	}
	stdout := c.stream("stdout").(*evidenceStream)
	stdout.offset = 10
	c.streamGap("native record exceeds safe redaction buffer", stdout)
	stdout.offset = 99
	c.streamGap("native record exceeds safe redaction buffer", stdout)
	c.gap("distinct later gap")
	c.mu.Unlock()
	if err := c.finish(ProcessResult{}, nil); err == nil {
		t.Fatal("expected gap failure")
	}
	if len(c.index.Gaps) != 3 || c.index.Gaps[0].Reason != "native diagnostic file could not be read safely" || c.index.Gaps[1].Offset != 10 || c.index.Gaps[2].Reason != "distinct later gap" {
		t.Fatalf("gaps=%+v", c.index.Gaps)
	}
}

func TestLocalEvidenceQueueExhaustionIsBoundedAndExplicit(t *testing.T) {
	c := startEvidence(context.Background(), &EvidenceConfig{Directory: t.TempDir(), Prefix: "output"})
	c.mu.Lock()
	for i := 0; i < 66; i++ {
		c.put("stdout", []byte(strings.Repeat("x", 1<<20)), false)
	}
	c.mu.Unlock()
	err := c.finish(ProcessResult{}, nil)
	if err == nil || c.index.Complete || !strings.Contains(c.index.Gap, "staging exhausted") {
		t.Fatalf("overflow falsely successful: %v", err)
	}
}

func TestLocalEvidenceAcceptsDebugLogBurst(t *testing.T) {
	setupStart := time.Now()
	c := startEvidence(context.Background(), &EvidenceConfig{Directory: t.TempDir(), Prefix: "output"})
	setupEnd := time.Now()
	w := c.stream("diagnostic-1")
	for i := 0; i < 40; i++ {
		w.Write([]byte(strings.Repeat("x", 64<<10) + "\n"))
	}
	writeEnd := time.Now()
	if err := c.finish(ProcessResult{}, nil); err != nil {
		t.Fatal(err)
	}
	finishEnd := time.Now()
	if len(c.index.Chunks) != 40 {
		t.Fatalf("lost burst chunks: %d", len(c.index.Chunks))
	}
	t.Logf("setup_ms=%d write_ms=%d finish_ms=%d assert_ms=%d", setupEnd.Sub(setupStart).Milliseconds(), writeEnd.Sub(setupEnd).Milliseconds(), finishEnd.Sub(writeEnd).Milliseconds(), time.Since(finishEnd).Milliseconds())
}

func TestCancelledUploadDrainStillReturnsTerminalCapture(t *testing.T) {
	var sealed SealedEvidence
	c := startEvidence(t.Context(), &EvidenceConfig{Store: testSealedStore{}, Prefix: "output", Sealed: &SealedCaptureConfig{Identity: testCaptureIdentity(), Result: &sealed}})
	c.uploadCancel() // Same cancellation boundary as the drain timer.
	c.stream("stdout").Write(fullEvidencePart())
	if err := c.finish(ProcessResult{}, nil); Classify(err) != ArtifactTransfer {
		t.Fatalf("cancelled part did not mark storage failure: %v", err)
	}
	if sealed.Metadata.Complete || sealed.Metadata.Gap != "capture drain deadline exceeded" || sealed.Validate() != nil {
		t.Fatalf("missing incomplete terminal capture: %+v", sealed.Metadata)
	}
}

func evidenceText(t *testing.T, dir string, index EvidenceIndex) string {
	t.Helper()
	var output strings.Builder
	for _, chunk := range index.Chunks {
		body, err := os.ReadFile(filepath.Join(dir, filepath.Base(chunk.Key)))
		if err != nil {
			t.Fatal(err)
		}
		output.Write(body)
	}
	return output.String()
}

func TestJSONPEMScreening(t *testing.T) {
	const (
		begin        = "-----BEGIN PRIVATE KEY-----"
		end          = "-----END PRIVATE KEY-----"
		safe         = "safe next event"
		encrypted    = "-----BEGIN ENCRYPTED PRIVATE KEY-----\n"
		encryptedEnd = "-----END ENCRYPTED PRIVATE KEY-----"
	)
	type event map[string]string
	texts := func(values ...string) []event {
		var events []event
		for _, v := range values {
			events = append(events, event{"text": v})
		}
		return events
	}
	for _, tc := range []struct {
		name       string
		events     []event
		bytewise   bool
		keep, hide string
	}{
		{"different paths", []event{{"a": begin + "\n"}, {"b": "the"}, {"c": splitKeyPayload}, {"d": end}, {"e": safe}}, false, `"the"`, ""},
		{"byte writes", texts(begin+"\n", "", "\n", splitKeyPayload+"\n", end, safe), true, "", ""},
		{"encrypted", texts(encrypted + splitKeyPayload + "\n" + encryptedEnd), false, "[REDACTED PRIVATE KEY]", ""},
		{"split encrypted", texts(encrypted, splitKeyPayload+"\n", encryptedEnd, safe), false, "", "BEGIN ENCRYPTED"},
		{"ordinary words", texts(begin+"\n", "the", safe), false, `"the"`, "BEGIN PRIVATE KEY"},
		{"short deltas", texts(begin+"\nAB", "CDEF", splitKeyPayload, end, safe), false, "", "CDEF"},
		{"unterminated after prose", texts("note "+begin, splitKeyPayload, safe), false, "", ""},
		{"after prose", texts("note: "+begin+"\n"+splitKeyPayload+"\n"+end, safe), false, "", ""},
		{"source literal", []event{{"text": "source literal " + begin}, {"type": "result", "text": safe}}, false, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			var ref EvidenceReference
			c := startEvidence(context.Background(), &EvidenceConfig{Directory: dir, Prefix: "output", Provider: Codex, Result: &ref})
			w := c.stream("stdout")
			for _, event := range tc.events {
				body, _ := json.Marshal(event)
				line := append(body, '\n')
				if tc.bytewise {
					for _, b := range line {
						w.Write([]byte{b})
					}
				} else {
					w.Write(line)
				}
			}
			if err := c.finish(ProcessResult{}, nil); err != nil || !ref.Complete {
				t.Fatalf("capture incomplete: %+v, %v", ref, err)
			}
			got := evidenceText(t, dir, c.index)
			if strings.Contains(got, strings.TrimSuffix(splitKeyPayload, "==")) || tc.hide != "" && strings.Contains(got, tc.hide) {
				t.Fatalf("private key leaked: %s", got)
			}
			if !strings.Contains(got, tc.keep) || len(tc.events) > 1 && !strings.Contains(got, safe) {
				t.Fatalf("missing expected text: %s", got)
			}
		})
	}
}

func TestSafeDiagnosticIsIdempotentAcrossJSONLRecords(t *testing.T) {
	for _, raw := range []string{`{"access_token":"fake-token","nested":{"refresh_token":"another-token"}}`, `{"access_token":"[REDACTED]","message":"safe"}`} {
		safe, _ := redactEvidence([]byte(raw), nil)
		if !SafeDiagnostic(safe) || !SafeDiagnostic(append(append([]byte{}, safe...), safe...)) {
			t.Fatalf("rejected sanitized record: %s", safe)
		}
	}
	if SafeDiagnostic([]byte("{\"access_token\":\"[REDACTED]\"}\n{\"refresh_token\":\"not-redacted\"}\n")) {
		t.Fatal("unsafe neighboring record accepted")
	}
}

func TestJSONCredentialKeysRedactNonStringValues(t *testing.T) {
	for _, raw := range []string{`{"client_secret":{"value":"super-secret"}}`, `{"access_token":1234567890}`} {
		if SafeDiagnostic([]byte(raw)) {
			t.Fatalf("accepted unsafe credential shape: %s", raw)
		}
		safe, changed := redactEvidence([]byte(raw), nil)
		if !changed || strings.Contains(string(safe), "super-secret") || strings.Contains(string(safe), "1234567890") {
			t.Fatalf("retained credential: %s", safe)
		}
		if !SafeDiagnostic(safe) {
			t.Fatalf("rejected sanitized record: %s", safe)
		}
	}
}

// Many keys can redact to one name. The record must stay small and keep every
// entry, including one that already uses a numbered name.
func TestJSONCredentialKeysStayDistinctAndBounded(t *testing.T) {
	object := map[string]any{"[REDACTED]#2": "kept"}
	for i := range 10000 {
		object[fmt.Sprintf("Bearer item%d", i)] = i
	}
	raw, _ := json.Marshal(object)
	safe, _ := redactEvidence(raw, nil)
	var got map[string]any
	if err := json.Unmarshal(safe, &got); err != nil || len(got) != len(object) || got["[REDACTED]#2"] != "kept" || len(safe) > 2*len(raw) || bytes.Contains(safe, []byte("item")) {
		t.Fatalf("entries=%d want %d, bytes=%d from %d, err=%v", len(got), len(object), len(safe), len(raw), err)
	}
	// A registered value can match a sensitive field's name or the mask itself.
	safe, _ = redactEvidence([]byte(`{"access_token":"opaque","REDACTED":1}`), []string{"access_token", "REDACTED"})
	if bytes.Contains(safe, []byte("opaque")) {
		t.Fatalf("renamed field kept its credential: %s", safe)
	}
}

func TestLateEvidenceDuringFinishDrainDoesNotFailCapture(t *testing.T) {
	store := &blockedEvidenceStore{started: make(chan struct{}), release: make(chan struct{})}
	var sealed SealedEvidence
	c := startEvidence(context.Background(), &EvidenceConfig{Store: store, Bucket: "test", Prefix: "output", Sealed: &SealedCaptureConfig{Identity: testCaptureIdentity(), Result: &sealed}})
	w := c.stream("stdout")
	if _, err := w.Write(fullEvidencePart()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-store.started:
	case <-time.After(time.Second):
		t.Fatal("uploader did not start")
	}
	done := make(chan error, 1)
	go func() { done <- c.finish(ProcessResult{}, nil) }()
	closed := false
	for i := 0; i < 50; i++ {
		c.mu.Lock()
		closed = c.closed
		c.mu.Unlock()
		if closed {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !closed {
		close(store.release)
		t.Fatal("finish did not close capture")
	}
	if _, err := w.Write([]byte("late during drain\n")); err != nil {
		close(store.release)
		t.Fatal(err)
	}
	close(store.release)
	if err := <-done; err != nil || !sealed.Metadata.Complete {
		t.Fatalf("late drain write failed capture: %v complete=%v", err, sealed.Metadata.Complete)
	}
}

func TestLateEvidenceWriteAfterFinishDoesNotPanic(t *testing.T) {
	dir := t.TempDir()
	c := startEvidence(context.Background(), &EvidenceConfig{Directory: dir, Prefix: "output"})
	w := c.stream("stdout")
	if _, err := w.Write([]byte("first\n")); err != nil {
		t.Fatal(err)
	}
	if err := c.finish(ProcessResult{}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("late after close\n")); err != nil {
		t.Fatal(err)
	}
}
