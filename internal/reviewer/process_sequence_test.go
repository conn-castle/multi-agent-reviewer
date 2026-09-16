package reviewer

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSnapshotReaderRedactsAcrossArtifactReadBoundaries(t *testing.T) {
	for _, secret := range []string{"synthetic-private-token", "-----BEGIN PRIVATE KEY-----\nprivate payload\n-----END PRIVATE KEY-----"} {
		t.Run(secret[:10], func(t *testing.T) {
			dir := t.TempDir()
			sequence := (Config{Evidence: &EvidenceConfig{Directory: dir, Prefix: "native", Secrets: []string{"synthetic-private-token"}}}).NewProcessSequence()
			body := strings.Repeat("x", (64<<10)-10) + secret + "\nafter\n"
			// MultiReader forces the opening credential marker across 64 KiB;
			// hide WriterTo so io.Copy must exercise multiple reader calls.
			source := io.MultiReader(strings.NewReader(body[:64<<10]), strings.NewReader(body[64<<10:]))
			if err := sequence.SnapshotReader("artifact", struct{ io.Reader }{source}); err != nil {
				t.Fatal(err)
			}
			if err := sequence.Finish(nil); err != nil {
				t.Fatal(err)
			}
			var retained strings.Builder
			for _, chunk := range readEvidenceIndex(t, dir).Chunks {
				data, err := os.ReadFile(filepath.Join(dir, filepath.Base(chunk.Key)))
				if err != nil {
					t.Fatal(err)
				}
				retained.Write(data)
			}
			for _, leaked := range []string{"synthetic-", "private-token", "private payload", "BEGIN PRIVATE", "END PRIVATE"} {
				if strings.Contains(retained.String(), leaked) {
					t.Fatalf("credential fragment retained: %s", leaked)
				}
			}
			if !strings.Contains(retained.String(), "after") || !strings.Contains(retained.String(), "[REDACTED") {
				t.Fatal("redaction or surrounding diagnostic missing")
			}
		})
	}
}

func TestProcessSequenceReportsEvidenceFailureAfterNativeSuccess(t *testing.T) {
	var ref EvidenceReference
	sequence := (Config{Evidence: &EvidenceConfig{Prefix: "native", Result: &ref}}).NewProcessSequence()
	result, err := sequence.Run(context.Background(), ProcessSpec{Path: "/bin/sh", Args: []string{"-c", "printf 'done\\n'"}})
	defer result.Zero()
	sequence.Record(result, "11111111-1111-4111-8111-111111111111", err)
	if err != nil {
		t.Fatalf("native command failed: %v", err)
	}
	finishErr := sequence.Finish(err)
	var classifiedErr *Error
	if !errors.As(finishErr, &classifiedErr) || classifiedErr.Phase != "evidence" {
		t.Fatalf("successful native command swallowed evidence failure: %v", finishErr)
	}
	if string(result.Stdout) != "done\n" || ref.Complete || ref.Gap == "" {
		t.Fatalf("native output or incomplete evidence reference lost: output=%q ref=%+v", result.Stdout, ref)
	}
}
