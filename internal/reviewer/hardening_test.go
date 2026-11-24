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
	c := startEvidence(context.Background(), &EvidenceConfig{Store: store, Bucket: "test", Prefix: "native"})
	w := c.stream("stdout")
	w.Write([]byte(strings.Repeat("x", 64<<10) + "\n"))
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
	c := startEvidence(context.Background(), &EvidenceConfig{Directory: dir, Prefix: "native", Provider: Codex, Operation: "extract",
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
	for key, want := range map[string]any{"level": "ERROR", "operation": "extract", "provider": "codex", "prefix": "native",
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
	c := startEvidence(context.Background(), &EvidenceConfig{Directory: dir, Prefix: "native"})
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
	c := startEvidence(context.Background(), &EvidenceConfig{Directory: dir, Prefix: "native"})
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

func TestEvidenceQueueExhaustionIsBoundedAndExplicit(t *testing.T) {
	store := &blockedEvidenceStore{started: make(chan struct{}), release: make(chan struct{})}
	c := startEvidence(context.Background(), &EvidenceConfig{Store: store, Bucket: "test", Prefix: "native"})
	c.mu.Lock()
	for i := 0; i < 66; i++ {
		c.put("stdout", []byte(strings.Repeat("x", 1<<20)), false)
	}
	c.mu.Unlock()
	close(store.release)
	err := c.finish(ProcessResult{}, nil)
	if err == nil || c.index.Complete || !strings.Contains(c.index.Gap, "staging exhausted") {
		t.Fatalf("overflow falsely successful: %v", err)
	}
}

type healthySlowStore struct{ artifacts.Store }

func (healthySlowStore) PutImmutable(ctx context.Context, _, _ string, _ io.Reader, _ int64, _, _ string) error {
	select {
	case <-time.After(2 * time.Millisecond):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestHealthyStoreAcceptsDebugLogBurst(t *testing.T) {
	setupStart := time.Now()
	c := startEvidence(context.Background(), &EvidenceConfig{Store: healthySlowStore{}, Bucket: "test", Prefix: "native"})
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

func TestCancelledUploadDrainStillWritesTerminalIndex(t *testing.T) {
	c := startEvidence(context.Background(), &EvidenceConfig{Store: healthySlowStore{}, Bucket: "test", Prefix: "native"})
	c.uploadCancel() // Same cancellation boundary as the drain timer.
	c.stream("stdout").Write([]byte("safe output\n"))
	var ref EvidenceReference
	c.cfg.Result = &ref
	if err := c.finish(ProcessResult{}, nil); err == nil {
		t.Fatal("cancelled chunks must fail capture")
	}
	if ref.SHA256 == "" || ref.Complete {
		t.Fatalf("missing incomplete index identity: %+v", ref)
	}
}

func TestPrivateKeySplitAcrossJSONPathsIsWithheld(t *testing.T) {
	dir := t.TempDir()
	c := startEvidence(context.Background(), &EvidenceConfig{Directory: dir, Prefix: "native"})
	w := c.stream("stdout")
	for _, event := range []map[string]string{
		{"a": "-----BEGIN PRIVATE KEY-----\n"},
		{"b": "the"},
		{"c": "QUJDREVGR0hJSktMTU5PUA=="},
		{"d": "-----END PRIVATE KEY-----"},
		{"e": "safe next event"},
	} {
		body, _ := json.Marshal(event)
		w.Write(append(body, '\n'))
	}
	if err := c.finish(ProcessResult{}, nil); err != nil {
		t.Fatal(err)
	}
	var output strings.Builder
	for _, chunk := range c.index.Chunks {
		body, err := os.ReadFile(filepath.Join(dir, filepath.Base(chunk.Key)))
		if err != nil {
			t.Fatal(err)
		}
		output.Write(body)
	}
	if strings.Contains(output.String(), "QUJDREVGR0hJSktMTU5PUA") || !strings.Contains(output.String(), `"the"`) || !strings.Contains(output.String(), "safe next event") {
		t.Fatalf("split-path secret leaked or unrelated event lost: %s", output.String())
	}
}

func TestPrivateKeySplitAcrossJSONEventsIsWithheld(t *testing.T) {
	dir := t.TempDir()
	c := startEvidence(context.Background(), &EvidenceConfig{Directory: dir, Prefix: "native"})
	w := c.stream("stdout")
	for _, value := range []string{"-----BEGIN PRIVATE KEY-----\n", "", "\n", "QUJDREVGR0hJSktMTU5PUA==\n", "-----END PRIVATE KEY-----", "safe next event"} {
		body, _ := json.Marshal(map[string]string{"text": value})
		for _, b := range append(body, '\n') {
			w.Write([]byte{b})
		}
	}
	if err := c.finish(ProcessResult{}, nil); err != nil {
		t.Fatal(err)
	}
	var output strings.Builder
	for _, chunk := range c.index.Chunks {
		body, err := os.ReadFile(filepath.Join(dir, filepath.Base(chunk.Key)))
		if err != nil {
			t.Fatal(err)
		}
		output.Write(body)
	}
	if strings.Contains(output.String(), "QUJDREVGR0hJSktMTU5PUA") || !strings.Contains(output.String(), "safe next event") {
		t.Fatal("split secret leaked or unrelated event lost")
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

func TestEncryptedPrivateKeyJSONIsWithheld(t *testing.T) {
	dir := t.TempDir()
	c := startEvidence(context.Background(), &EvidenceConfig{Directory: dir, Prefix: "native"})
	w := c.stream("stdout")
	complete, _ := json.Marshal(map[string]string{"text": "-----BEGIN ENCRYPTED PRIVATE KEY-----\nQUJDREVGR0hJSktMTU5PUA==\n-----END ENCRYPTED PRIVATE KEY-----"})
	w.Write(append(complete, '\n'))
	if err := c.finish(ProcessResult{}, nil); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(filepath.Join(dir, filepath.Base(c.index.Chunks[0].Key)))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), "QUJDREVGR0hJSktMTU5PUA") || !strings.Contains(string(body), "[REDACTED PRIVATE KEY]") {
		t.Fatalf("encrypted key retained: %s", body)
	}
}

func TestEncryptedPrivateKeySplitAcrossJSONEventsIsWithheld(t *testing.T) {
	dir := t.TempDir()
	c := startEvidence(context.Background(), &EvidenceConfig{Directory: dir, Prefix: "native"})
	w := c.stream("stdout")
	for _, value := range []string{"-----BEGIN ENCRYPTED PRIVATE KEY-----\n", "QUJDREVGR0hJSktMTU5PUA==\n", "-----END ENCRYPTED PRIVATE KEY-----", "safe next event"} {
		body, _ := json.Marshal(map[string]string{"text": value})
		w.Write(append(body, '\n'))
	}
	if err := c.finish(ProcessResult{}, nil); err != nil {
		t.Fatal(err)
	}
	var output strings.Builder
	for _, chunk := range c.index.Chunks {
		body, err := os.ReadFile(filepath.Join(dir, filepath.Base(chunk.Key)))
		if err != nil {
			t.Fatal(err)
		}
		output.Write(body)
	}
	if strings.Contains(output.String(), "QUJDREVGR0hJSktMTU5PUA") || strings.Contains(output.String(), "BEGIN ENCRYPTED") || !strings.Contains(output.String(), "safe next event") {
		t.Fatal("split encrypted key leaked or unrelated event lost")
	}
}

func TestJSONPEMContinuationDoesNotRedactOrdinaryWords(t *testing.T) {
	dir := t.TempDir()
	c := startEvidence(context.Background(), &EvidenceConfig{Directory: dir, Prefix: "native"})
	w := c.stream("stdout")
	for _, value := range []string{"-----BEGIN PRIVATE KEY-----\n", "the", "safe next event"} {
		body, _ := json.Marshal(map[string]string{"text": value})
		w.Write(append(body, '\n'))
	}
	if err := c.finish(ProcessResult{}, nil); err != nil {
		t.Fatal(err)
	}
	var output strings.Builder
	for _, chunk := range c.index.Chunks {
		body, err := os.ReadFile(filepath.Join(dir, filepath.Base(chunk.Key)))
		if err != nil {
			t.Fatal(err)
		}
		output.Write(body)
	}
	if strings.Contains(output.String(), "BEGIN PRIVATE KEY") || !strings.Contains(output.String(), `"the"`) || !strings.Contains(output.String(), "safe next event") {
		t.Fatalf("over-redacted ordinary text: %s", output.String())
	}
}

func TestLateEvidenceDuringFinishDrainDoesNotFailCapture(t *testing.T) {
	store := &blockedEvidenceStore{started: make(chan struct{}), release: make(chan struct{})}
	var ref EvidenceReference
	c := startEvidence(context.Background(), &EvidenceConfig{Store: store, Bucket: "test", Prefix: "native", Result: &ref})
	w := c.stream("stdout")
	if _, err := w.Write([]byte(strings.Repeat("x", 64<<10) + "\n")); err != nil {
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
	if err := <-done; err != nil || !ref.Complete {
		t.Fatalf("late drain write failed capture: %v complete=%v", err, ref.Complete)
	}
}

func TestLateEvidenceWriteAfterFinishDoesNotPanic(t *testing.T) {
	dir := t.TempDir()
	c := startEvidence(context.Background(), &EvidenceConfig{Directory: dir, Prefix: "native"})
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

func TestShortJSONPEMDeltasAreWithheld(t *testing.T) {
	dir := t.TempDir()
	c := startEvidence(context.Background(), &EvidenceConfig{Directory: dir, Prefix: "native"})
	w := c.stream("stdout")
	for _, value := range []string{"-----BEGIN PRIVATE KEY-----\nAB", "CDEF", "QUJDREVGR0hJSktMTU5PUA==", "-----END PRIVATE KEY-----", "safe next event"} {
		body, _ := json.Marshal(map[string]string{"text": value})
		w.Write(append(body, '\n'))
	}
	if err := c.finish(ProcessResult{}, nil); err != nil {
		t.Fatal(err)
	}
	var output strings.Builder
	for _, chunk := range c.index.Chunks {
		body, err := os.ReadFile(filepath.Join(dir, filepath.Base(chunk.Key)))
		if err != nil {
			t.Fatal(err)
		}
		output.Write(body)
	}
	if strings.Contains(output.String(), "QUJDREVGR0hJSktMTU5PUA") || strings.Contains(output.String(), "CDEF") || !strings.Contains(output.String(), "safe next event") {
		t.Fatalf("short PEM deltas leaked: %s", output.String())
	}
}

func TestJSONPEMProsePrefixedUnterminatedMarkerWithholdsSuccessor(t *testing.T) {
	dir := t.TempDir()
	c := startEvidence(context.Background(), &EvidenceConfig{Directory: dir, Prefix: "native"})
	w := c.stream("stdout")
	first, _ := json.Marshal(map[string]string{"text": "note -----BEGIN PRIVATE KEY-----"})
	w.Write(append(first, '\n'))
	w.Write([]byte(`{"text":"QUJDREVGR0hJSktMTU5PUA=="}` + "\n"))
	w.Write([]byte(`{"text":"safe next event"}` + "\n"))
	if err := c.finish(ProcessResult{}, nil); err != nil {
		t.Fatal(err)
	}
	var output strings.Builder
	for _, chunk := range c.index.Chunks {
		body, err := os.ReadFile(filepath.Join(dir, filepath.Base(chunk.Key)))
		if err != nil {
			t.Fatal(err)
		}
		output.Write(body)
	}
	if strings.Contains(output.String(), "QUJDREVGR0hJSktMTU5PUA") || !strings.Contains(output.String(), "safe next event") {
		t.Fatalf("prose-prefixed unterminated PEM leaked: %s", output.String())
	}
}

func TestJSONPEMWithProseBeforeMarkerStillWithholdsPayload(t *testing.T) {
	dir := t.TempDir()
	c := startEvidence(context.Background(), &EvidenceConfig{Directory: dir, Prefix: "native"})
	w := c.stream("stdout")
	first, _ := json.Marshal(map[string]string{"text": "note: -----BEGIN PRIVATE KEY-----\nQUJDREVGR0hJSktMTU5PUA==\n-----END PRIVATE KEY-----"})
	w.Write(append(first, '\n'))
	w.Write([]byte("{\"text\":\"safe next event\"}\n"))
	if err := c.finish(ProcessResult{}, nil); err != nil {
		t.Fatal(err)
	}
	var output strings.Builder
	for _, chunk := range c.index.Chunks {
		body, err := os.ReadFile(filepath.Join(dir, filepath.Base(chunk.Key)))
		if err != nil {
			t.Fatal(err)
		}
		output.Write(body)
	}
	if strings.Contains(output.String(), "QUJDREVGR0hJSktMTU5PUA") || !strings.Contains(output.String(), "safe next event") {
		t.Fatalf("prose-prefixed PEM leaked: %s", output.String())
	}
}

func TestJSONPEMLiteralDoesNotConsumeNextEvent(t *testing.T) {
	dir := t.TempDir()
	var ref EvidenceReference
	c := startEvidence(context.Background(), &EvidenceConfig{Directory: dir, Prefix: "native", Provider: Codex, Result: &ref})
	w := c.stream("stdout")
	first, _ := json.Marshal(map[string]string{"text": "source literal -----BEGIN PRIVATE KEY-----"})
	w.Write(append(first, '\n'))
	w.Write([]byte("{\"type\":\"result\",\"text\":\"safe next event\"}\n"))
	if err := c.finish(ProcessResult{}, nil); err != nil || !ref.Complete {
		t.Fatalf("JSON source consumed unrelated events: %v", err)
	}
	var output strings.Builder
	for _, chunk := range c.index.Chunks {
		body, err := os.ReadFile(filepath.Join(dir, filepath.Base(chunk.Key)))
		if err != nil {
			t.Fatal(err)
		}
		output.Write(body)
	}
	if !strings.Contains(output.String(), "safe next event") {
		t.Fatalf("JSON source consumed unrelated events: %s", output.String())
	}
}
