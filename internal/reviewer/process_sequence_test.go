package reviewer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
)

func TestSnapshotReaderRedactsAcrossArtifactReadBoundaries(t *testing.T) {
	for _, secret := range []string{"synthetic-private-token", "-----BEGIN PRIVATE KEY-----\nprivate payload\n-----END PRIVATE KEY-----"} {
		t.Run(secret[:10], func(t *testing.T) {
			dir := t.TempDir()
			sequence := (Config{Evidence: &EvidenceConfig{Directory: dir, Prefix: "output", Secrets: []string{"synthetic-private-token"}}}).NewProcessSequence(context.Background())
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

func TestProcessSequenceReportsIncompleteEvidenceAfterNativeSuccess(t *testing.T) {
	var ref EvidenceReference
	sequence := (Config{Evidence: &EvidenceConfig{Prefix: "output", Result: &ref}}).NewProcessSequence(context.Background())
	result, err := sequence.Run(context.Background(), ProcessSpec{Path: "/bin/sh", Args: []string{"-c", "printf 'done\\n'"}})
	defer result.Zero()
	sequence.Record(result, "11111111-1111-4111-8111-111111111111", err)
	if err != nil {
		t.Fatalf("native command failed: %v", err)
	}
	finishErr := sequence.Finish(err)
	if finishErr != nil {
		t.Fatalf("supplementary evidence failure replaced native success: %v", finishErr)
	}
	if string(result.Stdout) != "done\n" || ref.Complete || ref.Gap == "" {
		t.Fatalf("native output or incomplete evidence reference lost: output=%q ref=%+v", result.Stdout, ref)
	}
}

// Sequence captures (normalizer dispatch, fixture calls) keep the caller's
// full correlation: a failed upload names the stage and Lambda request as
// well as the evidence config's run and branch, even after the caller's
// context ends.
func TestProcessSequenceUploadFailuresCarryCallerCorrelation(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(logctx.New(&logs, "reviewer"))
	t.Cleanup(func() { slog.SetDefault(previous) })
	ctx, cancel := context.WithCancel(logctx.With(context.Background(), "lambda_request_id", "req-7"))
	cfg := Config{}
	step := &StepCapture{Identity: testCaptureIdentity(), Path: "normalize/codex/normattempt00001/result.json.gz"}
	if err := cfg.ConfigureEvidence(EvidenceConfig{Store: deniedEvidenceStore{}, Bucket: "mar-test", Prefix: "runs/abcdefghijklmnop/normalize/codex/normattempt00001/output", Provider: Codex, Operation: "extract",
		Sealed: &SealedCaptureConfig{Step: step, Call: 1},
		RunID:  "abcdefghijklmnop", ReviewerID: "codex", AttemptID: "providerattempt1"}); err != nil {
		t.Fatal(err)
	}
	sequence := cfg.NewProcessSequence(ctx)
	cancel()
	sequence.Snapshot("fixture-output", append(fullEvidencePart(), []byte("output\n")...))
	if err := sequence.Finish(ctx.Err()); !errors.Is(err, context.Canceled) {
		t.Fatalf("denied evidence upload replaced cancellation: %v", err)
	}
	if sealed := step.Finish(ctx.Err()); sealed.Metadata.Complete || sealed.Metadata.Gap == "" {
		t.Fatalf("missing partial capture after upload failure: %+v", sealed.Metadata)
	}
	found := 0
	for _, line := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n")) {
		var record map[string]any
		if json.Unmarshal(line, &record) != nil || record["msg"] != "service_failure" {
			continue
		}
		found++
		for k, want := range map[string]any{"level": "ERROR", "lambda_request_id": "req-7", "run_id": "abcdefghijklmnop", "reviewer_id": "codex", "provider": "codex"} {
			if record[k] != want {
				t.Fatalf("%s=%v want %v in %v", k, record[k], want, record)
			}
		}
	}
	if found == 0 {
		t.Fatalf("no service_failure records: %s", logs.String())
	}
}
