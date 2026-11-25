package cloudstage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
)

func TestFixtureReviewRejectsLaunchFailedProductOutcome(t *testing.T) {
	out, err := Review(context.Background(), []byte(`{"run_id":"abcdefghijklmnop","bucket":"mar-dev-bucket","provider":"codex","provider_attempt_id":"codexattempt0001","fixture":true,"product_outcome":"launch_failed"}`), Host{})
	if err == nil || out.Classification == string(reviewer.Success) {
		t.Fatalf("launch_failed fixture was treated as container success: %+v %v", out, err)
	}
	if !strings.Contains(err.Error(), "must not reach the review container") {
		t.Fatalf("wrong rejection: %v", err)
	}
}

func TestInitFixtureRepoHonorsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := initFixtureRepo(ctx, t.TempDir()); err == nil {
		t.Fatal("canceled context started git")
	}
}

func TestFixturePreparedUsesExportedRunManifestSchema(t *testing.T) {
	workDir := t.TempDir()
	for _, rel := range []string{"checkout.tar.gz", "diff.patch"} {
		if err := os.WriteFile(filepath.Join(workDir, filepath.FromSlash(rel)), []byte("content"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	head := strings.Repeat("a", 40)
	runID, err := artifacts.NewID()
	if err != nil {
		t.Fatal(err)
	}
	attemptID, err := artifacts.NewID()
	if err != nil {
		t.Fatal(err)
	}
	req := PrepareRequest{
		RunID:      runID,
		PullNumber: 1,
		Providers: []ProviderWork{
			{Provider: "codex", ProviderAttemptID: attemptID},
		},
	}
	res, err := fixturePrepared(req, workDir, "acme", "widget", head, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if res.Manifest.SchemaVersion != prepare.RunManifestSchema {
		t.Fatalf("SchemaVersion=%q want %q", res.Manifest.SchemaVersion, prepare.RunManifestSchema)
	}
	if err := prepare.ValidateStandaloneManifest(res.Manifest); err != nil {
		t.Fatalf("ValidateStandaloneManifest=%v", err)
	}
}

// useFixtureStorage retargets the preparation work root and stores a valid
// execution input, returning the stored-input stage request.
func useFixtureStorage(t *testing.T) (*memStore, []byte) {
	t.Helper()
	previous := prepareWorkRoot
	prepareWorkRoot = t.TempDir()
	t.Cleanup(func() { prepareWorkRoot = previous })
	input := PrepareRequest{RunID: "abcdefghijklmnop", Bucket: "mar-dev-bucket", Repository: "acme/widget", PullNumber: 1, ConsolidationAttemptID: "aggregatenorm000", Providers: []ProviderWork{{Provider: "codex", ProviderAttemptID: "codexattempt0001"}}}
	body, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	size, sum := artifacts.HashBytes(body)
	store := &memStore{objects: map[string][]byte{"runs/abcdefghijklmnop/" + StoredInputPath: body}}
	raw := []byte(fmt.Sprintf(`{"run_id":"abcdefghijklmnop","repository":"acme/widget","pull_number":1,"bucket":"mar-dev-bucket","normalization_attempt_id":"aggregatenorm000","stored_input":{"size_bytes":%d,"sha256":%q}}`, size, sum))
	return store, raw
}

// diagnosticGitRunner runs fixture Git through the production runner and logs
// the bounded command detail that stage errors deliberately omit, so a failed
// fixture repository build names its Git or process-cleanup cause. The fixture
// environment carries no credentials.
func diagnosticGitRunner(t *testing.T) func(string) githubcli.Runner {
	t.Helper()
	return func(string) githubcli.Runner {
		return func(ctx context.Context, name string, args []string, opts githubcli.RunOpts) ([]byte, error) {
			out, err := githubcli.Run(ctx, name, args, opts)
			if err == nil {
				return out, nil
			}
			const limit = 2048
			bounded := func(b []byte) string { return string(b[:min(len(b), limit)]) }
			var command *githubcli.CommandError
			if errors.As(err, &command) {
				t.Logf("%s %s failed: exit=%d cause=%v stdout=%q stderr=%q", name, strings.Join(args, " "), command.ExitCode, command.Cause, bounded(command.Stdout), bounded(command.Stderr))
			} else {
				t.Logf("%s %s failed: %v", name, strings.Join(args, " "), err)
			}
			return out, err
		}
	}
}

func TestFixturePrepareUploadsVerifiedRun(t *testing.T) {
	store, raw := useFixtureStorage(t)
	now := time.Date(2026, 9, 22, 12, 0, 0, 0, time.UTC)
	out, err := FixturePrepare(context.Background(), raw, Host{Store: store, Now: func() time.Time { return now }, TokenRunner: diagnosticGitRunner(t)})
	if err != nil || out.Status != StatusRecorded || out.Classification != "success" || out.Stage != "fixture-prepare" || out.RunID != "abcdefghijklmnop" {
		t.Fatalf("outcome=%+v err=%v", out, err)
	}
	loaded, err := stage.LoadPreparedRun(context.Background(), store, "mar-dev-bucket", "abcdefghijklmnop")
	if err != nil {
		t.Fatalf("uploaded run manifest does not verify: %v", err)
	}
	if got := loaded.Manifest.ReviewerIDs(); len(got) != 1 || got[0] != "codex" || loaded.Manifest.PreparedAt != now.Format(time.RFC3339) {
		t.Fatalf("manifest=%+v", loaded.Manifest)
	}
	archive, err := os.ReadFile(filepath.Join(prepareWorkRoot, "prepare", "checkout.tar.gz"))
	if err != nil {
		t.Fatal(err)
	}
	_, snapshotSHA := artifacts.HashBytes(archive)
	want := []string{"runs/abcdefghijklmnop/execution-input.json", "runs/abcdefghijklmnop/prepare/result.json.gz", "snapshots/abcdefghijklmnop/" + snapshotSHA + ".tar.gz"}
	if got := slices.Sorted(maps.Keys(store.objects)); !slices.Equal(got, want) {
		t.Fatalf("fixture Prepare stored %v, want %v", got, want)
	}
	if err := loaded.VerifyArtifacts(t.Context(), store, "mar-dev-bucket"); err != nil {
		t.Fatalf("fixture checkout or diff does not match its pin: %v", err)
	}
	checkout := t.TempDir()
	if _, err := stage.ConsumeRun(context.Background(), store, "mar-dev-bucket", filepath.Join(checkout, "input"), "abcdefghijklmnop"); err != nil {
		t.Fatalf("reviewer cannot consume the fixture snapshot: %v", err)
	}
	if err := stage.ExtractAndVerifyCheckout(context.Background(), reviewer.Codex, filepath.Join(checkout, "input", "checkout.tar.gz"), filepath.Join(checkout, "tree"), loaded.Manifest.HeadCommit); err != nil {
		t.Fatalf("fixture checkout does not verify at the recorded head: %v", err)
	}
}

func artifactByName(list []prepare.Artifact, name string) (prepare.Artifact, bool) {
	for _, item := range list {
		if item.Path == name {
			return item, true
		}
	}
	return prepare.Artifact{}, false
}

func TestFixturePrepareReportsResultPutFailure(t *testing.T) {
	memory, raw := useFixtureStorage(t)
	interrupted := errors.New("result write interrupted")
	store := &recordedAdmissionStore{admissionStore: &admissionStore{memStore: memStore{objects: memory.objects}}, failResult: interrupted}
	logs := captureStageLogs(t)
	out, err := FixturePrepare(t.Context(), raw, Host{Store: store, TokenRunner: diagnosticGitRunner(t)})
	if !errors.Is(err, interrupted) || out.Phase != "commit_result" {
		t.Fatalf("fixture result failure: outcome=%+v err=%v", out, err)
	}
	for _, message := range []string{"stage_failure", "prepare_failed_measurements"} {
		if log := onlyRecord(t, logs(), message); log["phase"] != "commit_result" {
			t.Fatalf("%s: %v", message, log)
		}
	}
}

func TestFixturePrepareFailuresAreStructuredPreparationFailures(t *testing.T) {
	for _, tc := range []struct {
		name, phase, message string
		setup                func(t *testing.T, store *memStore)
	}{
		{"stored input missing", "load_execution_input", "stored execution input could not be verified", func(t *testing.T, store *memStore) {
			delete(store.objects, "runs/abcdefghijklmnop/"+StoredInputPath)
		}},
		{"git unavailable", "init_fixture_repo", "fixture git init failed", func(t *testing.T, _ *memStore) {
			t.Setenv("PATH", t.TempDir())
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, raw := useFixtureStorage(t)
			tc.setup(t, store)
			records := captureStageLogs(t)
			out, err := FixturePrepare(context.Background(), raw, Host{Store: store})
			if err == nil || out.Status != "fixture-prepare_failed" || out.Stage != "fixture-prepare" || out.RunID != "abcdefghijklmnop" || out.Phase != tc.phase || out.Message != tc.message {
				t.Fatalf("outcome=%+v err=%v", out, err)
			}
			record := onlyRecord(t, records(), "stage_failure")
			if record["level"] != "ERROR" || record["stage"] != nil || record["phase"] != tc.phase || record["message"] != tc.message {
				t.Fatalf("stage_failure=%v", record)
			}
			timed := false
			for _, r := range records() {
				if r["msg"] == "stage_failure" && r["phase"] == tc.phase && r["level"] == "ERROR" && r["run_id"] == "abcdefghijklmnop" {
					timed = true
				}
			}
			if !timed {
				t.Fatalf("failed phase has no timing: %v", records())
			}
			if _, uploaded := store.objects["runs/abcdefghijklmnop/"+artifacts.PrepareResultPath]; uploaded {
				t.Fatal("failed preparation uploaded a run manifest")
			}
		})
	}
}

func TestFixtureReviewCommitsOneResultWithTiming(t *testing.T) {
	t.Setenv("ECS_CONTAINER_METADATA_URI_V4", "")
	store, raw := useFixtureStorage(t)
	if _, err := FixturePrepare(context.Background(), raw, Host{Store: store, TokenRunner: diagnosticGitRunner(t)}); err != nil {
		t.Fatal(err)
	}
	out, err := Review(context.Background(), []byte(`{"run_id":"abcdefghijklmnop","bucket":"mar-dev-bucket","provider":"codex","provider_attempt_id":"codexattempt0001","fixture":true}`), Host{Store: store})
	if err != nil || out.Status != StatusRecorded || out.Classification != "success" {
		t.Fatalf("outcome=%+v err=%v", out, err)
	}
	const prefix = "runs/abcdefghijklmnop/review/"
	const key = prefix + "codex/codex/codexattempt0001/result.json.gz"
	var keys []string
	for k := range store.objects {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	if len(keys) != 1 || keys[0] != key {
		t.Fatalf("Review objects = %q, want only %s", keys, key)
	}
	result := storedReviewResult(t, store, "abcdefghijklmnop", reviewer.Codex, "codexattempt0001")
	for _, name := range []string{"decode_request", "load_artifact_store", "download_run_manifest", "resolve_settings"} {
		var started, completed bool
		for _, event := range result.Measurements.Events {
			if event.Name != name {
				continue
			}
			started = started || event.Phase == "started"
			completed = completed || (event.Phase == "completed" && event.DurationMS != nil && *event.DurationMS >= 0 && event.Outcome == "success")
		}
		if !started || !completed {
			t.Errorf("Review result is missing the %s start or completion with duration", name)
		}
	}
	if result.Manifest.NativeOutput == nil || result.Manifest.NativeOutput.Path != "" {
		t.Fatalf("inline native output has a separate path: %+v", result.Manifest.NativeOutput)
	}
	t.Logf("one-reviewer fixture wrote %d object under %s: %s", len(keys), prefix, key)
}

type deadlineStore struct {
	*memStore
	remaining []time.Duration
}

func (s *deadlineStore) observe(ctx context.Context) {
	remaining := time.Duration(-1)
	if deadline, ok := ctx.Deadline(); ok {
		remaining = time.Until(deadline)
	}
	s.remaining = append(s.remaining, remaining)
}

func (s *deadlineStore) GetExact(ctx context.Context, bucket, key string, dest io.Writer, maxBytes int64) (int64, string, error) {
	s.observe(ctx)
	return s.memStore.GetExact(ctx, bucket, key, dest, maxBytes)
}

func (s *deadlineStore) GetVerified(ctx context.Context, bucket, key string, dest io.Writer, size int64, sha256hex string) error {
	s.observe(ctx)
	return s.memStore.GetVerified(ctx, bucket, key, dest, size, sha256hex)
}

func (s *deadlineStore) PutImmutable(ctx context.Context, bucket, key string, body io.Reader, size int64, sha256hex, contentType string) error {
	s.observe(ctx)
	return s.memStore.PutImmutable(ctx, bucket, key, body, size, sha256hex, contentType)
}

func TestFixturePrepareDeadlineLeavesTaskStartupMargin(t *testing.T) {
	store, raw := useFixtureStorage(t)
	bounded := &deadlineStore{memStore: store}
	if _, err := FixturePrepare(context.Background(), raw, Host{Store: bounded, TokenRunner: diagnosticGitRunner(t)}); err != nil {
		t.Fatal(err)
	}
	if len(bounded.remaining) == 0 {
		t.Fatal("fixture preparation made no store calls")
	}
	// Like Prepare, the stage deadline must fire before the 900 s task
	// timeout with at least 2 minutes left for Fargate startup and the
	// post-deadline evidence writes.
	for _, remaining := range bounded.remaining {
		if remaining <= 0 || remaining > 900*time.Second-2*time.Minute {
			t.Fatalf("fixture preparation store call had remaining deadline %v", remaining)
		}
	}
}
