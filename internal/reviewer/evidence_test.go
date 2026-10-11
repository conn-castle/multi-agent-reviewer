package reviewer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
)

func TestSuccessfulNativeProcessLogsCaptureFailure(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	blocked := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(blocked, []byte("PRIVATE_CONTENT"), 0600); err != nil {
		t.Fatal(err)
	}
	ref := &EvidenceReference{}
	result, err := (NativeRunner{}).Run(context.Background(), ProcessSpec{Path: "/bin/true", Evidence: &EvidenceConfig{Directory: blocked, Prefix: "runs/abcdefghijklmnop/providers/codex/review/providerattempt1/evidence/native", Provider: Codex, Operation: "review", Result: ref}})
	defer result.Zero()
	if err != nil || result.ExitCode != 0 || ref.Complete || ref.Gap == "" {
		t.Fatalf("changed native outcome or lost capture failure: %+v %v", ref, err)
	}
	if !strings.Contains(logs.String(), `"msg":"execution_evidence_gap"`) || !strings.Contains(logs.String(), ref.Gap) || !strings.Contains(logs.String(), "providerattempt1") || strings.Contains(logs.String(), "PRIVATE_CONTENT") {
		t.Fatalf("missing or unsafe capture diagnosis: %s", logs.String())
	}
}

func TestEvidenceRetainsBothStreamsOnFailureAndParserOverflow(t *testing.T) {
	for _, test := range []struct {
		name, script string
		limit        int
	}{
		{"failure", "printf 'review progress\\n'; printf 'model is unavailable\\n' >&2; exit 1", 1024},
		{"overflow", "printf 'the whole native response beyond parser limit\\n'", 4},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			ref := &EvidenceReference{}
			result, err := (NativeRunner{}).Run(context.Background(), ProcessSpec{Path: "/bin/sh", Args: []string{"-c", test.script}, Limit: test.limit, Evidence: &EvidenceConfig{Result: ref, Directory: dir, Prefix: "native", Provider: Codex}})
			defer result.Zero()
			if err == nil {
				t.Fatal("expected native/parsing failure")
			}
			index := readEvidenceIndex(t, dir)
			indexBytes, readErr := os.ReadFile(filepath.Join(dir, "index.json"))
			if readErr != nil {
				t.Fatal(readErr)
			}
			if ref.SHA256 != sha256Hex(indexBytes) || ref.SizeBytes != int64(len(indexBytes)) || !ref.Complete {
				t.Fatal("caller lacks an integrity-bound evidence index")
			}
			if !index.Complete {
				t.Fatalf("transport evidence incomplete: %+v", index)
			}
			var stdout, stderr strings.Builder
			for _, chunk := range index.Chunks {
				raw, err := os.ReadFile(filepath.Join(dir, filepath.Base(chunk.Key)))
				if err != nil {
					t.Fatal(err)
				}
				if chunk.Stream == "stdout" {
					stdout.Write(raw)
				}
				if chunk.Stream == "stderr" {
					stderr.Write(raw)
				}
			}
			if test.name == "failure" && (stdout.String() != "review progress\n" || stderr.String() != "model is unavailable\n") {
				t.Fatalf("lost emitted output: %q %q", stdout.String(), stderr.String())
			}
			if test.name == "overflow" && stdout.String() != "the whole native response beyond parser limit\n" {
				t.Fatal("parser limit truncated durable evidence")
			}
		})
	}
}

func TestEvidenceRetainsIndependentClaudeControls(t *testing.T) {
	dir := t.TempDir()
	result, err := (NativeRunner{}).Run(context.Background(), ProcessSpec{Path: "/bin/true", Evidence: &EvidenceConfig{Directory: dir, Prefix: "native", Provider: Claude, Model: "opus", Reasoning: "high", ReviewIntensity: "low", Operation: "review"}})
	defer result.Zero()
	if err != nil {
		t.Fatal(err)
	}
	index := readEvidenceIndex(t, dir)
	if index.Model != "opus" || index.Reasoning != "high" || index.ReviewIntensity != "low" {
		t.Fatalf("evidence lost controls: %+v", index)
	}
}

