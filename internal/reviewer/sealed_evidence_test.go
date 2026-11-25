package reviewer

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/agentoutput"
)

func TestSealedEvidencePreservesLegacyScreenedBytes(t *testing.T) {
	var sealed SealedEvidence
	const secret = "fixture-auth-token"
	run := func(config EvidenceConfig) {
		synctest.Test(t, func(t *testing.T) {
			config.Provider, config.Model, config.Reasoning, config.Operation = "codex", "test-model", "high", "review"
			config.Secrets = []string{secret}
			sequence := (Config{Evidence: &config, Runner: timedEvidenceRunner{}}).NewProcessSequence(t.Context())
			synctest.Wait()
			for range 2 {
				result, err := sequence.Run(t.Context(), ProcessSpec{Stdin: []byte("prompt " + secret + "\n")})
				if err != nil {
					t.Fatal(err)
				}
				sequence.Record(result, "", err)
				sequence.Snapshot("finding-artifact", []byte("finding "+secret+"\n"))
			}
			if err := sequence.Finish(nil); err != nil {
				t.Fatal(err)
			}
		})
	}
	oldDir := t.TempDir()
	run(EvidenceConfig{Directory: oldDir, Prefix: "native"})
	run(EvidenceConfig{Store: testSealedStore{}, Prefix: "test/output", Sealed: &SealedCaptureConfig{
		Identity: agentoutput.Invocation{Local: "localinvocation1"}, Call: 4, Result: &sealed,
	}})
	indexBody, err := os.ReadFile(filepath.Join(oldDir, "index.json"))
	if err != nil {
		t.Fatal(err)
	}
	index, err := DecodeEvidenceIndex(indexBody)
	if err != nil {
		t.Fatal(err)
	}
	final, _, err := agentoutput.DecodeSealedPart(sealed.FinalPart)
	if err != nil {
		t.Fatal(err)
	}
	if !sealed.Metadata.Complete || len(sealed.Parts) != 0 {
		t.Fatalf("small capture emitted separate parts or lost records: %+v", sealed.Metadata)
	}
	var old []agentoutput.ScreenedRecord
	for _, chunk := range index.Chunks {
		body, err := os.ReadFile(filepath.Join(oldDir, filepath.Base(chunk.Key)))
		if err != nil {
			t.Fatal(err)
		}
		old = append(old, agentoutput.ScreenedRecord{Sequence: chunk.Sequence, Stream: chunk.Stream, Call: 4,
			Invocation: chunk.Invocation, Redacted: chunk.Redacted, Time: chunk.Time, ElapsedMS: chunk.ElapsedMS, Data: body})
	}
	if len(old) != 14 || len(final.Records) != len(old) {
		t.Fatalf("legacy retained %d records, sealed retained %d", len(old), len(final.Records))
	}
	for i, record := range final.Records {
		if bytes.Contains(record.Data, []byte(secret)) {
			t.Fatalf("credential retained in record %d", i)
		}
		if !reflect.DeepEqual(record, old[i]) {
			t.Errorf("record %d differs from legacy: got %+v, want %+v", i, record, old[i])
		}
	}
	first := final.Records
	if first[1].Stream != "stdout" || first[2].Stream != "stderr" || first[3].Stream != "diagnostic-1" ||
		first[1].ElapsedMS != 5000 || first[2].ElapsedMS != 5000 || first[3].ElapsedMS != 5000 {
		t.Fatal("capture did not preserve the first five-second commit boundary")
	}
}

type timedEvidenceRunner struct{}

func (timedEvidenceRunner) Run(_ context.Context, spec ProcessSpec) (ProcessResult, error) {
	started := time.Now()
	capture := spec.capture
	capture.mu.Lock()
	stdout, stderr, diagnostics, tools := capture.stream("stdout"), capture.stream("stderr"), capture.stream("diagnostic-1"), capture.stream("tool-events")
	capture.mu.Unlock()
	capture.input(spec.Stdin)
	_, _ = io.WriteString(stderr, "stderr fixture-auth-token\n")
	_, _ = io.WriteString(stdout, "visible fixture-auth-token\nlast line café\n")
	_, _ = diagnostics.Write([]byte{0, 0xff, 0x01, '\n'})
	time.Sleep(5 * time.Second)
	synctest.Wait()
	_, _ = io.WriteString(stdout, "after first tick\n")
	_, _ = io.WriteString(tools, "{\"tool\":\"review\",\"token\":\"fixture-auth-token\"}\n")
	time.Sleep(5 * time.Second)
	synctest.Wait()
	return ProcessResult{StartedAt: started, ExitedAt: time.Now()}, nil
}

// This sink stands in for objective verification of an immutable object. It
// kills the separate trusted capture process after the first full PUT.
type testSealedStore struct{ killDir string }

func (s testSealedStore) PutImmutable(_ context.Context, _, key string, r io.Reader, _ int64, _, _ string) error {
	if s.killDir == "" {
		return errors.New("unexpected separate upload")
	}
	if !strings.HasSuffix(key, "/output/000001.gz") {
		return errors.New("unexpected key")
	}
	body, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(s.killDir, filepath.Base(key)), body, 0600); err != nil {
		return err
	}
	return syscall.Kill(os.Getpid(), syscall.SIGKILL)
}
func (testSealedStore) HeadBucket(context.Context, string) error { return errors.New("unused") }
func (testSealedStore) GetVerified(context.Context, string, string, io.Writer, int64, string) error {
	return errors.New("unused")
}
func (testSealedStore) GetExact(context.Context, string, string, io.Writer, int64) (int64, string, error) {
	return 0, "", errors.New("unused")
}

