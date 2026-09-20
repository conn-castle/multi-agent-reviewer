package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

func TestCloudStageExecutableSeparatesJSONLogsAndOutcome(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "reviewer")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, out)
	}
	cmd := exec.Command(bin, "cloud-stage", "review")
	cmd.Env = append(os.Environ(), `MAR_CLOUD_REQUEST={"run_id":"abcdefghijklmnop"}`)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err == nil {
		t.Fatal("invalid request succeeded")
	}
	var outcome map[string]any
	if json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &outcome) != nil || outcome["status"] != "review_failed" {
		t.Fatalf("outcome stdout polluted: %s", stdout.String())
	}
	found := false
	for _, line := range bytes.Split(stderr.Bytes(), []byte("\n")) {
		var record struct {
			Message string `json:"msg"`
			Event   struct {
				RunID   string `json:"run_id"`
				Stage   string `json:"stage"`
				Name    string `json:"name"`
				Outcome string `json:"outcome"`
			} `json:"event"`
		}
		if json.Unmarshal(line, &record) == nil && record.Message == "stage_timing" && record.Event.Name == "decode_request" && record.Event.Outcome == "failed" {
			if record.Event.RunID != "abcdefghijklmnop" || record.Event.Stage != "review" {
				t.Fatal("lost log correlation")
			}
			found = true
		}
	}
	if !found {
		t.Fatalf("production stderr lacks structured timing: %s", stderr.String())
	}
}

