package reviewer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"
)

func diagnosticText(t *testing.T, dir string) (EvidenceIndex, string) {
	t.Helper()
	index := readEvidenceIndex(t, dir)
	var text strings.Builder
	for _, chunk := range index.Chunks {
		if !strings.HasPrefix(chunk.Stream, "diagnostic-") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, filepath.Base(chunk.Key)))
		if err != nil {
			t.Fatal(err)
		}
		if !SafeDiagnostic(b) {
			t.Fatal("unsafe diagnostic chunk")
		}
		text.Write(b)
	}
	return index, text.String()
}

// Each supplementary provider surface uses the same boundary. Native success
// stays success when capture fails, and no untrusted replacement is copied.
func TestDiagnosticScopesAtProcessBoundary(t *testing.T) {
	for _, mode := range []string{"fixed", "rotating"} {
		t.Run(mode, func(t *testing.T) {
			for _, change := range []string{"ordinary", "file symlink", "hardlink", "fifo", "intermediate symlink", "root symlink", "replacement", "truncation", "directory replacement", "directory disappearance", "entry limit", "cleanup"} {
				t.Run(change, func(t *testing.T) {
					root, dir, outside := t.TempDir(), t.TempDir(), t.TempDir()
					must := func(err error) {
						t.Helper()
						if err != nil {
							t.Fatal(err)
						}
					}
					logDir := filepath.Join(root, "logs")
					must(os.Mkdir(logDir, 0700))
					path := filepath.Join(logDir, "native.log")
					must(os.WriteFile(path, []byte("original lifecycle\n"), 0600))
					must(os.WriteFile(filepath.Join(outside, "native.log"), []byte("OUTSIDE_CONTENT\n"), 0600))
					source := DiagnosticSource{Root: root, Path: "logs/native.log", Stream: "diagnostic-1"}
					if mode == "rotating" {
						source.Path = "logs"
						source.Pattern = regexp.MustCompile(`^native\.log$`)
					}
					script := "true"
					switch change {
					case "file symlink":
						must(os.Remove(path))
						must(os.Symlink(filepath.Join(outside, "native.log"), path))
					case "hardlink":
						must(os.Remove(path))
						must(os.Link(filepath.Join(outside, "native.log"), path))
					case "fifo":
						must(os.Remove(path))
						must(syscall.Mkfifo(path, 0600))
					case "intermediate symlink":
						must(os.Remove(path))
						must(os.Remove(logDir))
						must(os.Symlink(outside, logDir))
					case "root symlink":
						source.Root = filepath.Join(root, "alias")
						must(os.Symlink(outside, source.Root))
					case "replacement":
						script = `mv "$1" "$1.old"; printf 'REPLACEMENT_CONTENT\n' > "$1"; sleep 2`
					case "truncation":
						script = `: > "$1"; sleep 2`
					case "directory disappearance":
						script = `mv "$2" "$2.old"; sleep 2`
					case "directory replacement":
						script = `mv "$2" "$2.old"; mkdir "$2"; printf 'REPLACEMENT_CONTENT\n' > "$1"; sleep 2`
					case "entry limit":
						if mode == "fixed" {
							t.Skip("fixed declarations do not enumerate directories")
						}
						for i := 0; i <= diagnosticEntryLimit; i++ {
							must(os.WriteFile(filepath.Join(logDir, fmt.Sprintf("entry-%03d", i)), nil, 0600))
						}
					case "cleanup":
						script = `printf 'cleanup lifecycle\n' >> "$1"; sleep 2; rm "$1"`
					}
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					result, err := (NativeRunner{}).Run(ctx, ProcessSpec{Path: "/bin/sh", Args: []string{"-c", script, "sh", path, logDir}, DiagnosticSources: []DiagnosticSource{source}, Evidence: &EvidenceConfig{Directory: dir, Prefix: "output"}})
					result.Zero()
					if err != nil {
						t.Fatalf("changed native outcome: %v", err)
					}
					index, text := diagnosticText(t, dir)
					rotated := mode == "rotating" && change == "replacement"
					complete := change == "ordinary" || change == "cleanup" || rotated
					if index.Complete != complete || (!complete && index.Gap == "") || strings.Contains(text, "OUTSIDE_CONTENT") || (!rotated && strings.Contains(text, "REPLACEMENT_CONTENT")) {
						t.Fatalf("scope failure: complete=%v gap=%q text=%q", index.Complete, index.Gap, text)
					}
					if complete && !strings.Contains(text, "original lifecycle") {
						t.Fatal("lost pinned source")
					}
					if change == "cleanup" && !strings.Contains(text, "cleanup lifecycle") {
						t.Fatal("lost pre-cleanup evidence")
					}
				})
			}
		})
	}
}

// Detached provider artifacts may appear after start returns, while CLI wait
// invocations advance. The provider stream retains its starting identity.
func TestOptionalDiagnosticScopeAppearsDuringProcessSequence(t *testing.T) {
	root, dir := t.TempDir(), t.TempDir()
	sequence := (Config{Evidence: &EvidenceConfig{Directory: dir, Prefix: "output"}}).NewProcessSequence(context.Background())
	result, err := sequence.Run(context.Background(), ProcessSpec{Path: "/bin/true"})
	result.Zero()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "child"), 0700); err != nil {
		t.Fatal(err)
	}
	stop := sequence.followOptionalFiles(root, []string{"child/logs/provider.stdout"}, false, nil)
	defer stop()
	result, err = sequence.Run(context.Background(), ProcessSpec{Path: "/bin/sh", Args: []string{"-c", `mkdir "$1/child/logs"; printf 'detached child lifecycle\n' > "$1/child/logs/provider.stdout"`, "sh", root}})
	result.Zero()
	if err != nil {
		t.Fatal(err)
	}
	stop()
	if err := sequence.Finish(nil); err != nil {
		t.Fatal(err)
	}
	index, text := diagnosticText(t, dir)
	if !index.Complete || !strings.Contains(text, "detached child lifecycle") {
		t.Fatalf("lost lazy source: %+v %q", index, text)
	}
	for _, chunk := range index.Chunks {
		if chunk.Stream == "diagnostic-1" && chunk.Invocation != 1 {
			t.Fatalf("stream rebound to wait command: %+v", chunk)
		}
	}
}