func TestEvidenceCancellationRetainsPartialAndDiagnosticOutput(t *testing.T) {
	dir := t.TempDir()
	debug := filepath.Join(t.TempDir(), "native.log")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	result, err := (NativeRunner{}).Run(ctx, ProcessSpec{Path: "/bin/sh", Args: []string{"-c", `printf 'tool started\n'; printf 'native diagnostic\n' > "$1"; sleep 10`, "sh", debug}, Evidence: &EvidenceConfig{Directory: dir, Prefix: "native"}, DiagnosticSources: []DiagnosticSource{fixedDiagnostic(debug)}})
	defer result.Zero()
	if err == nil {
		t.Fatal("cancelled invocation reported success")
	}
	index := readEvidenceIndex(t, dir)
	var all strings.Builder
	for _, chunk := range index.Chunks {
		b, e := os.ReadFile(filepath.Join(dir, filepath.Base(chunk.Key)))
		if e != nil {
			t.Fatal(e)
		}
		all.Write(b)
	}
	if !strings.Contains(all.String(), "tool started") || !strings.Contains(all.String(), "native diagnostic") {
		t.Fatal("partial output lost on cancellation")
	}
	if index.ExitCode == 0 && index.Signal == "" {
		t.Fatal("cancellation exit evidence missing")
	}
}

func readEvidenceIndex(t *testing.T, dir string) EvidenceIndex {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	var index EvidenceIndex
	if err := json.Unmarshal(raw, &index); err != nil {
		t.Fatal(err)
	}
	return index
}

func TestPEMContinuationDoesNotMarkLaterUnrelatedChunkRedacted(t *testing.T) {
	dir := t.TempDir()
	c := startEvidence(context.Background(), &EvidenceConfig{Directory: dir, Prefix: "native"})
	w := c.stream("stdout").(*evidenceStream)
	_, _ = w.Write([]byte("-----BEGIN PRIVATE KEY-----\n"))
	c.mu.Lock()
	w.commit()
	c.mu.Unlock()
	_, _ = w.Write([]byte("QUJDREVGR0hJSktMTU5PUA==\n"))
	c.mu.Lock()
	w.commit()
	c.mu.Unlock()
	_, _ = w.Write([]byte("-----END PRIVATE KEY-----\nnext finding\n"))
	if err := c.finish(ProcessResult{}, nil); err != nil {
		t.Fatal(err)
	}
	index := readEvidenceIndex(t, dir)
	var all strings.Builder
	sawUnrelated := false
	for _, chunk := range index.Chunks {
		raw, err := os.ReadFile(filepath.Join(dir, filepath.Base(chunk.Key)))
		if err != nil {
			t.Fatal(err)
		}
		all.Write(raw)
		if strings.Contains(string(raw), "next finding") {
			sawUnrelated = true
			if chunk.Redacted {
				t.Fatal("unrelated chunk inherited withheld PEM redaction")
			}
		}
	}
	if strings.Contains(all.String(), "QUJDREVGR0hJSktMTU5PUA") || !sawUnrelated {
		t.Fatal("continuation leaked or unrelated finding lost")
	}
	if len(index.Chunks) == 0 || !index.Chunks[0].Redacted {
		t.Fatal("opening PEM chunk was not marked redacted")
	}
}

func TestEvidenceRedactsSplitKnownTokensAndPEM(t *testing.T) {
	dir := t.TempDir()
	c := startEvidence(context.Background(), &EvidenceConfig{Directory: dir, Prefix: "native", Secrets: []string{"synthetic-private-token"}})
	w := c.stream("stderr")
	for _, part := range []string{"diagnosis before synthetic-", "private-token after\n", "-----BEGIN PRIVATE KEY-----\n", "private payload\n", "-----END PRIVATE KEY-----\n", "recoverable error\n"} {
		_, _ = w.Write([]byte(part))
	}
	if err := c.finish(ProcessResult{ExitCode: 1}, nil); err != nil {
		t.Fatal(err)
	}
	index := readEvidenceIndex(t, dir)
	var all strings.Builder
	for _, ch := range index.Chunks {
		raw, _ := os.ReadFile(filepath.Join(dir, filepath.Base(ch.Key)))
		all.Write(raw)
	}
	for _, secret := range []string{"synthetic-private-token", "private payload"} {
		if strings.Contains(all.String(), secret) {
			t.Fatal("credential retained")
		}
	}
	if !strings.Contains(all.String(), "diagnosis before [REDACTED] after") || !strings.Contains(all.String(), "recoverable error") {
		t.Fatalf("useful diagnostic discarded: %q", all.String())
	}
}