func TestHardKillLeavesOnlyFullSealedCapture(t *testing.T) {
	const childEnv = "MAR_TEST_REVIEW_CAPTURE_KILL_DIR"
	if dir := os.Getenv(childEnv); dir != "" {
		_, err := (NativeRunner{}).Run(t.Context(), ProcessSpec{Path: "/bin/sh", Args: []string{"-c", "line=$(printf '%16383s' 'screened fixture line'); yes \"$line\" | head -c 5000000; exec sleep 2"},
			Evidence: &EvidenceConfig{Store: testSealedStore{killDir: dir}, Prefix: "review/codex/codex/codexattempt0001/output",
				Sealed: &SealedCaptureConfig{Identity: agentoutput.Invocation{Local: "localinvocation1"}}}})
		t.Fatalf("trusted capture process survived hard kill: %v", err)
	}
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestHardKillLeavesOnlyFullSealedCapture$")
	cmd.Env = append(os.Environ(), childEnv+"="+dir)
	err := cmd.Run()
	var e *exec.ExitError
	if !errors.As(err, &e) || ctx.Err() != nil {
		t.Fatalf("expected injected SIGKILL, got %v (context %v)", err, ctx.Err())
	}
	status, ok := e.ProcessState.Sys().(syscall.WaitStatus)
	if !ok || status.Signal() != syscall.SIGKILL {
		t.Fatalf("expected injected SIGKILL, got %v (context %v)", err, ctx.Err())
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != "000001.gz" {
		t.Fatalf("retained entries=%v err=%v", entries, err)
	}
	body, err := os.ReadFile(filepath.Join(dir, "000001.gz"))
	if err != nil {
		t.Fatal(err)
	}
	_, info, err := agentoutput.DecodeSealedPart(body)
	if err != nil || info.Bytes != agentoutput.SealBytes {
		t.Fatalf("sealed part=%+v %v", info, err)
	}
}

type blockedSealedStore struct {
	testSealedStore
	started chan struct{}
	release chan struct{}
	calls   int
}

func (s *blockedSealedStore) PutImmutable(context.Context, string, string, io.Reader, int64, string, string) error {
	s.calls++
	if s.calls == 1 {
		close(s.started)
		<-s.release
	}
	return errors.New("fixture storage failure")
}

func TestSealedStorageFailureDropsQueuedAndFutureOutput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &blockedSealedStore{started: make(chan struct{}), release: make(chan struct{})}
		var result SealedEvidence
		c := startEvidence(t.Context(), &EvidenceConfig{
			Store: store, Sealed: &SealedCaptureConfig{Identity: agentoutput.Invocation{Local: "localinvocation1"}, Result: &result},
		})
		block := bytes.Repeat([]byte{'x'}, agentoutput.SealBytes)
		add := func(body []byte) {
			c.mu.Lock()
			defer c.mu.Unlock()
			c.put("stdout", body, false)
		}
		add(block)
		<-store.started
		add(block)
		add(block[:31])
		close(store.release)
		synctest.Wait()
		for range 3 {
			add(block)
		}
		if got := len(c.sealed.parts); got != 0 || c.sealed.spool.Buffered() != 0 {
			t.Fatalf("failed capture kept a queue: %d parts, %d buffered bytes", got, c.sealed.spool.Buffered())
		}
		if err := c.finish(ProcessResult{}, nil); Classify(err) != ArtifactTransfer {
			t.Fatalf("capture error=%v", err)
		}
		if result.Metadata.Complete || result.Metadata.Gap != "sealed capture part storage failed" ||
			result.RetainedBytes != 0 || result.StorageDiscardedBytes != 5*agentoutput.SealBytes+31 ||
			result.DiscardedBytes != 0 || store.calls != 1 {
			t.Fatalf("capture loss accounting invalid: retained=%d storage_loss=%d ceiling_loss=%d gap=%q writes=%d",
				result.RetainedBytes, result.StorageDiscardedBytes, result.DiscardedBytes, result.Metadata.Gap, store.calls)
		}
		if len(result.Metadata.Gaps) != 1 || result.Metadata.Gaps[0].Reason != result.Metadata.Gap {
			t.Fatalf("storage loss was diagnosed twice: %+v", result.Metadata.Gaps)
		}
	})
}

func TestLocalHandoffFailureMarksCaptureIncomplete(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, LocalCaptureFile), []byte("preexisting file"), 0o600); err != nil {
		t.Fatal(err)
	}
	var result SealedEvidence
	c := startEvidence(t.Context(), &EvidenceConfig{Directory: dir,
		Sealed: &SealedCaptureConfig{Identity: agentoutput.Invocation{Local: "localinvocation1"}, Result: &result}})
	if err := c.finish(ProcessResult{}, nil); Classify(err) != ArtifactTransfer {
		t.Fatalf("handoff error=%v", err)
	}
	if result.Metadata.Complete || result.Metadata.Gap != "local sealed capture handoff failed" || result.Validate() != nil {
		t.Fatalf("returned incorrect handoff status: %+v", result.Metadata)
	}
}
