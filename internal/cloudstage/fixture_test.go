package cloudstage

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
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
	if _, err := initFixtureRepoWithRunner(ctx, t.TempDir(), githubcli.Run); err == nil {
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

func initFixtureRepo(ctx context.Context, root string) (string, error) {
	return initFixtureRepoWithRunner(ctx, root, githubcli.Run)
}

func artifactByName(artifacts []prepare.Artifact, path string) (prepare.Artifact, bool) {
	for _, artifact := range artifacts {
		if artifact.Path == path {
			return artifact, true
		}
	}
	return prepare.Artifact{}, false
}

func TestFixtureReviewCommitsOneResultWithTiming(t *testing.T) {
	t.Setenv("ECS_CONTAINER_METADATA_URI_V4", "")
	store := hostedSnapshot(t)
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
