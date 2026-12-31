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
	"testing/synctest"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

func TestSnapshotReaderRedactsAcrossArtifactReadBoundaries(t *testing.T) {
	for _, secret := range []string{"synthetic-private-token", "-----BEGIN PRIVATE KEY-----\nprivate payload\n-----END PRIVATE KEY-----"} {
		t.Run(secret[:10], func(t *testing.T) {
			dir := t.TempDir()
			cfg := Config{AuthSource: t.TempDir()}
			requireAuthSuccess(t, cfg.ConfigureEvidence(EvidenceConfig{Directory: dir, Prefix: "output", Provider: Codex}))
			sequence := cfg.NewProcessSequence(t.Context())
			writeLoginTestFile(t, filepath.Join(cfg.AuthSource, "auth.json"), `{"access_token":"synthetic-private-token"}`)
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

func TestUnreadableRefreshedCredentialWithholdsOutputAndUncommittedEvidence(t *testing.T) {
	cfg, dir := Config{AuthSource: t.TempDir(), Runtime: t.TempDir()}, t.TempDir()
	seedTestCredentials(t, Claude, cfg.AuthSource)
	requireAuthSuccess(t, cfg.ConfigureEvidence(EvidenceConfig{Directory: dir, Provider: Claude}))
	later, laterEvidence := cfg, *cfg.Evidence
	later.Runtime, later.Evidence = t.TempDir(), &laterEvidence
	inv, err := openInvocation(Claude, cfg)
	requireAuthSuccess(t, err)
	sequence := cfg.NewProcessSequence(t.Context())
	sequence.Snapshot("committed", append(bytes.Repeat([]byte("x"), evidenceChunkBytes), '\n'))
	// The process prints its new token, then makes the stored copy unreadable.
	script := `echo opaque-unreadable; echo opaque-unreadable > debug.log; ln -sf /etc/passwd "$0"`
	_, err = sequence.Run(t.Context(), ProcessSpec{Path: "/bin/sh", Args: []string{"-c", script, filepath.Join(inv.Auth, claudeCredentialsRel)}, Dir: inv.Work,
		DiagnosticSources: []DiagnosticSource{fixedDiagnostic(filepath.Join(inv.Work, "debug.log"))}})
	requireAuthSuccess(t, err)
	_, err = openInvocation(Claude, later)
	requireAuthSuccess(t, err)
	requireAuthSuccess(t, later.CheckOutput([]byte("a later call's review")))
	// A readable replacement cannot reveal the token that MAR missed.
	requireAuthSuccess(t, os.Remove(filepath.Join(inv.Auth, claudeCredentialsRel)))
	writeLoginTestFile(t, filepath.Join(inv.Auth, claudeCredentialsRel), `{}`)
	sequence.Snapshot("artifact", []byte("artifact\n"))
	if err := cfg.CheckOutput([]byte("review")); Classify(err) != LaunchFailed {
		t.Fatalf("output published without its refreshed token: %v", err)
	}
	requireAuthSuccess(t, sequence.Finish(nil))
	if index := readEvidenceIndex(t, dir); index.Complete || len(index.Chunks) != 1 || index.Chunks[0].Stream != "committed" {
		t.Fatalf("want only the committed chunk and a gap: %+v", index)
	}
}

func TestIncompleteCredentialIsRereadThenFailsClosed(t *testing.T) {
	for _, provider := range reviewsettings.Providers {
		for name, incomplete := range map[string]string{"empty": "", "partial": `{"tok`} {
			t.Run(provider+"/"+name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					cfg, dir := Config{AuthSource: t.TempDir()}, t.TempDir()
					requireAuthSuccess(t, cfg.ConfigureEvidence(EvidenceConfig{Directory: dir, Provider: provider}))
					sequence := cfg.NewProcessSequence(t.Context())
					path := filepath.Join(cfg.AuthSource, CredentialRelPaths(provider)[0])
					writeLoginTestFile(t, path, incomplete)
					time.AfterFunc(credentialReadWait/2, func() { writeLoginTestFile(t, path, `{"token":"opaque-new"}`) })
					sequence.Snapshot("artifact", []byte("opaque-new\n"))
					requireAuthSuccess(t, sequence.Finish(nil))
					index := readEvidenceIndex(t, dir)
					if text := evidenceText(t, dir, index); !index.Complete || text != "[REDACTED]\n" {
						t.Fatalf("complete=%t evidence=%q", index.Complete, text)
					}
					requireAuthSuccess(t, cfg.CheckOutput([]byte(`{"tokens":1}`)))
					writeLoginTestFile(t, path, incomplete)
					if err := cfg.CheckOutput([]byte("review")); Classify(err) != LaunchFailed {
						t.Fatalf("published without a complete credential: %v", err)
					}
				})
			})
		}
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
