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
	"sync"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/agentoutput"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
	"github.com/conn-castle/multi-agent-reviewer/internal/stageprogress"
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
	result, err := (NativeRunner{}).Run(context.Background(), ProcessSpec{Path: "/bin/true", Evidence: &EvidenceConfig{Directory: blocked, Prefix: "runs/abcdefghijklmnop/review/codex/codex/providerattempt1/output", Provider: Codex, Operation: "review", Result: ref}})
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
			result, err := (NativeRunner{}).Run(context.Background(), ProcessSpec{Path: "/bin/sh", Args: []string{"-c", test.script}, Limit: test.limit, Evidence: &EvidenceConfig{Result: ref, Directory: dir, Prefix: "output", Provider: Codex}})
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
	result, err := (NativeRunner{}).Run(context.Background(), ProcessSpec{Path: "/bin/true", Evidence: &EvidenceConfig{Directory: dir, Prefix: "output", Provider: Claude, Model: "opus", Reasoning: "high", ReviewIntensity: "low", Operation: "review"}})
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
	result, err := (NativeRunner{}).Run(ctx, ProcessSpec{Path: "/bin/sh", Args: []string{"-c", `printf 'tool started\n'; printf 'native diagnostic\n' > "$1"; sleep 10`, "sh", debug}, Evidence: &EvidenceConfig{Directory: dir, Prefix: "output"}, DiagnosticSources: []DiagnosticSource{fixedDiagnostic(debug)}})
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
	index, err := DecodeEvidenceIndex(raw)
	if err != nil {
		t.Fatal(err)
	}
	return index
}

func TestPEMContinuationDoesNotMarkLaterUnrelatedChunkRedacted(t *testing.T) {
	dir := t.TempDir()
	c := startEvidence(context.Background(), &EvidenceConfig{Directory: dir, Prefix: "output"})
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
	c := startEvidence(context.Background(), &EvidenceConfig{Directory: dir, Prefix: "output", Secrets: []string{"synthetic-private-token"}})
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
	result, err := (NativeRunner{}).Run(context.Background(), ProcessSpec{Path: "/bin/sh", Args: []string{"-c", "printf 'done\\n'"}, Evidence: &EvidenceConfig{Prefix: "output", Result: &ref}})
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
	c := startEvidence(context.Background(), &EvidenceConfig{Directory: dir, Prefix: "output"})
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
	cfg := &EvidenceConfig{Directory: blocked, Prefix: "runs/abcdefghijklmnop/normalize/grok-fast/normalattempt001/output", Provider: Codex, Operation: "extract", Result: &EvidenceReference{},
		RunID: "abcdefghijklmnop", ReviewerID: "grok-fast", AttemptID: "providerattempt1", ConsolidationAttemptID: "normalattempt001"}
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
		for key, want := range map[string]any{"level": "ERROR", "run_id": "abcdefghijklmnop", "reviewer_id": "grok-fast", "provider_attempt_id": "providerattempt1", "normalization_attempt_id": "normalattempt001", "operation": "extract", "provider": "codex"} {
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
// correlation and the branch identity, so a failed sealed part upload
// names the run, branch and stage it belongs to.
func TestEvidenceUploadFailuresCarryCallerAndBranchCorrelation(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(logctx.New(&logs, "reviewer"))
	t.Cleanup(func() { slog.SetDefault(previous) })
	ctx := logctx.With(context.Background(), "lambda_request_id", "req-1")
	var sealed SealedEvidence
	cfg := &EvidenceConfig{Store: deniedEvidenceStore{}, Bucket: "mar-test", Prefix: "runs/abcdefghijklmnop/review/codex/codex/providerattempt1/output", Provider: Codex, Operation: "review",
		Sealed: &SealedCaptureConfig{Identity: testCaptureIdentity(), Result: &sealed},
		RunID:  "abcdefghijklmnop", ReviewerID: "codex", AttemptID: "providerattempt1"}
	result, err := (NativeRunner{}).Run(ctx, ProcessSpec{Path: "/bin/cat", Stdin: fullEvidencePart(), Evidence: cfg})
	defer result.Zero()
	if err != nil || sealed.Metadata.Complete || sealed.Metadata.Gap == "" {
		t.Fatalf("err=%v capture=%+v", err, sealed.Metadata)
	}
	var operations []string
	for _, line := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n")) {
		var record map[string]any
		if json.Unmarshal(line, &record) != nil || record["msg"] != "service_failure" {
			continue
		}
		key, _ := record["key"].(string)
		operations = append(operations, filepath.Base(key))
		for k, want := range map[string]any{"level": "ERROR", "run_id": "abcdefghijklmnop", "reviewer_id": "codex", "provider_attempt_id": "providerattempt1", "provider": "codex", "lambda_request_id": "req-1"} {
			if record[k] != want {
				t.Fatalf("%s=%v want %v in %v", k, record[k], want, record)
			}
		}
	}
	if len(operations) != 1 || operations[0] != agentoutput.PartName(1) {
		t.Fatalf("want first sealed-part upload failure, got %v: %s", operations, logs.String())
	}
}

type stopMarkerStream struct {
	bytes.Buffer
	marker string
}

func (w *stopMarkerStream) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte(`"msg":"stop_requested"`)) {
		if err := os.WriteFile(w.marker, []byte("logged"), 0600); err != nil {
			return 0, err
		}
	}
	return w.Buffer.Write(p)
}

