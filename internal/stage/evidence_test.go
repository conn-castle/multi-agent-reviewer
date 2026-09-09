package stage

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMirrorEvidenceRejectsUnsafeFilesAndStorageFailure(t *testing.T) {
	for _, kind := range []string{"secret", "symlink", "storage"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "000001-stdout")
			body := "safe native output\n"
			if kind == "secret" {
				body = "ghp_" + strings.Repeat("x", 36)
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
