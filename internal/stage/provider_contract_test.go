package stage

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// Only the external services are fixtures: native processes run for real and
// the artifact sink checks bytes, size, digest, and immutable object identity.
type contractStore struct {
	failUploadStore
	objects map[string][]byte
}

func (s *contractStore) PutImmutable(_ context.Context, _, key string, r io.Reader, size int64, sum, _ string) error {
	body, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	actualSize, actualSum := artifacts.HashBytes(body)
	if size != actualSize || sum != actualSum {
		return errors.New("artifact identity does not match bytes")
	}
	if _, exists := s.objects[key]; exists {
		return artifacts.ErrAlreadyExists
	}
	s.objects[key] = body
	return nil
}

type contractNativeRunner struct{ behavior string }

func (r contractNativeRunner) Run(ctx context.Context, spec reviewer.ProcessSpec) (reviewer.ProcessResult, error) {
	spec.ExtraEnv = append(spec.ExtraEnv, reviewer.EnvAssignment{Name: "REVIEW_FAKE_BEHAVIOR", Value: r.behavior})
	return (reviewer.NativeRunner{}).Run(ctx, spec)
}

func TestFourProvidersShareRequestAndCompletionContract(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "native-fixture")
	if out, err := exec.Command("go", "build", "-o", bin, "../reviewer/testdata/fakecli").CombinedOutput(); err != nil {
		t.Fatalf("build native fixture: %v: %s", err, out)
	}
	for _, provider := range []string{reviewer.Codex, reviewer.Claude, reviewer.Antigravity, reviewer.Grok} {
		for _, tc := range []struct {
			behavior string
			class    reviewer.Classification
		}{
			{"prose", reviewer.Success}, {"empty", reviewer.InvalidOutput},
			{"auth", reviewer.AuthenticationRequired}, {"credential", reviewer.CredentialDetected},
		} {
			t.Run(provider+"/"+tc.behavior, func(t *testing.T) {
				req, cfg := nativeContractRequest(t, provider)
				cfg.Binary = bin
				cfg.Runner = contractNativeRunner{tc.behavior}
				adapter, err := reviewer.Lookup(provider, cfg)
				if err != nil {
					t.Fatal(err)
				}
				reviewErr := adapter.Review(context.Background(), req)
				if reviewer.Classify(reviewErr) != tc.class {
					t.Fatalf("review: %v", reviewErr)
				}
				if reviewErr != nil {
					var failure *reviewer.Error
					if !errors.As(reviewErr, &failure) || failure.Provider != provider {
						t.Fatalf("failure does not identify selected provider: %v", reviewErr)
					}
					if tc.behavior == "auth" && (failure.ExitCode == nil || *failure.ExitCode != 1) {
						t.Fatalf("authentication failure did not come from native process: %+v", failure)
					}
				}
				inspected, inspectErr := reviewer.InspectNativeFile(provider, req.OutputPath)
				if reviewErr == nil && inspectErr != nil {
					t.Fatal(inspectErr)
				}
				if tc.class != reviewer.Success {
					if _, err := os.Lstat(req.OutputPath); !os.IsNotExist(err) {
						t.Fatalf("failed review retained output: %v", err)
					}
				}
				store := &contractStore{objects: map[string][]byte{}}
				commit := contractCommit(provider, store)
				commit.Inspected, commit.RunErr = &inspected, reviewErr
				result := CommitProvider(context.Background(), commit)
				if !ManifestCommitted(result) {
					t.Fatalf("not committed: %v", result.Err)
				}
				key, _ := artifacts.AttemptKey(commit.Manifest.RunID, provider, commit.Manifest.ProviderAttemptID, "manifest.json")
				manifest, err := manifests.DecodeProviderAttempt(store.objects[key])
				if err != nil {
					t.Fatalf("invalid common manifest: %v", err)
				}
				if manifest.Classification != string(tc.class) || manifest.Provider != provider {
					t.Fatalf("manifest=%+v", manifest)
				}
				if tc.class == reviewer.Success {
					want := "## Native review\n\n- [P2] Keep `value` intact — src/main.go:7\n\n  Provider wording, spacing, and Unicode: café.\n"
					if provider == reviewer.Codex {
						want += "\n"
					} // Native last-message fixture adds its own newline.
					key, _ := artifacts.AttemptKey(commit.Manifest.RunID, provider, commit.Manifest.ProviderAttemptID, "native-output")
					if string(store.objects[key]) != want {
						t.Fatalf("native prose changed: %q", store.objects[key])
					}
					if manifest.Outcome != "success" || len(store.objects) != 2 {
						t.Fatalf("success artifacts=%v", store.objects)
					}
				} else if manifest.Outcome != "failed" || manifest.NativeOutput != nil || len(store.objects) != 1 {
					t.Fatalf("failed attempt retained native output: %+v", manifest)
				}
				if !bytes.Equal(inspected.Body, make([]byte, len(inspected.Body))) {
					t.Fatal("commit did not zero owned native bytes")
				}
			})
		}
	}
}

