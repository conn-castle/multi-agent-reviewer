package demo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// statusDocker fakes a provider container that writes status (when non-empty)
// and, optionally, native output into its /output mount, then exits with code.
func statusDocker(t *testing.T, status, code string, output bool) {
	t.Helper()
	dir := t.TempDir()
	if status != "" {
		if err := os.WriteFile(filepath.Join(dir, "status.json"), []byte(status), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeOutput := ""
	if output {
		writeOutput = `    echo "useful native review" > "$out/native-output"` + "\n"
	}
	script := `#!/bin/sh
cmd="$1"
shift
case "$cmd" in
  run)
    for arg in "$@"; do
      case "$arg" in *:/output) out="${arg%:/output}" ;; esac
    done
    if [ -f "$(dirname "$0")/status.json" ]; then cp "$(dirname "$0")/status.json" "$out/status.json"; fi
` + writeOutput + `    echo container-id
    ;;
  wait)
    echo ` + code + `
    ;;
  inspect)
    for arg in "$@"; do
      if [ "$arg" = "-f" ]; then exit 1; fi
    done
    echo "Error: No such container: $1" >&2
    exit 1
    ;;
  *)
    exit 0
    ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("MAR_CLAUDE_SETUP_TOKEN_FILE", "")
}

// providerRun runs one demo provider against a fresh fixture checkout. The
// provider's progress lines go to printed; its structured records to logs.
type providerRunOutput struct {
	printed bytes.Buffer
	logs    bytes.Buffer
}

func (o *providerRunOutput) record(t *testing.T, msg string) map[string]any {
	t.Helper()
	for _, line := range bytes.Split(o.logs.Bytes(), []byte("\n")) {
		var record map[string]any
		if json.Unmarshal(line, &record) == nil && record["msg"] == msg {
			return record
		}
	}
	t.Fatalf("no %s record in %s", msg, o.logs.String())
	return nil
}

func providerRun(t *testing.T, provider string) (providerResult, Manifest, *providerRunOutput) {
	t.Helper()
	root := cancellationRepoRoot(t)
	if provider == reviewer.Claude {
		auth := filepath.Join(root, ".mar-auth", "claude")
		if err := os.MkdirAll(auth, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(auth, ".credentials.json"), []byte(`{"claudeAiOauth":{}}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	runDir := t.TempDir()
	fixture, err := materializeFixture(runDir, filepath.Join(root, "fixtures"))
	if err != nil {
		t.Fatal(err)
	}
	if err := cloneCheckout(runDir, fixture.RepoDir, filepath.Join(runDir, "providers", provider, "checkout")); err != nil {
		t.Fatal(err)
	}
	output := &providerRunOutput{}
	previous := slog.Default()
	slog.SetDefault(logctx.NewJSONLogger(&output.logs))
	t.Cleanup(func() { slog.SetDefault(previous) })
	result := runProvider(context.Background(), root, runDir, "provider-test", fixture, provider, false, &statePrinter{w: &output.printed})
	raw, err := os.ReadFile(filepath.Join(runDir, "providers", provider, "output", "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var manifest Manifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatal(err)
	}
	return result, manifest, output
}

func TestRunProviderRejectsUnrecognizedStatusClassification(t *testing.T) {
	statusDocker(t, `{"classification":"bogus","phase":"review"}`, "1", false)
	result, manifest, _ := providerRun(t, reviewer.Codex)
	if reviewer.Classify(result.Err) != reviewer.InvalidOutput || manifest.Termination != string(reviewer.InvalidOutput) {
		t.Fatalf("class=%s termination=%s err=%v", reviewer.Classify(result.Err), manifest.Termination, result.Err)
	}
	if manifest.FailurePhase != "status" || !strings.Contains(manifest.Failure, "unrecognized classification") {
		t.Fatalf("failure phase=%q failure=%q", manifest.FailurePhase, manifest.Failure)
	}
}

func TestRunProviderRecordsStatusFailureDetailAndProcessMetadata(t *testing.T) {
	statusDocker(t, `{"classification":"authentication_required","phase":"process","message":"subscription authentication is required","exit_code":1,"signal":"terminated"}`, "1", false)
	result, manifest, output := providerRun(t, reviewer.Codex)
	var nativeErr *reviewer.Error
	if !errors.As(result.Err, &nativeErr) || nativeErr.Classification != reviewer.AuthenticationRequired {
		t.Fatalf("err=%v", result.Err)
	}
	if manifest.NativeExitCode == nil || *manifest.NativeExitCode != 1 || manifest.NativeSignal != "terminated" {
		t.Fatalf("process metadata=%v %q", manifest.NativeExitCode, manifest.NativeSignal)
	}
	if manifest.FailurePhase != "process" || !strings.Contains(manifest.Failure, "subscription authentication is required") {
		t.Fatalf("failure phase=%q failure=%q", manifest.FailurePhase, manifest.Failure)
	}
	// The progress line names the failing phase.
	if !strings.Contains(output.printed.String(), "authentication_required") || !strings.Contains(output.printed.String(), "phase=process") {
		t.Fatalf("printed=%q", output.printed.String())
	}
	// One structured record per provider carries its own failure.
	record := output.record(t, "demo_native_provider_completed")
	for key, want := range map[string]any{
		"level": "WARN", "run_id": "provider-test", "provider": reviewer.Codex, "classification": "authentication_required",
		"phase": "process", "detail": manifest.Failure, "exit_code": float64(1), "signal": "terminated", "checkout_integrity": "clean",
	} {
		if record[key] != want {
			t.Fatalf("%s=%v want %v: %v", key, record[key], want, record)
		}
	}
	if record["container"] != result.Container || record["elapsed_ms"] == nil {
		t.Fatalf("record=%v", record)
	}
}

func TestRunProviderRecordsClaudeReviewIntensity(t *testing.T) {
	statusDocker(t, `{"classification":"success"}`, "0", true)
	result, manifest, output := providerRun(t, reviewer.Claude)
	if result.Err != nil || manifest.Outcome != "success" {
		t.Fatalf("err=%v manifest=%+v", result.Err, manifest)
	}
	if record := output.record(t, "demo_native_provider_completed"); record["level"] != "INFO" || record["run_id"] != "provider-test" || record["classification"] != "success" || record["detail"] != nil {
		t.Fatalf("record=%v", record)
	}
	if manifest.ReviewIntensity == "" || manifest.ReviewIntensity != result.Manifest.ReviewIntensity {
		t.Fatalf("review intensity=%q", manifest.ReviewIntensity)
	}
	if manifest.Failure != "" || manifest.FailurePhase != "" {
		t.Fatalf("success recorded a failure: %+v", manifest)
	}
}

func TestGitFailureRetainsOutputOutsideTheError(t *testing.T) {
	logDir := t.TempDir()
	_, err := gitOutput(logDir, t.TempDir(), "rev-parse", "--verify", "refs/heads/mar-missing-fixture-ref")
	if err == nil {
		t.Fatal("missing ref resolved")
	}
	match := regexp.MustCompile(`^git rev-parse failed \(exit (\d+)\); see (.+)$`).FindStringSubmatch(err.Error())
	if match == nil || match[1] == "0" || filepath.Dir(match[2]) != logDir {
		t.Fatalf("err=%v", err)
	}
	if reviewer.FailureMessage(err) != err.Error() {
		t.Fatalf("git failure is not MAR-authored: %q", reviewer.FailureMessage(err))
	}
	body, readErr := os.ReadFile(match[2])
	if readErr != nil || !strings.Contains(string(body), "fatal:") || strings.Contains(err.Error(), "fatal:") {
		t.Fatalf("git log=%q err=%v", body, readErr)
	}
	if info, _ := os.Stat(match[2]); info.Mode().Perm() != 0o600 {
		t.Fatalf("git log mode=%o", info.Mode().Perm())
	}
}

// A provider failure stays the run's reported failure when the comparison
// cannot be written afterwards; the record says separately that the
// comparison is missing.
func TestRunKeepsFirstProviderFailureWhenComparisonWriteFails(t *testing.T) {
	dir := t.TempDir()
	status := `{"classification":"authentication_required","phase":"process","message":"subscription authentication is required"}`
	if err := os.WriteFile(filepath.Join(dir, "status.json"), []byte(status), 0o600); err != nil {
		t.Fatal(err)
	}
	// The container also turns the run's comparison.md path into a directory,
	// so the later comparison write fails.
	script := `#!/bin/sh
cmd="$1"
shift
case "$cmd" in
  run)
    for arg in "$@"; do
      case "$arg" in *:/output) out="${arg%:/output}" ;; esac
    done
    cp "$(dirname "$0")/status.json" "$out/status.json"
    mkdir -p "$out/../../../comparison.md"
    echo container-id
    ;;
  wait)
    echo 1
    ;;
  inspect)
    echo "Error: No such container: $1" >&2
    exit 1
    ;;
  *)
    exit 0
    ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("MAR_CLAUDE_SETUP_TOKEN_FILE", "")
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(logctx.NewJSONLogger(&logs))
	t.Cleanup(func() { slog.SetDefault(previous) })

	result, err := run(context.Background(), Options{RepoRoot: cancellationRepoRoot(t), Providers: []string{reviewer.Codex}}, prebuiltImages)
	if !result.Failed || !result.Completed || err == nil {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	var providerErr *reviewer.Error
	if !errors.As(err, &providerErr) || providerErr.Classification != reviewer.AuthenticationRequired {
		t.Fatalf("provider failure was replaced: %v", err)
	}
	if !strings.Contains(err.Error(), "provider comparison could not be written") {
		t.Fatalf("comparison failure was dropped: %v", err)
	}
	record := demoRecord(t, &logs, "demo_native_completed")
	if record["level"] != "ERROR" || record["comparison_written"] != false || record["classification"] != "authentication_required" ||
		!strings.Contains(record["detail"].(string), "subscription authentication is required") {
		t.Fatalf("record=%v", record)
	}
}