func TestEvidenceStorageFailureKeepsNativeSuccess(t *testing.T) {
	var ref EvidenceReference
	result, err := (NativeRunner{}).Run(context.Background(), ProcessSpec{Path: "/bin/sh", Args: []string{"-c", "printf 'done\\n'"}, Evidence: &EvidenceConfig{Prefix: "native", Result: &ref}})
	defer result.Zero()
	if err != nil || !bytes.Equal(result.Stdout, []byte("done\n")) {
		t.Fatalf("capture failure discarded native success: %v stdout=%q", err, result.Stdout)
	}
	if ref.Complete || ref.Gap == "" {
		t.Fatalf("missing destination reported complete: %+v", ref)
	}
}

func TestUnsafeOversizeRecordDoesNotEraseSafeSurroundings(t *testing.T) {
	dir := t.TempDir()
	c := startEvidence(context.Background(), &EvidenceConfig{Directory: dir, Prefix: "native"})
	w := c.stream("stdout")
	_, _ = w.Write([]byte("before\n"))
	_, _ = w.Write([]byte(strings.Repeat("x", (4<<20)+1) + "\nafter\n"))
	if err := c.finish(ProcessResult{}, nil); err == nil {
		t.Fatal("oversize record not reported")
	}
	index := readEvidenceIndex(t, dir)
	if index.Complete {
		t.Fatal("capture gap called complete")
	}
	var all strings.Builder
	for _, ch := range index.Chunks {
		b, _ := os.ReadFile(filepath.Join(dir, filepath.Base(ch.Key)))
		all.Write(b)
	}
	if !strings.Contains(all.String(), "before\n") || !strings.Contains(all.String(), "after\n") {
		t.Fatal("capture gap erased safe surrounding records")
	}
}

