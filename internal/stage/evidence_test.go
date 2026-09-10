package stage

import (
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
