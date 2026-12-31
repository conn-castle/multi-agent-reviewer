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

func testCaptureIdentity() agentoutput.Invocation {
	return agentoutput.Invocation{Local: "localinvocation1"}
}

func fullEvidencePart() []byte {
	line := append(bytes.Repeat([]byte{'x'}, evidenceChunkBytes-1), '\n')
	return bytes.Repeat(line, agentoutput.SealBytes/evidenceChunkBytes)
}

func TestSealedEvidenceMatchesDirectoryCapture(t *testing.T) {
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
	captureDir := t.TempDir()
	run(EvidenceConfig{Directory: captureDir, Prefix: "output"})
	run(EvidenceConfig{Store: testSealedStore{}, Prefix: "test/output", Sealed: &SealedCaptureConfig{
		Identity: agentoutput.Invocation{Local: "localinvocation1"}, Call: 4, Result: &sealed,
	}})
	indexBody, err := os.ReadFile(filepath.Join(captureDir, "index.json"))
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
	var directoryRecords []agentoutput.ScreenedRecord
	for _, chunk := range index.Chunks {
		body, err := os.ReadFile(filepath.Join(captureDir, filepath.Base(chunk.Key)))
		if err != nil {
			t.Fatal(err)
		}
		directoryRecords = append(directoryRecords, agentoutput.ScreenedRecord{Sequence: chunk.Sequence, Stream: chunk.Stream, Call: 4,
			Invocation: chunk.Invocation, Redacted: chunk.Redacted, Time: chunk.Time, ElapsedMS: chunk.ElapsedMS, Data: body})
	}
	if len(directoryRecords) != 14 || len(final.Records) != len(directoryRecords) {
		t.Fatalf("directory capture retained %d records, sealed capture retained %d", len(directoryRecords), len(final.Records))
	}
	for i, record := range final.Records {
		if bytes.Contains(record.Data, []byte(secret)) {
			t.Fatalf("credential retained in record %d", i)
		}
		if !reflect.DeepEqual(record, directoryRecords[i]) {
			t.Errorf("record %d differs from directory capture: got %+v, want %+v", i, record, directoryRecords[i])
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
		if queued := len(c.sealed.parts); queued != 0 || c.sealed.spool.ReadyToSeal(agentoutput.SealBytes-1) {
			t.Fatalf("failed capture kept output buffered: queued parts=%d", queued)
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

func TestSharedSealedStorageFailureDropsOutputAcrossCalls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &blockedSealedStore{started: make(chan struct{}), release: make(chan struct{})}
		step := &StepCapture{Path: "consolidate/normalization001/result.json.gz", Identity: agentoutput.Invocation{Local: "localinvocation1"}}
		call := func(n int) *evidenceCapture {
			return startEvidence(t.Context(), &EvidenceConfig{
				Store: store, Provider: "codex", Model: "test", Reasoning: "low", Operation: "group",
				Sealed: &SealedCaptureConfig{Step: step, Call: n},
			})
		}
		add := func(c *evidenceCapture, body []byte) {
			c.mu.Lock()
			defer c.mu.Unlock()
			c.put("stdout", body, false)
		}
		block := bytes.Repeat([]byte{'x'}, agentoutput.SealBytes)
		first := call(1)
		add(first, block)
		add(first, block[:1])
		<-store.started
		add(first, block)
		add(first, block[:30])
		if err := first.finish(ProcessResult{}, nil); err != nil {
			t.Fatal(err)
		}
		next := call(2)
		close(store.release)
		synctest.Wait()
		add(next, block)
		add(next, block)
		if err := next.finish(ProcessResult{}, nil); err != nil {
			t.Fatal(err)
		}

		empty := call(3)
		if err := empty.finish(ProcessResult{}, nil); err != nil {
			t.Fatal(err)
		}
		result := step.Finish(nil)
		if err := result.Validate(); err != nil {
			t.Fatal(err)
		}
		if len(result.Calls) != 3 {
			t.Fatalf("expected three calls, got %d", len(result.Calls))
		}
		for _, call := range result.Calls[:2] {
			if call.Metadata.Complete || call.Metadata.Gap != "sealed capture part storage failed" {
				t.Fatalf("call %d lost bytes to the failed spool but has gap %q", call.Call, call.Metadata.Gap)
			}
		}
		if !result.Calls[2].Metadata.Complete {
			t.Fatal("a call with no lost bytes inherited the storage gap")
		}
		if result.Metadata.Complete || result.RetainedBytes != 0 ||
			result.StorageDiscardedBytes != 4*agentoutput.SealBytes+31 || result.DiscardedBytes != 0 || store.calls != 1 {
			t.Fatalf("shared storage loss: retained=%d discarded=%d gap=%q uploads=%d",
				result.RetainedBytes, result.StorageDiscardedBytes, result.Metadata.Gap, store.calls)
		}
	})
}

func TestSharedSealedCaptureTicksEachCall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := Config{AuthSource: t.TempDir()}
		step := &StepCapture{Path: "consolidate/normalization001/result.json.gz", Identity: testCaptureIdentity()}
		requireAuthSuccess(t, cfg.ConfigureEvidence(EvidenceConfig{Provider: Codex, Secrets: []string{"caller-secret"}}))
		var ticks []time.Time
		for i, token := range []string{"opaque-first", "opaque-second"} {
			cfg.Evidence.Sealed = &SealedCaptureConfig{Step: step, Call: i + 1}
			c := startEvidence(t.Context(), cfg.Evidence)
			w := c.stream("stderr")
			// Repeat the same line across a refresh, then again after the
			// first token has been replaced in the store.
			const line = "screened opaque-first\n"
			if _, err := io.WriteString(w, line); err != nil {
				t.Fatal(err)
			}
			writeLoginTestFile(t, filepath.Join(cfg.AuthSource, "auth.json"), `{"access_token":"`+token+`"}`)
			if err := cfg.CheckOutput([]byte(token)); Classify(err) != CredentialDetected {
				t.Fatalf("accepted refreshed token: %v", err)
			}
			_, _ = io.WriteString(w, line)
			_, _ = io.WriteString(w, `{"caller-secret":"`+token+`","opaque\u002dfirst":"`+token+`"}`+"\n")
			ticks = append(ticks, time.Now().Add(5*time.Second))
			time.Sleep(5*time.Second + time.Millisecond)
			synctest.Wait()
			if err := c.finish(ProcessResult{}, nil); err != nil {
				t.Fatal(err)
			}
		}
		result := step.Finish(nil)
		final, _, err := agentoutput.DecodeSealedPart(result.FinalPart)
		if err != nil || len(final.Records) != 2 || final.Records[0].Call != 1 || final.Records[1].Call != 2 ||
			!final.Records[0].Time.Equal(ticks[0]) || !final.Records[1].Time.Equal(ticks[1]) {
			t.Fatalf("capture records=%+v want flush times=%v error=%v", final.Records, ticks, err)
		}
		const want = "screened [REDACTED]\nscreened [REDACTED]\n" + `{"[REDACTED]":"[REDACTED]","[REDACTED]#2":"[REDACTED]"}` + "\n"
		for _, record := range final.Records {
			if string(record.Data) != want {
				t.Fatalf("call %d retained %q, want %q", record.Call, record.Data, want)
			}
		}
	})
}
