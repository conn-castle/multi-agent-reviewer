package demo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/containerrun"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

func TestFixtureIdentityAndIsolation(t *testing.T) {
	root := repoRoot(t)
	runDir := t.TempDir()
	first, err := materializeFixture(runDir, filepath.Join(root, "fixtures"))
	if err != nil {
		t.Fatal(err)
	}
	if first.BaseCommit == first.HeadCommit || first.BaseTree == first.HeadTree {
		t.Fatal("base and head must differ")
	}
	repeatDir := t.TempDir()
	second, err := materializeFixture(repeatDir, filepath.Join(root, "fixtures"))
	if err != nil {
		t.Fatal(err)
	}
	if first.BaseCommit != second.BaseCommit || first.HeadCommit != second.HeadCommit || first.HeadTree != second.HeadTree {
		t.Fatal("fixture commits are not reproducible")
	}

	a := filepath.Join(runDir, "a")
	b := filepath.Join(runDir, "b")
	if err := cloneCheckout(runDir, first.RepoDir, a); err != nil {
		t.Fatal(err)
	}
	if err := cloneCheckout(runDir, first.RepoDir, b); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(a, "mutated.txt"), []byte("sidecar write"), 0o644); err != nil {
		t.Fatal(err)
	}
	statusA, err := checkoutIntegrity(runDir, a, first.HeadCommit, first.HeadTree)
	if err != nil || statusA != "mutated" {
		t.Fatalf("mutated checkout integrity=%s err=%v", statusA, err)
	}
	statusB, err := checkoutIntegrity(runDir, b, first.HeadCommit, first.HeadTree)
	if err != nil || statusB != "clean" {
		t.Fatalf("sibling integrity=%s err=%v", statusB, err)
	}
	statusOrigin, err := checkoutIntegrity(runDir, first.RepoDir, first.HeadCommit, first.HeadTree)
	if err != nil || statusOrigin != "clean" {
		t.Fatalf("origin integrity=%s err=%v", statusOrigin, err)
	}
	blob, err := gitOutput(runDir, a, "rev-parse", "HEAD:README.md")
	if err != nil {
		t.Fatal(err)
	}
	originObject := filepath.Join(first.RepoDir, ".git", "objects", blob[:2], blob[2:])
	cloneObject := filepath.Join(a, ".git", "objects", blob[:2], blob[2:])
	wantObject, err := os.ReadFile(originObject)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(cloneObject); err != nil {
		t.Fatalf("clone loose object is absent, isolation is untested: %v", err)
	}
	if err := os.WriteFile(cloneObject, []byte("corrupt clone object"), 0o600); err != nil {
		t.Fatal(err)
	}
	gotObject, err := os.ReadFile(originObject)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotObject) != string(wantObject) {
		t.Fatal("provider checkout shares mutable git objects with the fixture source")
	}

	exclude := filepath.Join(b, ".git", "info", "exclude")
	if err := os.MkdirAll(filepath.Dir(exclude), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(exclude, []byte("ignored-artifact\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(b, "ignored-artifact"), []byte("native write"), 0o644); err != nil {
		t.Fatal(err)
	}
	statusIgnored, err := checkoutIntegrity(runDir, b, first.HeadCommit, first.HeadTree)
	if err != nil || statusIgnored != "mutated" {
		t.Fatalf("ignored artifact integrity=%s err=%v", statusIgnored, err)
	}
}

func TestSelectedProviders(t *testing.T) {
	all, err := selectedProviders(nil, "")
	if err != nil || strings.Join(all, ",") != "codex,claude,antigravity,grok" {
		t.Fatalf("default providers=%v err=%v", all, err)
	}
	selected, err := selectedProviders([]string{"codex", " antigravity ", "grok"}, "")
	if err != nil || strings.Join(selected, ",") != "codex,antigravity,grok" {
		t.Fatalf("selected providers=%v err=%v", selected, err)
	}
	for name, requested := range map[string][]string{
		"empty":     {"codex", ""},
		"unknown":   {"codex", "other"},
		"duplicate": {"codex", "codex"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := selectedProviders(requested, ""); err == nil {
				t.Fatalf("selection %v was accepted", requested)
			}
		})
	}
	if _, err := selectedProviders([]string{"codex"}, "grok"); err == nil {
		t.Fatal("ordinary and short-timeout selections were combined")
	}
}