func TestEvidenceInvocationRecordsStdinDigestNotPayload(t *testing.T) {
	dir := t.TempDir()
	stdin := []byte(strings.Repeat("n", 4<<20))
	ref := &EvidenceReference{}
	runStart := time.Now()
	result, err := (NativeRunner{}).Run(context.Background(), ProcessSpec{
		Path:  "/bin/sh",
		Args:  []string{"-c", "cat >/dev/null"},
		Stdin: stdin,
		Evidence: &EvidenceConfig{
			Result:    ref,
			Directory: dir,
			Prefix:    "native",
			Provider:  Codex,
		},
	})
	runEnd := time.Now()
	defer result.Zero()
	if err != nil {
		t.Fatalf("large stdin failed the process: %v", err)
	}
	if !ref.Complete {
		t.Fatalf("evidence incomplete: %+v", ref)
	}
	index := readEvidenceIndex(t, dir)
	var invocation strings.Builder
	var retainedInput strings.Builder
	for _, chunk := range index.Chunks {
		raw, readErr := os.ReadFile(filepath.Join(dir, filepath.Base(chunk.Key)))
		if readErr != nil {
			t.Fatal(readErr)
		}
		if chunk.Stream == "invocation" {
			if strings.Contains(string(raw), strings.Repeat("n", 32)) {
				t.Fatal("large stdin embedded in invocation JSON")
			}
			invocation.Write(raw)
		}
		if chunk.Stream == "stdin" {
			retainedInput.Write(raw)
		}
	}
	if retainedInput.String() != string(stdin) {
		t.Fatal("safe stdin was not retained separately")
	}
	var meta struct {
		Stdin       string `json:"stdin"`
		StdinBytes  int    `json:"stdin_bytes"`
		StdinSHA256 string `json:"stdin_sha256"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(invocation.String())), &meta); err != nil {
		t.Fatalf("invocation=%q err=%v", invocation.String(), err)
	}
	if meta.Stdin != "" || meta.StdinBytes != len(stdin) || meta.StdinSHA256 != sha256Hex(stdin) {
		t.Fatalf("invocation metadata=%+v", meta)
	}
	t.Logf("run_ms=%d assert_ms=%d pre_start_ms=%d native_wait_ms=%d post_wait_ms=%d", runEnd.Sub(runStart).Milliseconds(), time.Since(runEnd).Milliseconds(), result.StartedAt.Sub(runStart).Milliseconds(), result.ExitedAt.Sub(result.StartedAt).Milliseconds(), runEnd.Sub(result.ExitedAt).Milliseconds())
}

func TestPublicationCredentialScreenDoesNotRejectSecurityFindings(t *testing.T) {
	cfg := Config{Evidence: &EvidenceConfig{Secrets: []string{"synthetic-private-token"}}}
	for _, body := range []string{"The raw Authorization header logs Bearer tokens in cleartext.", "Remove access_token = placeholder from the example."} {
		if err := cfg.CheckOutput([]byte(body)); err != nil {
			t.Fatalf("ordinary finding rejected: %v", err)
		}
	}
	for _, body := range []string{`synthetic-private-token`, `{"body":"synthetic-\u0070rivate-token"}`, `{"body":"-----BEGIN PRIVATE KEY-----\nQUJDREVGR0hJSktMTU5PUA=="}`} {
		if err := cfg.CheckOutput([]byte(body)); Classify(err) != CredentialDetected {
			t.Fatalf("credential accepted: %v", err)
		}
	}
}

// An evidence gap names the run and branch it belongs to, not only a prefix.
func TestEvidenceGapRecordCarriesBranchIdentity(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	blocked := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(blocked, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := &EvidenceConfig{Directory: blocked, Prefix: "runs/abcdefghijklmnop/extraction/grok-fast/normalattempt001/evidence", Provider: Codex, Operation: "extract", Result: &EvidenceReference{},
		RunID: "abcdefghijklmnop", ReviewerID: "grok-fast", AttemptID: "providerattempt1", NormalizationAttemptID: "normalattempt001"}
	result, err := (NativeRunner{}).Run(context.Background(), ProcessSpec{Path: "/bin/true", Evidence: cfg})
	defer result.Zero()
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, line := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n")) {
		var record map[string]any
		if json.Unmarshal(line, &record) != nil || record["msg"] != "execution_evidence_gap" {
			continue
		}
		found = true
		for key, want := range map[string]any{"level": "ERROR", "run_id": "abcdefghijklmnop", "reviewer_id": "grok-fast", "attempt_id": "providerattempt1", "normalization_attempt_id": "normalattempt001", "operation": "extract", "provider": "codex"} {
			if record[key] != want {
				t.Fatalf("%s=%v want %v in %v", key, record[key], want, record)
			}
		}
	}
	if !found {
		t.Fatalf("missing execution_evidence_gap: %s", logs.String())
	}
}

// deniedEvidenceStore rejects every upload the way the S3 store does: it logs
// service_failure with the context the upload received.
type deniedEvidenceStore struct{ artifacts.Store }

func (deniedEvidenceStore) PutImmutable(ctx context.Context, _, key string, _ io.Reader, _ int64, _, _ string) error {
	return artifacts.ServiceFailure(ctx, "S3", "PutObject", key, errors.New("denied"))
}

// Evidence uploads outlive the native deadline but keep the caller's
// correlation and the branch identity, so a failed chunk or index upload
// names the run, branch and stage it belongs to.
func TestEvidenceUploadFailuresCarryCallerAndBranchCorrelation(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(logctx.NewJSONLogger(&logs))
	t.Cleanup(func() { slog.SetDefault(previous) })
	ctx := logctx.With(context.Background(), "stage", "review", "lambda_request_id", "req-1")
	ref := &EvidenceReference{}
	cfg := &EvidenceConfig{Store: deniedEvidenceStore{}, Bucket: "mar-test", Prefix: "runs/abcdefghijklmnop/providers/codex/review/providerattempt1/evidence/native", Provider: Codex, Operation: "review", Result: ref,
		RunID: "abcdefghijklmnop", ReviewerID: "codex", AttemptID: "providerattempt1"}
	result, err := (NativeRunner{}).Run(ctx, ProcessSpec{Path: "/bin/sh", Args: []string{"-c", "printf 'done\\n'"}, Evidence: cfg})
	defer result.Zero()
	if err != nil || ref.Complete {
		t.Fatalf("err=%v ref=%+v", err, ref)
	}
	var operations []string
	for _, line := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n")) {
		var record map[string]any
		if json.Unmarshal(line, &record) != nil || record["msg"] != "service_failure" {
			continue
		}
		key, _ := record["key"].(string)
		operations = append(operations, filepath.Base(key))
		for k, want := range map[string]any{"level": "ERROR", "run_id": "abcdefghijklmnop", "reviewer_id": "codex", "attempt_id": "providerattempt1", "provider": "codex", "stage": "review", "lambda_request_id": "req-1"} {
			if record[k] != want {
				t.Fatalf("%s=%v want %v in %v", k, record[k], want, record)
			}
		}
	}
	if len(operations) < 2 || operations[len(operations)-1] != "index.json" {
		t.Fatalf("want chunk and index upload failures, got %v: %s", operations, logs.String())
	}
}