func TestClaudeSetupTokenReadsSubmittedLineWithoutEOF(t *testing.T) {
	r, w := io.Pipe()
	defer r.Close()
	defer w.Close()
	go func() { _, _ = w.Write([]byte("synthetic-token\n")) }()
	done := make(chan error, 1)
	go func() {
		token, err := readClaudeSetupToken(r)
		if err == nil && token != "synthetic-token" {
			err = errors.New("wrong token")
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("submitted line required EOF")
	}
}

func TestClaudeSetupTokenRejectsEmptyAndOversizedInput(t *testing.T) {
	for _, input := range []string{"", "\n", strings.Repeat("x", 4097) + "\n"} {
		if _, err := readClaudeSetupToken(strings.NewReader(input)); err == nil {
			t.Fatal("invalid token input accepted")
		}
	}
}

func TestParseDemoOptionsDistinguishesUnsetAndEmptyProviders(t *testing.T) {
	unset, err := parseDemoOptions(nil)
	if err != nil {
		t.Fatal(err)
	}
	if unset.Providers != nil {
		t.Fatalf("unset providers=%v", unset.Providers)
	}

	empty, err := parseDemoOptions([]string{"--providers", ""})
	if err != nil {
		t.Fatal(err)
	}
	if len(empty.Providers) != 1 || empty.Providers[0] != "" {
		t.Fatalf("explicit empty providers=%v", empty.Providers)
	}
}

func TestParseDemoOptionsRejectsConflictingModes(t *testing.T) {
	_, err := parseDemoOptions([]string{
		"--providers", "",
		"--short-timeout-provider", "grok",
		"--timeout", "8s",
	})
	if err == nil {
		t.Fatal("explicit provider selection was combined with short-timeout mode")
	}
}

func TestParseReviewPROptionsRequiresRepoPRBucket(t *testing.T) {
	if _, err := parseReviewPROptions(nil); err == nil {
		t.Fatal("missing flags were accepted")
	}
	if _, err := parseReviewPROptions([]string{"--repo", "acme/widget", "--pr", "1"}); err == nil {
		t.Fatal("missing bucket was accepted")
	}
	got, err := parseReviewPROptions([]string{"--repo", "acme/widget", "--pr", "12", "--bucket", "mar-dev", "--providers", "codex,grok"})
	if err != nil {
		t.Fatal(err)
	}
	if got.Repository != "acme/widget" || got.PullNumber != 12 || got.Bucket != "mar-dev" {
		t.Fatalf("%+v", got)
	}
	if strings.Join(got.Providers, ",") != "codex,grok" {
		t.Fatalf("providers=%v", got.Providers)
	}
}

func TestParseFinalizeRequiresInput(t *testing.T) {
	if code := runFinalize(nil); code != 2 {
		t.Fatalf("missing input exit=%d", code)
	}
}

func TestRunCloudStageRequiresCommandAndRequest(t *testing.T) {
	if code := runCloudStage(nil); code != 2 {
		t.Fatalf("missing command exit=%d", code)
	}
	t.Setenv("MAR_CLOUD_REQUEST", "")
	if code := runCloudStage([]string{"prepare"}); code != 2 {
		t.Fatalf("missing request exit=%d", code)
	}
	t.Setenv("MAR_CLOUD_REQUEST", `{"run_id":"abcdefghijklmnop"}`)
	if code := runCloudStage([]string{"auth"}); code != 1 {
		t.Fatalf("invalid auth request exit=%d", code)
	}
	if code := runCloudStage([]string{"fixture-prepare"}); code != 1 {
		t.Fatalf("invalid fixture request exit=%d", code)
	}
	if code := runCloudStage([]string{"unknown-stage"}); code != 2 {
		t.Fatalf("unknown command exit=%d", code)
	}
}

func TestGitHubRepositoryIDUsesCanonicalIdentity(t *testing.T) {
	id, err := githubRepositoryID(context.Background(), "acme", "widget", func(_ context.Context, path string) (int, []byte, error) {
		if path != "repos/acme/widget" {
			t.Fatalf("path=%s", path)
		}
		return 200, []byte(`{"id":42,"full_name":"Acme/Widget"}`), nil
	})
	if err != nil || id != 42 {
		t.Fatalf("id=%d err=%v", id, err)
	}
	if _, err := githubRepositoryID(context.Background(), "acme", "widget", func(context.Context, string) (int, []byte, error) {
		return 404, nil, errors.New("missing")
	}); err == nil || !strings.Contains(err.Error(), "not accessible") {
		t.Fatalf("missing repo: %v", err)
	}
}

func TestHostedAuthProviderUsesCanonicalID(t *testing.T) {
	got, err := hostedAuthProvider(" " + reviewer.Claude + " ")
	if err != nil || got != reviewer.Claude {
		t.Fatalf("got=%q err=%v", got, err)
	}
	if _, err := hostedAuthProvider(""); err == nil {
		t.Fatal("empty provider was accepted")
	}
	if _, err := hostedAuthProvider("not-a-provider"); err == nil {
		t.Fatal("unknown provider was accepted")
	}
}

func TestWriteStatusKeepsSafeNativeProcessMetadata(t *testing.T) {
	path := filepath.Join(t.TempDir(), "status.json")
	exitCode := 2
	writeStatus(path, "review", &reviewer.Error{
		Provider:       reviewer.Codex,
		Classification: reviewer.NativeFailed,
		Phase:          "exec-review",
		Message:        "native process exited nonzero",
		ExitCode:       &exitCode,
		Signal:         "killed",
	})
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var status reviewStatus
	if err := json.Unmarshal(raw, &status); err != nil {
		t.Fatal(err)
	}
	if status.ExitCode == nil || *status.ExitCode != 2 || status.Signal != "killed" {
		t.Fatalf("status metadata=%+v", status)
	}
}

func TestWriteStatusUsesSuppliedPhaseForUnclassifiedErrors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "status.json")
	writeStatus(path, "normalize", errors.New("unclassified failure"))
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var status reviewStatus
	if err := json.Unmarshal(raw, &status); err != nil {
		t.Fatal(err)
	}
	if status.Phase != "normalize" || status.Message != "normalize failed" {
		t.Fatalf("unexpected status=%+v", status)
	}
}

func TestStatusWriteFailureIsVisibleWithoutLeakingPrimaryError(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	previous := os.Stderr
	os.Stderr = w
	defer func() { os.Stderr = previous; r.Close(); w.Close() }()
	writeStatus(filepath.Join(t.TempDir(), "missing", "status.json"), "review", errors.New("private raw payload"))
	w.Close()
	body, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "status could not be written") || strings.Contains(string(body), "private raw payload") {
		t.Fatalf("unsafe or missing status failure: %s", body)
	}
}
