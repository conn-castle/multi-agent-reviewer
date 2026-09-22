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

func TestMirrorRetainsAgentLayerNormalizationArtifacts(t *testing.T) {
	dir := t.TempDir()
	names := []string{"000001-dispatch-prompt", "000002-dispatch-prompt.txt", "000003-dispatch-provider.stdout", "000004-dispatch-provider.stderr", "000005-dispatch-provider.events", "000006-dispatch-result.md", "000007-dispatch-worker.log", "000008-dispatch-dispatch.json", "000009-finding-artifact", "000010-process"}
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("retained "+name), 0600); err != nil {
			t.Fatal(err)
		}
	}
	store := &retainedEvidenceStore{objects: map[string]string{}}
	if err := MirrorEvidence(store, "bucket", "evidence", dir)(); err != nil {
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
	finish := MirrorEvidence(store, "bucket", "runs/run/evidence", dir)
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
	if err := MirrorEvidence(store, "bucket", "evidence", dir)(); err != nil {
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
			finish := MirrorEvidence(store, "bucket", "evidence", dir)
			if err := finish(); err == nil {
				t.Fatal("unsafe or unretained evidence reported success")
			}
		})
	}
}