func TestExpectedFindingsAreNotInReviewerCheckout(t *testing.T) {
	root := repoRoot(t)
	runDir := t.TempDir()
	fixture, err := materializeFixture(runDir, filepath.Join(root, "fixtures"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(fixture.RepoDir, "expected-findings.md")); !os.IsNotExist(err) {
		t.Fatal("expected findings were copied into the fixture repository")
	}
}

func TestManifestOmitsStreamsAndRecordsSafeFields(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "manifest.json")
	manifest := Manifest{
		Provider:          reviewer.Codex,
		Outcome:           "failed",
		BaseCommit:        "aaa",
		HeadCommit:        "bbb",
		CheckoutDigest:    "tree",
		Model:             "gpt-5.6-luna",
		Reasoning:         "high",
		StartedAt:         time.Now().UTC().Format(time.RFC3339),
		CompletedAt:       time.Now().UTC().Format(time.RFC3339),
		Elapsed:           "1s",
		Termination:       string(reviewer.NativeFailed),
		CheckoutIntegrity: "clean",
	}
	exitCode := 2
	manifest.NativeExitCode = &exitCode
	recordFailure(&manifest, &reviewer.Error{Provider: reviewer.Codex, Classification: reviewer.NativeFailed, Phase: "process", Message: "native process exited nonzero"})
	if err := writeManifest(path, manifest); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "stdout") || strings.Contains(string(raw), "stderr") || strings.Contains(string(raw), "sk-") {
		t.Fatalf("unsafe manifest: %s", raw)
	}
	var got Manifest
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.Termination != string(reviewer.NativeFailed) || got.Outcome != "failed" {
		t.Fatalf("%+v", got)
	}
	if got.NativeExitCode == nil || *got.NativeExitCode != 2 {
		t.Fatalf("native exit code=%v", got.NativeExitCode)
	}
	if got.FailurePhase != "process" || !strings.Contains(got.Failure, "native process exited nonzero") {
		t.Fatalf("failure phase=%q failure=%q", got.FailurePhase, got.Failure)
	}
}

func TestFinalizeProviderFailsOnMutatedCheckout(t *testing.T) {
	root := repoRoot(t)
	runDir := t.TempDir()
	fixture, err := materializeFixture(runDir, filepath.Join(root, "fixtures"))
	if err != nil {
		t.Fatal(err)
	}
	checkout := filepath.Join(runDir, "providers", reviewer.Codex, "checkout")
	if err := cloneCheckout(runDir, fixture.RepoDir, checkout); err != nil {
		t.Fatal(err)
	}
	outputDir := filepath.Join(runDir, "providers", reviewer.Codex, "output")
	if err := os.MkdirAll(outputDir, 0o755); err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(outputDir, "native-output")
	if err := os.WriteFile(output, []byte("useful native review\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(checkout, "mutated.txt"), []byte("write"), 0o644); err != nil {
		t.Fatal(err)
	}
	result := providerResult{
		Provider: reviewer.Codex,
		Output:   output,
		Manifest: Manifest{Provider: reviewer.Codex},
	}
	printer := &statePrinter{}
	finalizeProvider(context.Background(), runDir, checkout, fixture, timeNow(), false, &result, printer)
	if reviewer.Classify(result.Err) == reviewer.Success || result.Manifest.Outcome == "success" {
		t.Fatalf("mutated checkout was labelled success: %+v err=%v", result.Manifest, result.Err)
	}
	if result.Manifest.CheckoutIntegrity != "mutated" {
		t.Fatalf("integrity=%s", result.Manifest.CheckoutIntegrity)
	}
	if result.Manifest.ArtifactRelativePath == "" {
		t.Fatal("accepted native output was not preserved")
	}
	if err := writeComparison(runDir, []providerResult{result}); err != nil {
		t.Fatal(err)
	}
	comparison, err := os.ReadFile(filepath.Join(runDir, "comparison.md"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(comparison), "useful native review") {
		t.Fatal("failed provider body was included in comparison")
	}
	info, err := os.Stat(filepath.Join(runDir, "comparison.md"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("comparison mode=%o", info.Mode().Perm())
	}
}

func TestRunProviderReportsOutputDirectoryFailure(t *testing.T) {
	root := repoRoot(t)
	runDir := t.TempDir()
	fixture, err := materializeFixture(runDir, filepath.Join(root, "fixtures"))
	if err != nil {
		t.Fatal(err)
	}
	provider := reviewer.Codex
	base := filepath.Join(runDir, "providers", provider)
	if err := os.MkdirAll(base, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "output"), []byte("not a directory"), 0o644); err != nil {
		t.Fatal(err)
	}
	result := runProvider(context.Background(), root, runDir, "test-run", fixture, provider, false, &statePrinter{})
	if reviewer.Classify(result.Err) != reviewer.LaunchFailed {
		t.Fatalf("class=%s err=%v", reviewer.Classify(result.Err), result.Err)
	}
}

func TestRunReturnsWhenDockerBlocks(t *testing.T) {
	t.Setenv("PATH", blockingDockerDir(t)+string(os.PathListSeparator)+os.Getenv("PATH"))
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	started := time.Now()
	result, err := Run(ctx, Options{
		RepoRoot:  repoRoot(t),
		Providers: []string{reviewer.Codex},
		Timeout:   time.Second,
	})
	if result.RunDir != "" {
		t.Cleanup(func() { _ = os.RemoveAll(result.RunDir) })
	}
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("Run blocked for %s", elapsed)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err=%v", err)
	}
}

func TestRunProviderClassifiesCancelledSecretProjection(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not available")
	}
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "docker"), 0o755); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(root, "docker", "antigravity-project-secret.py")
	if err := os.WriteFile(script, []byte("import time\ntime.sleep(60)\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(containerrun.AuthPath(root, reviewer.Antigravity), 0o700); err != nil {
		t.Fatal(err)
	}
	runDir := t.TempDir()
	fixture, err := materializeFixture(runDir, filepath.Join(repoRoot(t), "fixtures"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	result := runProvider(ctx, root, runDir, "secret-cancel", fixture, reviewer.Antigravity, false, &statePrinter{})
	if reviewer.Classify(result.Err) != reviewer.TimedOut {
		t.Fatalf("class=%s err=%v", reviewer.Classify(result.Err), result.Err)
	}
}

func blockingDockerDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "docker")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexec sleep 60\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestWriteManifestErrorFailsAttempt(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "manifest.json")
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatal(err)
	}
	err := writeManifest(path, Manifest{Provider: reviewer.Codex, Outcome: "success"})
	if err == nil {
		t.Fatal("writeManifest must fail when the path is a directory")
	}
}