func contractCommit(provider string, store artifacts.Store) ProviderCommit {
	started := time.Date(2026, 9, 18, 12, 0, 0, 0, time.UTC)
	const runID, attemptID = "abcdefghijklmnop", "providerattempt1"
	m := NewProviderManifest(runID, provider, attemptID, "test-model", "high", strings.Repeat("a", 64), 100, started)
	m.CheckoutIntegrity = "clean"
	return ProviderCommit{Store: store, Now: func() time.Time { return started.Add(time.Second) }, Bucket: "test-bucket", Manifest: m, Started: started}
}

func nativeContractRequest(t *testing.T, provider string) (reviewer.ReviewRequest, reviewer.Config) {
	t.Helper()
	root := t.TempDir()
	checkout := filepath.Join(root, "checkout")
	auth := filepath.Join(root, "auth")
	for _, dir := range []string{checkout, auth} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = checkout
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.test", "GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.test")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-b", "main")
	git("commit", "--allow-empty", "--no-gpg-sign", "-m", "base")
	base := git("rev-parse", "HEAD")
	git("commit", "--allow-empty", "--no-gpg-sign", "-m", "head")
	head := git("rev-parse", "HEAD")
	contextPath := filepath.Join(root, "context.md")
	if err := os.WriteFile(contextPath, []byte("Review this change."), 0o600); err != nil {
		t.Fatal(err)
	}
	credentialName, credential := "auth.json", `{"auth_mode":"test"}`
	switch provider {
	case reviewer.Claude:
		credentialName, credential = ".credentials.json", `{"claudeAiOauth":{}}`
	case reviewer.Antigravity:
		credentialName, credential = "antigravity-oauth-token", `{"token":{}}`
	}
	if err := os.WriteFile(filepath.Join(auth, credentialName), []byte(credential), 0o600); err != nil {
		t.Fatal(err)
	}
	return reviewer.ReviewRequest{CheckoutPath: checkout, ContextPath: contextPath, BaseCommit: base, HeadCommit: head, OutputPath: filepath.Join(root, "native-output"), Model: "test-model", Reasoning: "high"}, reviewer.Config{AuthSource: auth, Runtime: filepath.Join(root, "runtime")}
}

func TestCommitProviderDerivesOutputFromCurrentBytesAndFailure(t *testing.T) {
	for _, tc := range []struct {
		name   string
		body   []byte
		runErr error
		class  reviewer.Classification
	}{
		{"wrong digest", []byte("native review"), nil, reviewer.Success},
		{"empty body", []byte(" \t"), nil, reviewer.InvalidOutput},
		{"invalid UTF-8", []byte{0xff}, nil, reviewer.InvalidOutput},
		{"credential", []byte("sk-ant-api03-" + strings.Repeat("A", 24)), nil, reviewer.CredentialDetected},
		{"native failure", []byte("partial review"), Classified(reviewer.Grok, reviewer.NativeFailed, "review", "process failed"), reviewer.NativeFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &contractStore{objects: map[string][]byte{}}
			commit := contractCommit(reviewer.Grok, store)
			commit.Manifest.NativeOutput = &RetainedObject{Path: "stale-output"}
			commit.Manifest.DiscardedNativeOutput = &DiscardedObject{SHA256: "stale"}
			commit.Inspected = &reviewer.InspectedOutput{Classification: reviewer.Success, Body: tc.body, Meta: reviewer.OutputMeta{Size: 999, SHA256: "wrong"}}
			commit.RunErr = tc.runErr
			result := CommitProvider(context.Background(), commit)
			if !ManifestCommitted(result) || result.Manifest.Classification != string(tc.class) {
				t.Fatalf("result=%+v", result)
			}
			key, _ := artifacts.AttemptKey(commit.Manifest.RunID, commit.Manifest.Provider, commit.Manifest.ProviderAttemptID, "manifest.json")
			if _, err := manifests.DecodeProviderAttempt(store.objects[key]); err != nil {
				t.Fatalf("invalid completion: %v", err)
			}
			if tc.class != reviewer.Success && len(store.objects) != 1 {
				t.Fatal("rejected output uploaded")
			}
		})
	}
}

func TestCommitProviderRejectsMalformedCompletionBeforePublishingManifest(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*ProviderCommit)
	}{
		{"success without verified input", func(c *ProviderCommit) {
			c.Manifest.Input = InputIdentity{RunManifestPath: "run-manifest.json"}
		}},
		{"failure with partial input identity", func(c *ProviderCommit) {
			c.Manifest.Input.RunManifestSHA256 = ""
			c.RunErr = Classified(c.Manifest.Provider, reviewer.LaunchFailed, "launch", "native process could not start")
		}},
		{"invalid model identity", func(c *ProviderCommit) { c.Manifest.Model = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &contractStore{objects: map[string][]byte{}}
			commit := contractCommit(reviewer.Grok, store)
			inspected := reviewer.InspectNativeBytes(reviewer.Grok, []byte("native review"))
			commit.Inspected = &inspected
			tc.change(&commit)
			result := CommitProvider(context.Background(), commit)
			if result.Err == nil || ManifestCommitted(result) || reviewer.Classify(result.Err) != ClassificationArtifactTransfer {
				t.Fatalf("malformed completion was reported committed: %+v", result)
			}
			for key := range store.objects {
				if strings.HasSuffix(key, "/manifest.json") {
					t.Fatalf("invalid completion published at %s", key)
				}
			}
		})
	}
}
