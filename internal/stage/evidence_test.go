package stage

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
)

type observedEvidenceStore struct {
	artifacts.Store
	uploaded chan struct{}
	once     sync.Once
}

type retainedEvidenceStore struct {
	artifacts.Store
	objects map[string]string
}

func (s *retainedEvidenceStore) PutImmutable(_ context.Context, _, key string, body io.Reader, size int64, hash, _ string) error {
	raw, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	s.objects[key] = string(raw)
	return nil
}

func TestMirrorRetainsAgentLayerConsolidationArtifacts(t *testing.T) {
	dir := t.TempDir()
	names := []string{"000001-dispatch-prompt", "000002-dispatch-prompt.txt", "000003-dispatch-provider.stdout", "000004-dispatch-provider.stderr", "000005-dispatch-provider.events", "000006-dispatch-result.md", "000007-dispatch-worker.log", "000008-dispatch-dispatch.json", "000009-finding-artifact", "000010-process", "000011-diagnostic-1", "000012-diagnostic-2", "000013-muse-trace-1", "000014-muse-session-1", "000015-group-artifact"}
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("retained "+name), 0600); err != nil {
			t.Fatal(err)
		}
	}
	store := &retainedEvidenceStore{objects: map[string]string{}}
	if err := MirrorEvidence(context.Background(), store, "bucket", "evidence", dir)(); err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		if store.objects["evidence/"+name] != "retained "+name {
			t.Fatalf("missing or changed normalization evidence: %s", name)
		}
	}
}

func (s *observedEvidenceStore) PutImmutable(context.Context, string, string, io.Reader, int64, string, string) error {
	s.once.Do(func() { close(s.uploaded) })
	return nil
}

func TestMirrorFinalVerificationDetectsSameMetadataMutation(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "000001-stdout")
	if err := os.WriteFile(file, []byte("first\n"), 0600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	store := &observedEvidenceStore{uploaded: make(chan struct{})}
	finish := MirrorEvidence(context.Background(), store, "bucket", "runs/run/evidence", dir)
	select {
	case <-store.uploaded:
	case <-time.After(3 * time.Second):
		finish()
		t.Fatal("mirror did not upload")
	}
	if err := os.WriteFile(file, []byte("other\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(file, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := finish(); err == nil || !strings.Contains(err.Error(), "changed after publication") {
		t.Fatalf("accepted mutation: %v", err)
	}
}

func TestMirrorStdinUsesSizeScaledUploadDeadline(t *testing.T) {
	dir := t.TempDir()
	body := bytes.Repeat([]byte("x"), 2<<20)
	if err := os.WriteFile(filepath.Join(dir, "000001-stdin"), body, 0600); err != nil {
		t.Fatal(err)
	}
	store := &deadlineStore{}
	if err := MirrorEvidence(context.Background(), store, "bucket", "evidence", dir)(); err != nil {
		t.Fatal(err)
	}
	if store.timeout < 6*time.Second || store.timeout > 8*time.Second {
		t.Fatalf("stdin timeout=%s", store.timeout)
	}
}

type deadlineStore struct {
	artifacts.Store
	timeout time.Duration
}

func (s *deadlineStore) PutImmutable(ctx context.Context, _ string, _ string, _ io.Reader, _ int64, _ string, _ string) error {
	deadline, ok := ctx.Deadline()
	if ok {
		s.timeout = time.Until(deadline)
	}
	return nil
}

func TestMirrorEvidenceRejectsUnsafeFilesAndStorageFailure(t *testing.T) {
	for _, kind := range []string{"secret", "pem", "symlink", "storage"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "000001-stdout")
			body := "safe native output\n"
			if kind == "secret" {
				body = "ghp_" + strings.Repeat("x", 36)
			}
			if kind == "pem" {
				body = "-----BEGIN PRIVATE KEY-----\n" + strings.Repeat("A", 64) + "\n-----END PRIVATE KEY-----\n"
			}
			if kind == "symlink" {
				if err := os.Symlink("/dev/null", path); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.WriteFile(path, []byte(body), 0600); err != nil {
					t.Fatal(err)
				}
			}
			store := failUploadStore{}
			if kind == "storage" {
				store.failContains = "evidence"
			}
			finish := MirrorEvidence(context.Background(), store, "bucket", "evidence", dir)
			if err := finish(); err == nil {
				t.Fatal("unsafe or unretained evidence reported success")
			}
		})
	}
}

// Mirror uploads outlive the caller's cancellation but keep its correlation:
// a denied chunk upload's service_failure record names the caller's run.
func TestMirrorEvidenceUploadFailureCarriesCallerCorrelation(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "000001-stdout"), []byte("safe native output\n"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(logctx.With(context.Background(), "run_id", testRun, "provider", "codex"))
	store := liveUploadStore{putFailureStore{memStore: newMemStore(), suffix: "-stdout"}, t}
	record := serviceFailureRecord(t, func() {
		finish := MirrorEvidence(ctx, store, testBucket, "runs/"+testRun+"/evidence", dir)
		cancel()
		if err := finish(); err == nil || err.Error() != "local execution evidence upload failed" {
			t.Fatalf("denied evidence upload error = %v", err)
		}
	})
	if record["level"] != "ERROR" || record["run_id"] != testRun || record["provider"] != "codex" || record["aws_operation"] != "PutObject" {
		t.Fatalf("service_failure = %v", record)
	}
}

// liveUploadStore fails the test when an upload runs under a cancelled context.
type liveUploadStore struct {
	putFailureStore
	t *testing.T
}

func (s liveUploadStore) PutImmutable(ctx context.Context, bucket, key string, r io.Reader, size int64, sum, contentType string) error {
	if ctx.Err() != nil {
		s.t.Errorf("evidence upload ran under a cancelled context: %v", ctx.Err())
	}
	return s.putFailureStore.PutImmutable(ctx, bucket, key, r, size, sum, contentType)
}