func TestNativeStopWarningPrecedesTermAndLeavesEvidenceIntact(t *testing.T) {
	for _, reason := range []string{"native_timeout", "stage_deadline", "execution_deadline", "local_execution_ceiling", "task_canceled", ""} {
		t.Run(reason, func(t *testing.T) {
			dir := t.TempDir()
			marker, ready := filepath.Join(dir, "log.ready"), filepath.Join(dir, "child.ready")
			logs := &stopMarkerStream{marker: marker}
			previous := slog.Default()
			slog.SetDefault(logctx.New(logs, "review"))
			defer slog.SetDefault(previous)

			outer, stop := context.WithTimeout(context.Background(), 5*time.Second)
			defer stop()
			ctx, cancel := context.WithCancelCause(logctx.With(outer, logctx.RunID, "abcdefghijklmnop"))
			defer cancel(nil)
			ctx, _ = stageprogress.With(ctx, true)
			cause := errors.New("PRIVATE_CAUSE")
			if reason != "" {
				ctx = logctx.WithStopCause(ctx, reason, cause)
			}
			readySeen := make(chan bool, 1)
			go func() {
				tick := time.NewTicker(5 * time.Millisecond)
				defer tick.Stop()
				for {
					select {
					case <-outer.Done():
						readySeen <- false
						return
					case <-tick.C:
						if _, err := os.Stat(ready); err == nil {
							readySeen <- true
							cancel(cause)
							return
						}
					}
				}
			}()
			// Write more than a pipe can hold before declaring readiness. The
			// TERM trap reads the marker written by the actual JSON stream.
			script := `trap 'if [ -s "$2" ]; then echo TERM-after-warning; exit 42; else exit 43; fi' TERM
				awk 'BEGIN { for (i=0; i<18000; i++) print "PRIVATE_AGENT_OUTPUT" }'
				: > "$1"
				while :; do sleep 1; done`
			ref := &EvidenceReference{}
			result, err := (NativeRunner{}).Run(ctx, ProcessSpec{
				Path: "/bin/sh", Args: []string{"-c", script, "sh", ready, marker},
				Evidence: &EvidenceConfig{Directory: dir, Prefix: "output", Result: ref},
			})
			defer result.Zero()
			if !<-readySeen || !errors.Is(err, context.Canceled) || !ref.Complete {
				t.Fatalf("termination or evidence changed: err=%v result=%+v ref=%+v", err, result, ref)
			}
			if reason == "" {
				if result.ExitCode != 43 || logs.Len() != 0 {
					t.Fatalf("unknown cancellation emitted a warning: exit=%d logs=%s", result.ExitCode, logs.String())
				}
				return
			}
			if result.ExitCode != 42 || !bytes.Contains(result.Stdout, []byte("TERM-after-warning")) {
				t.Fatalf("TERM preceded logging: exit=%d signal=%v", result.ExitCode, result.Signal)
			}
			lines := logctxtest.Lines(t, logs.Bytes())
			logctxtest.RequireCommon(t, lines, "review")
			if len(lines) != 1 || lines[0]["msg"] != "stop_requested" || lines[0]["level"] != "WARN" ||
				lines[0]["reason"] != reason || lines[0]["target"] != "native_process" || lines[0]["output_saved"] != false ||
				lines[0]["run_id"] != "abcdefghijklmnop" || lines[0]["target_task_arn"] != nil ||
				strings.Contains(logs.String(), "PRIVATE_") {
				t.Fatalf("incorrect stop diagnostics: %s", logs.String())
			}
		})
	}
}

// blockedStopStream holds the stop line's write until the test releases it.
type blockedStopStream struct {
	entered, release chan struct{}
	once             sync.Once
}

func (w *blockedStopStream) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte(`"msg":"stop_requested"`)) {
		w.once.Do(func() { close(w.entered) })
		<-w.release
	}
	return len(p), nil
}

func TestNativeStopSignalIsNotHeldByBlockedLogStream(t *testing.T) {
	dir := t.TempDir()
	ready, term := filepath.Join(dir, "child.ready"), filepath.Join(dir, "child.term")
	stream := &blockedStopStream{entered: make(chan struct{}), release: make(chan struct{})}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(stream.release) }) }
	previous := slog.Default()
	slog.SetDefault(logctx.New(stream, "review"))
	defer slog.SetDefault(previous)
	defer release()

	outer, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()
	ctx, cancel := context.WithCancelCause(outer)
	defer cancel(nil)
	cause := errors.New("stop")
	ctx = logctx.WithStopCause(ctx, "task_canceled", cause)
	type outcome struct {
		result ProcessResult
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		result, err := (NativeRunner{}).Run(ctx, ProcessSpec{
			Path: "/bin/sh",
			Args: []string{"-c", `trap ': > "$2"; exit 42' TERM; : > "$1"; while :; do sleep 1; done`, "sh", ready, term},
		})
		done <- outcome{result, err}
	}()
	waitForFile := func(path string, limit time.Duration) bool {
		deadline := time.Now().Add(limit)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(path); err == nil {
				return true
			}
			time.Sleep(5 * time.Millisecond)
		}
		return false
	}
	if !waitForFile(ready, 5*time.Second) {
		t.Fatal("native child never started")
	}
	cancelled := time.Now()
	cancel(cause)
	signalled := waitForFile(term, 3*time.Second)
	elapsed := time.Since(cancelled)
	select {
	case <-stream.entered:
	default:
		t.Fatal("stop line was never attempted")
	}
	// The log attempt is bounded at 200ms; allow scheduling slack, far below
	// the 3s a stop held by the blocked stream would take.
	if !signalled || elapsed > time.Second {
		t.Fatalf("blocked log stream held TERM: signalled=%v after %v", signalled, elapsed)
	}
	release()
	out := <-done
	defer out.result.Zero()
	if out.result.ExitCode != 42 || !errors.Is(out.err, context.Canceled) {
		t.Fatalf("stop outcome changed: exit=%d err=%v", out.result.ExitCode, out.err)
	}
}