func TestCancellationProofFailsOnInspectError(t *testing.T) {
	mockDockerScript := `#!/bin/sh
cmd="$1"
shift
case "$cmd" in
  build)
    exit 0
    ;;
  run)
    echo "cancellation-test-container"
    exit 0
    ;;
  wait)
    exec sleep 60
    ;;
  inspect)
    for arg in "$@"; do
      if [ "$arg" = "{{.State.Pid}}" ]; then
        echo "999999"
        exit 0
      fi
    done
    echo "Cannot connect to the Docker daemon at unix:///var/run/docker.sock" >&2
    exit 1
    ;;
  top)
    echo "PID"
    echo "999999"
    exit 0
    ;;
  stop|kill|rm)
    exit 0
    ;;
  *)
    exit 0
    ;;
esac
`
	dir := t.TempDir()
	path := filepath.Join(dir, "docker")
	if err := os.WriteFile(path, []byte(mockDockerScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(logctx.NewJSONLogger(&logs))
	t.Cleanup(func() { slog.SetDefault(previous) })
	result, err := run(ctx, Options{
		RepoRoot:             cancellationRepoRoot(t),
		ShortTimeoutProvider: reviewer.Codex,
		Timeout:              100 * time.Millisecond,
	}, prebuiltImages)
	if result.RunDir != "" {
		t.Cleanup(func() { _ = os.RemoveAll(result.RunDir) })
	}
	if !result.Failed {
		t.Fatal("expected cancellation proof to fail on Docker inspect error")
	}
	if result.ShortProof == nil {
		t.Fatal("expected ShortProof to be populated")
	}
	if result.ShortProof.ContainerAbsent {
		t.Fatal("expected ContainerAbsent to be false on inspect error")
	}
	if err == nil || !strings.Contains(err.Error(), "cancellation proof failed") {
		t.Fatalf("expected cancellation proof failure error, got: %v", err)
	}
	// The completed run logs its failure once, with the failed provider; the
	// caller must not log it again.
	if !result.Completed || result.RunID == "" {
		t.Fatalf("completed=%t run_id=%q", result.Completed, result.RunID)
	}
	record := demoRecord(t, &logs, "demo_native_completed")
	if record["level"] != "ERROR" || record["run_id"] != result.RunID || record["failed"] != true || fmt.Sprint(record["failed_providers"]) != "[codex]" ||
		!strings.HasPrefix(record["detail"].(string), "cancellation proof failed") {
		t.Fatalf("record=%v", record)
	}
	if provider := demoRecord(t, &logs, "demo_native_provider_completed"); provider["run_id"] != result.RunID || provider["provider"] != reviewer.Codex {
		t.Fatalf("provider record=%v", provider)
	}
}

func demoRecord(t *testing.T, logs *bytes.Buffer, msg string) map[string]any {
	t.Helper()
	for _, line := range bytes.Split(logs.Bytes(), []byte("\n")) {
		var record map[string]any
		if json.Unmarshal(line, &record) == nil && record["msg"] == msg {
			return record
		}
	}
	t.Fatalf("no %s record in %s", msg, logs.String())
	return nil
}

func TestCancellationProofSucceedsOnExplicitAbsent(t *testing.T) {
	mockDockerScript := `#!/bin/sh
cmd="$1"
shift
case "$cmd" in
  build)
    exit 0
    ;;
  run)
    echo "cancellation-test-container"
    exit 0
    ;;
  wait)
    : > "$(dirname "$0")/wait-ready"
    exec sleep 60
    ;;
  inspect)
    for arg in "$@"; do
      if [ "$arg" = "{{.State.Pid}}" ]; then
        echo "999999"
        exit 0
      fi
    done
    echo "Error: No such container: cancellation-test-container" >&2
    exit 1
    ;;
  top)
    echo "PID"
    echo "999999"
    exit 0
    ;;
  stop|kill|rm)
    exit 0
    ;;
  *)
    exit 0
    ;;
esac
`
	dir := t.TempDir()
	path := filepath.Join(dir, "docker")
	if err := os.WriteFile(path, []byte(mockDockerScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// Cancel after the fake container has launched, not during setup on a busy
	// race-test worker. The assertion still requires captured process evidence.
	go func() {
		ticker := time.NewTicker(10 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if _, err := os.Stat(filepath.Join(dir, "wait-ready")); err == nil {
					cancel()
					return
				}
			}
		}
	}()

	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(logctx.NewJSONLogger(&logs))
	t.Cleanup(func() { slog.SetDefault(previous) })
	result, err := run(ctx, Options{
		RepoRoot:             cancellationRepoRoot(t),
		ShortTimeoutProvider: reviewer.Codex,
		Timeout:              10 * time.Second,
	}, prebuiltImages)
	if result.RunDir != "" {
		t.Cleanup(func() { _ = os.RemoveAll(result.RunDir) })
	}
	if result.Failed {
		t.Fatalf("expected cancellation proof to succeed, got failed with err: %v", err)
	}
	if result.ShortProof == nil {
		t.Fatal("expected ShortProof to be populated")
	}
	if !result.ShortProof.ContainerAbsent {
		t.Fatal("expected ContainerAbsent to be true when container is absent")
	}
	if !result.ShortProof.HostProcessesGone {
		t.Fatal("expected HostProcessesGone to be true")
	}
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// The expected timeout of the short-timeout provider is not a run failure,
	// and its own record is not a warning either.
	if record := demoRecord(t, &logs, "demo_native_completed"); record["level"] != "INFO" || record["run_id"] != result.RunID || record["failed"] != false || fmt.Sprint(record["failed_providers"]) != "[]" {
		t.Fatalf("record=%v", record)
	}
	if record := demoRecord(t, &logs, "demo_native_provider_completed"); record["level"] != "INFO" || record["provider"] != reviewer.Codex ||
		record["expected_timeout"] != true || record["classification"] != string(reviewer.Cancelled) {
		t.Fatalf("provider record=%v", record)
	}
}

// Cancellation tests fake Docker and must not depend on developer auth state.
func cancellationRepoRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	if err := os.Symlink(filepath.Join(repoRoot(t), "fixtures"), filepath.Join(root, "fixtures")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, ".mar-auth", "codex"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".mar-auth", "codex", "auth.json"), []byte(`{"auth_mode":"test"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return root
}

func repoRoot(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Clean(filepath.Join(wd, "../.."))
}

// These cancellation/outcome fixtures start after image preparation. Actual
// native acquisition and daemon transport are qualified by install/cloudstage.
func prebuiltImages(context.Context, string, string, []string) error { return nil }
