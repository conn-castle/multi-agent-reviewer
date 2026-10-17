package browserinstall

import (
	"archive/tar"
	"os"
	"path/filepath"
	"testing"
)

func TestReleaseArchiveRejectsTraversalLinksAndDuplicateFiles(t *testing.T) {
	tests := []struct {
		name    string
		headers []*tar.Header
	}{
		{"escape", []*tar.Header{{Name: "../escape", Mode: 0600, Typeflag: tar.TypeReg}}},
		{"absolute", []*tar.Header{{Name: "/escape", Mode: 0600, Typeflag: tar.TypeReg}}},
		{"symlink", []*tar.Header{{Name: "images", Linkname: "/tmp", Typeflag: tar.TypeSymlink}}},
		{"hardlink", []*tar.Header{{Name: "release.json", Linkname: "../../escape", Typeflag: tar.TypeLink}}},
		{"duplicate", []*tar.Header{{Name: "release.json", Typeflag: tar.TypeReg}, {Name: "release.json", Typeflag: tar.TypeReg}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			archive := filepath.Join(root, "release.tar")
			file, err := os.Create(archive)
			if err != nil {
				t.Fatal(err)
			}
			writer := tar.NewWriter(file)
			for _, h := range tt.headers {
				if err = writer.WriteHeader(h); err != nil {
					t.Fatal(err)
				}
			}
			writer.Close()
			file.Close()
			dest := filepath.Join(root, "unpacked")
			os.Mkdir(dest, 0700)
			if err = extractBundle(archive, dest); err == nil {
				t.Fatal("unsafe archive accepted")
			}
		})
	}
}
func TestReleaseArchivePreservesOnlyOrdinaryReleaseFiles(t *testing.T) {
	root := t.TempDir()
	archive := filepath.Join(root, "release.tar")
	file, _ := os.Create(archive)
	writer := tar.NewWriter(file)
	body := []byte(`{"version":"v1.2.3"}`)
	writer.WriteHeader(&tar.Header{Name: "release.json", Mode: 0600, Typeflag: tar.TypeReg, Size: int64(len(body))})
	writer.Write(body)
	writer.Close()
	file.Close()
	dest := filepath.Join(root, "unpacked")
	if err := extractBundle(archive, dest); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dest, "release.json"))
	if err != nil || string(got) != string(body) {
		t.Fatalf("release file not retained: %q %v", got, err)
	}
}
