package main

import (
	"archive/zip"
	"bytes"
	"io/fs"
	"os"
	"testing"
	"testing/fstest"
	"time"
)

func TestArchiveIsReproducibleAndRunnableWithNotices(t *testing.T) {
	shipped := os.DirFS("../../" + notices)
	first, err := archive([]byte("executable"), shipped)
	if err != nil {
		t.Fatal(err)
	}
	// Another checkout has other file times and modes.
	checkout := fstest.MapFS{}
	if err := fs.WalkDir(shipped, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		body, err := fs.ReadFile(shipped, name)
		checkout[name] = &fstest.MapFile{Data: body, Mode: 0o600, ModTime: time.Unix(1, 0)}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if again, err := archive([]byte("executable"), checkout); err != nil || !bytes.Equal(first, again) {
		t.Fatalf("the same inputs gave another archive: %v", err)
	}
	z, err := zip.NewReader(bytes.NewReader(first), int64(len(first)))
	if err != nil {
		t.Fatal(err)
	}
	if f := z.File[0]; f.Name != "bootstrap" || f.Mode() != 0o755 {
		t.Fatalf("Lambda cannot run %s with mode %v", f.Name, f.Mode())
	}
	for name, file := range checkout {
		if got, err := fs.ReadFile(z, "third-party/"+name); err != nil || !bytes.Equal(got, file.Data) {
			t.Errorf("notice %s: %v", name, err)
		}
	}
	if _, err := archive([]byte("executable"), fstest.MapFS{}); err == nil {
		t.Error("packaged without notices")
	}
}
