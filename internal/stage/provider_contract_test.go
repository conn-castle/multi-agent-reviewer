package stage

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/agentoutput"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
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
				key, _ := artifacts.RunKey(commit.Manifest.RunID, manifests.ReviewResultPath(provider, provider, commit.Manifest.ProviderAttemptID))
				stored, err := manifests.DecodeReviewResult(store.objects[key])
				manifest := stored.Manifest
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
					if string(stored.NativeOutput) != want {
						t.Fatalf("native prose changed: %q", stored.NativeOutput)
					}
					if manifest.Outcome != "success" || len(store.objects) != 1 {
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
	credentialName, credential := "auth.json", `{"auth_mode":"test"}`
	switch provider {
	case reviewer.Claude:
		credentialName, credential = ".credentials.json", `{"claudeAiOauth":{}}`
	case reviewer.Antigravity:
		credentialName, credential = "antigravity-oauth-token", `{"token":{}}`
	case reviewer.Muse:
		credential = `{"schema_version":1,"providers":{"meta":{"mechanism":"oauth","access_token":"synthetic-browser-token"}}}`
	}
	if err := os.WriteFile(filepath.Join(auth, credentialName), []byte(credential), 0o600); err != nil {
		t.Fatal(err)
	}
	return reviewer.ReviewRequest{CheckoutPath: checkout, BaseCommit: base, HeadCommit: head, OutputPath: filepath.Join(root, "native-output"), Model: "test-model", Reasoning: "high"}, reviewer.Config{AuthSource: auth, Runtime: filepath.Join(root, "runtime")}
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
			key, _ := artifacts.RunKey(commit.Manifest.RunID, manifests.ReviewResultPath(commit.Manifest.Provider, commit.Manifest.Provider, commit.Manifest.ProviderAttemptID))
			if _, err := manifests.DecodeReviewResult(store.objects[key]); err != nil {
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
				if strings.HasSuffix(key, "/"+manifests.ReviewResultFile) {
					t.Fatalf("invalid completion published at %s", key)
				}
			}
		})
	}
}

// PR #32's Antigravity terminal result, reduced to its envelope: the native
// process declares a 503 deadline failure. The adapter's authored cause must
// be what the committed manifest records, for the observed zero exit and the
// nonzero exit newer CLIs use, without the private partial review.
func TestAntigravityDeclaredAPIErrorReachesProviderManifest(t *testing.T) {
	const conversation = "dddbc794-037c-4596-8e11-b37d65c34498"
	stream := `{"event":"init","conversation_id":"` + conversation + `","init":{"model":"test-model"}}
{"event":"result","result":{"conversation_id":"` + conversation + `","status":"ERROR","response":"Private partial review.","error":"API error (attempt 1): UNAVAILABLE (code 503): Deadline expired before operation could complete."}}
`
	for _, tc := range []struct {
		exit    string
		failure string
		code    *int
	}{
		{"0", "antigravity native_result: native_failed: Antigravity's model service was unavailable (UNAVAILABLE, code 503); the request timed out", nil},
		{"3", "antigravity native_result: native_failed: Antigravity's model service was unavailable (UNAVAILABLE, code 503); the request timed out (exit code 3)", func() *int { v := 3; return &v }()},
	} {
		t.Run("exit "+tc.exit, func(t *testing.T) {
			req, cfg := nativeContractRequest(t, reviewer.Antigravity)
			cfg.Binary = filepath.Join(t.TempDir(), "agy")
			script := "#!/bin/sh\ncat <<'STREAM'\n" + stream + "STREAM\nexit " + tc.exit + "\n"
			if err := os.WriteFile(cfg.Binary, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			adapter, err := reviewer.Lookup(reviewer.Antigravity, cfg)
			if err != nil {
				t.Fatal(err)
			}
			reviewErr := adapter.Review(context.Background(), req)
			inspected, _ := reviewer.InspectNativeFile(reviewer.Antigravity, req.OutputPath)
			store := &contractStore{objects: map[string][]byte{}}
			commit := contractCommit(reviewer.Antigravity, store)
			commit.Inspected, commit.RunErr = &inspected, reviewErr
			if result := CommitProvider(context.Background(), commit); !ManifestCommitted(result) {
				t.Fatalf("not committed: %v", result.Err)
			}
			key, _ := artifacts.RunKey(commit.Manifest.RunID, manifests.ReviewResultPath(reviewer.Antigravity, reviewer.Antigravity, commit.Manifest.ProviderAttemptID))
			stored, err := manifests.DecodeReviewResult(store.objects[key])
			manifest := stored.Manifest
			if err != nil {
				t.Fatal(err)
			}
			if manifest.Outcome != "failed" || manifest.Classification != string(reviewer.NativeFailed) || manifest.Failure != tc.failure || manifest.NativeOutput != nil {
				t.Fatalf("manifest=%+v", manifest)
			}
			if (tc.code == nil) != (manifest.NativeExitCode == nil) || tc.code != nil && *manifest.NativeExitCode != *tc.code {
				t.Fatalf("exit code=%v", manifest.NativeExitCode)
			}
			if strings.Contains(string(store.objects[key]), "Private") {
				t.Fatal("native partial review reached the manifest")
			}
		})
	}
}

// PR40's Muse failure, with synthetic private fields: exercise the actual
// subprocess, adapter, immutable completion record, and host review summary.
func TestMuseQuotaFailureReachesManifestAndReviewSummary(t *testing.T) {
	const notice = "API error 429 [request_id=private-request-id]: Subscription quota exhausted. Your usage window resets at 2026-10-05T00:00:00Z. (rate_limit_error)"
	const diagnostic = "run ended with Failed: " + notice
	const quota = "Muse subscription quota was exhausted"
	const reset = "; vendor reports usage window resets at 2026-10-05T00:00:00Z"
	const started = `{"schema_version":1,"payload_type":"run.lifecycle.started","stream":{"kind":"session","id":"owned-session"},"payload":{"run_stream":{"id":"owned-run"}}}` + "\n"
	terminal := func(run, session, kind, reason, text string) string {
		data, err := json.Marshal(map[string]any{"schema_version": 1, "payload_type": "run.terminal." + kind,
			"stream":  map[string]string{"kind": "session", "id": session},
			"payload": map[string]any{"run_stream": map[string]string{"id": run}, "terminal": kind, "reason": reason, "text": text}})
		if err != nil {
			t.Fatal(err)
		}
		return string(data) + "\n"
	}
	failed := func(reason string) string {
		return started + terminal("owned-run", "owned-session", "failed", reason, "")
	}
	completed := func(text string) string {
		return started + terminal("owned-run", "owned-session", "completed", "", text)
	}
	for _, tc := range []struct {
		name, stdout, stderr, exit, message string
		class                               reviewer.Classification
	}{
		{"native diagnostic", failed(notice), "muse: workspace root: /private/work\n" + diagnostic, "1", quota + reset, reviewer.UsageLimit},
		{"owned terminal zero exit", failed(notice), "", "0", quota + reset, reviewer.UsageLimit},
		{"owned terminal nonzero exit", failed(notice), "", "1", quota + reset, reviewer.UsageLimit},
		{"unknown 429", failed("API error 429: Too many requests. (rate_limit_error)"), "run ended with Failed: API error 429: Too many requests. (rate_limit_error)", "1", "the provider's tool stopped with an error", reviewer.NativeFailed},
		{"capacity failure", failed("API error 429: Service capacity exceeded. (rate_limit_error)"), "run ended with Failed: API error 429: Service capacity exceeded. (rate_limit_error)", "1", "the provider's tool stopped with an error", reviewer.NativeFailed},
		{"quoted stderr", failed("unrelated failure"), "> " + diagnostic, "1", "the provider's tool stopped with an error", reviewer.NativeFailed},
		{"quoted review on failed process", completed(diagnostic), "", "1", "the provider's tool stopped with an error", reviewer.NativeFailed},
		{"quota prose in completed review", completed(diagnostic), "", "0", "", reviewer.Success},
		{"invalid calendar reset", failed(strings.ReplaceAll(notice, "2026-10-05", "2026-02-30")), "", "0", quota, reviewer.UsageLimit},
		{"secret reset", failed(strings.ReplaceAll(notice, "2026-10-05T00:00:00Z", "sk-ant-api03-"+strings.Repeat("A", 24))), "", "0", quota, reviewer.UsageLimit},
		{"foreign child terminal", started + terminal("child", "child-session", "failed", notice, "") + terminal("owned-run", "owned-session", "failed", "unrelated failure", ""), "", "0", "Muse stopped before finishing the review; check the saved provider output for this run", reviewer.NativeFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, cfg := nativeContractRequest(t, reviewer.Muse)
			before, err := reviewer.CredentialDigest(reviewer.Muse, cfg.AuthSource)
			if err != nil {
				t.Fatal(err)
			}
			cfg.Binary = filepath.Join(t.TempDir(), "muse")
			calls := filepath.Join(filepath.Dir(cfg.Binary), "invocations")
			script := "#!/bin/sh\nprintf 'invoked\\n' >> '" + calls + "'\ncat <<'STREAM'\n" + tc.stdout + "STREAM\ncat >&2 <<'DIAGNOSTIC'\n" + tc.stderr + "\nDIAGNOSTIC\nexit " + tc.exit + "\n"
			if err := os.WriteFile(cfg.Binary, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			adapter, err := reviewer.Lookup(reviewer.Muse, cfg)
			if err != nil {
				t.Fatal(err)
			}
			reviewErr := adapter.Review(context.Background(), req)
			if reviewer.Classify(reviewErr) != tc.class {
				t.Fatalf("class=%s want=%s: %v", reviewer.Classify(reviewErr), tc.class, reviewErr)
			}
			if tc.class != reviewer.Success {
				var failure *reviewer.Error
				if !errors.As(reviewErr, &failure) || failure.Message != tc.message || tc.class == reviewer.UsageLimit && failure.Reason != "native_usage_limit" {
					t.Fatalf("wrong native diagnosis: %v", reviewErr)
				}
			}
			if after, err := reviewer.CredentialDigest(reviewer.Muse, cfg.AuthSource); err != nil || after != before {
				t.Fatal("quota failure changed saved browser login")
			}
			if count, err := os.ReadFile(calls); err != nil || string(count) != "invoked\n" {
				t.Fatalf("native review replayed: %q %v", count, err)
			}
			inspected, _ := reviewer.InspectNativeFile(reviewer.Muse, req.OutputPath)
			store := &contractStore{objects: map[string][]byte{}}
			commit := contractCommit(reviewer.Muse, store)
			commit.Inspected, commit.RunErr = &inspected, reviewErr
			result := CommitProvider(context.Background(), commit)
			if !ManifestCommitted(result) {
				t.Fatalf("not committed: %v", result.Err)
			}
			key, _ := artifacts.RunKey(commit.Manifest.RunID, manifests.ReviewResultPath(reviewer.Muse, reviewer.Muse, commit.Manifest.ProviderAttemptID))
			stored, err := manifests.DecodeReviewResult(store.objects[key])
			m := stored.Manifest
			if err != nil || m.Classification != string(tc.class) {
				t.Fatalf("completion=%+v: %v", m, err)
			}
			if tc.class == reviewer.Success {
				body, err := os.ReadFile(req.OutputPath)
				if err != nil || string(body) != diagnostic {
					t.Fatal("quoted native review was changed or discarded")
				}
				return
			}
			if m.Outcome != "failed" || m.NativeOutput != nil || !strings.Contains(m.Failure, tc.message) {
				t.Fatalf("false success or missing diagnosis: %+v", m)
			}
			for _, private := range []string{"private-request-id", "/private/work", "sk-ant-api03-"} {
				if strings.Contains(string(store.objects[key]), private) {
					t.Fatalf("private native data reached completion record: %s", private)
				}
			}
			source := providerSource(prepare.Manifest{}, LoadedProviderAttempt{Provider: reviewer.Muse, Manifest: m})
			grouped, err := findings.RunConsolidate(context.Background(), findings.NewDispatch(reviewer.Config{}), findings.PipelineWork{Agent: "codex", WorkDir: t.TempDir(), Model: "test", Reasoning: "low"}, []findings.ProviderSource{
				{Provider: reviewer.Claude, Model: "opus", Classification: "success", Body: []byte("No findings.")}, source,
			}, nil)
			if err != nil || grouped.Final == nil {
				t.Fatalf("host Consolidate: %v", err)
			}
			summary := grouped.Final.Review.OverallMarkdown
			if !strings.Contains(summary, "1 of 2 reviewers completed") || !strings.Contains(summary, "Muse · test-model unavailable: ") || !strings.Contains(summary, findings.LiteralMarkdown(m.Failure)) {
				t.Fatalf("summary lost partial availability or cause: %s", summary)
			}
			if tc.class == reviewer.UsageLimit && (!strings.Contains(summary, "wait for the provider allowance to reset") || !strings.Contains(summary, "this review will not retry automatically")) {
				t.Fatalf("quota summary lacks action guidance: %s", summary)
			}
		})
	}
}

func TestLoadReviewResultRejectsCorruptionAndOversize(t *testing.T) {
	store := newMemStore()
	commit := contractCommit(reviewer.Codex, store)
	commit.Inspected = &reviewer.InspectedOutput{Body: []byte("Review preserves the original café text.\n")}
	result := CommitProvider(t.Context(), commit)
	if !ManifestCommitted(result) {
		t.Fatal(result.Err)
	}
	item := ProviderAttemptIdentity{Provider: commit.Manifest.Provider, AttemptID: commit.Manifest.ProviderAttemptID}
	load := func() (LoadedProviderAttempt, error) {
		return LoadProviderAttempt(t.Context(), store, commit.Bucket, commit.Manifest.RunID, item)
	}
	loaded, err := load()
	if err != nil || string(loaded.NativeBody) != "Review preserves the original café text.\n" {
		t.Fatalf("new reader: %v", err)
	}
	next, err := artifacts.RunKey(commit.Manifest.RunID, manifests.ReviewResultPath(item.Provider, item.Provider, item.AttemptID))
	if err != nil {
		t.Fatal(err)
	}
	store.objects[next] = []byte("not gzip")
	if _, err := load(); !errors.Is(err, ErrInvalidProviderCommit) {
		t.Fatalf("corrupt read: %v", err)
	}
	var zipped bytes.Buffer
	writer := gzip.NewWriter(&zipped)
	// A long string value keeps decoding linear; leading whitespace makes
	// encoding/json rescan its buffer on every refill.
	oversize := append([]byte(`{"schema_version":"`), bytes.Repeat([]byte("a"), manifests.MaxExpandedReviewResultBytes)...)
	if _, err := writer.Write(oversize); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	store.objects[next] = zipped.Bytes()
	if _, err := load(); err == nil || !strings.Contains(err.Error(), "expanded object exceeds size limit") {
		t.Fatalf("oversize read: %v", err)
	}
	delete(store.objects, next)
	if _, err := load(); !errors.Is(err, ErrMissing) {
		t.Fatalf("missing read: %v", err)
	}
}

func TestLoadProviderManifestStopsBeforePayloadAndHashesTheObject(t *testing.T) {
	store := newMemStore()
	commit := contractCommit(reviewer.Codex, store)
	commit.Inspected = &reviewer.InspectedOutput{Body: []byte("A validated review.\n")}
	result := CommitProvider(t.Context(), commit)
	if !ManifestCommitted(result) {
		t.Fatal(result.Err)
	}
	id := ProviderAttemptIdentity{Provider: commit.Manifest.Provider, AttemptID: commit.Manifest.ProviderAttemptID}
	path := manifests.ReviewResultPath(id.Provider, id.Provider, id.AttemptID)
	key, _ := artifacts.RunKey(commit.Manifest.RunID, path)

	manifest, err := json.Marshal(result.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	var obj bytes.Buffer
	writer := gzip.NewWriter(&obj)
	// The manifest is valid, but both the ordering and representation of the
	// payload differ from a valid Review result.
	if _, err := writer.Write([]byte(`{"schema_version":"review-result.v1","manifest":` + string(manifest) + `,"native_output":false}`)); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	store.objects[key] = obj.Bytes()
	size, sum := artifacts.HashBytes(obj.Bytes())
	summary, err := LoadProviderManifest(t.Context(), store, commit.Bucket, commit.Manifest.RunID, id)
	if err != nil || summary.Manifest.Outcome != "success" || summary.ManifestPath != path ||
		summary.ManifestSize != size || summary.ManifestSHA256 != sum || summary.NativeBody != nil {
		t.Fatalf("manifest summary = %+v, error = %v", summary, err)
	}
	if _, err := LoadProviderAttempt(t.Context(), store, commit.Bucket, commit.Manifest.RunID, id); !errors.Is(err, ErrInvalidProviderCommit) {
		t.Fatalf("full reader accepted the invalid payload: %v", err)
	}
}

func TestReviewCommitsNativeOutputWhenDiagnosticsAreInvalid(t *testing.T) {
	store := newMemStore()
	req := contractCommit(reviewer.Codex, store)
	native := []byte("A completed native review.\n")
	req.Inspected = &reviewer.InspectedOutput{Body: bytes.Clone(native)}
	req.Capture = &reviewer.SealedEvidence{
		Identity:      agentoutput.Invocation{Local: req.Manifest.ProviderAttemptID},
		Metadata:      reviewer.EvidenceIndex{Version: "execution-evidence.v1", Operation: "review", Complete: true},
		RetainedBytes: -1,
	}
	// Use the public trace API to deliver an event rejected by the Review
	// measurements contract.
	ctx := telemetry.Local(t.Context(), "wrong_stage", req.Manifest.RunID)
	telemetry.RecordMeasurements(ctx)
	telemetry.Start(ctx, "fixture")(nil)
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	got := CommitProvider(ctx, req)
	if got.Err != nil || !ManifestCommitted(got) || got.Manifest.Outcome != "success" {
		t.Fatalf("diagnostics blocked native completion: %+v", got)
	}
	path := manifests.ReviewResultPath(req.Manifest.Provider, req.Manifest.ReviewerKey(), req.Manifest.ProviderAttemptID)
	key, err := artifacts.RunKey(req.Manifest.RunID, path)
	if err != nil {
		t.Fatal(err)
	}
	result, err := manifests.DecodeReviewResult(store.objects[key])
	if err != nil || !bytes.Equal(result.NativeOutput, native) || result.Measurements.TaskUnavailable != "review_measurements_invalid" ||
		result.Capture == nil || result.Capture.Metadata.Complete || result.Capture.Metadata.Gap != "review capture validation failed" {
		t.Fatalf("invalid diagnostic fallback: %+v, err=%v", result, err)
	}
	for _, msg := range []string{"review_capture_incomplete", "review_measurements_incomplete"} {
		timing := false
		for _, line := range bytes.Split(logs.Bytes(), []byte("\n")) {
			var fields map[string]any
			if json.Unmarshal(line, &fields) == nil && fields["level"] == "WARN" && fields["msg"] == msg {
				timing = true
			}
		}
		if !timing {
			t.Errorf("missing WARN for %s", msg)
		}
	}
}

func TestReviewRetainsLocalCaptureWithECSTaskMeasurements(t *testing.T) {
	req := contractCommit(reviewer.Codex, newMemStore())
	result := manifests.ReviewResult{
		Manifest: req.Manifest, Measurements: telemetry.UnstartedMeasurements(),
		Capture: &reviewer.SealedEvidence{
			Identity: agentoutput.Invocation{Local: req.Manifest.ProviderAttemptID},
			Parts:    []agentoutput.PartInfo{},
			Metadata: reviewer.EvidenceIndex{Version: "execution-evidence.v1", Operation: "review",
				Provider: req.Manifest.Provider, Model: req.Manifest.Model, Reasoning: req.Manifest.Reasoning, Gap: "local capture handoff is missing"},
		},
	}
	result.Manifest.Outcome, result.Manifest.Classification = "failed", "native_failed"
	result.Manifest.CompletedAt = result.Manifest.StartedAt
	const task = "arn:aws:ecs:us-east-1:123456789012:task/cluster/task"
	if err := json.Unmarshal([]byte(`{"task":{"version":"task-timing.v1","TaskARN":"`+task+`"},"task_unavailable":"","events":[]}`), &result.Measurements); err != nil {
		t.Fatal(err)
	}
	raw, err := manifests.EncodeReviewResult(result)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := manifests.DecodeReviewResult(raw)
	if err != nil || loaded.Measurements.Task == nil || loaded.Measurements.Task.TaskARN != task ||
		loaded.Capture == nil || loaded.Capture.Identity.Local != req.Manifest.ProviderAttemptID {
		t.Fatalf("local capture or ECS host measurements lost: %+v, err=%v", loaded, err)
	}
	result.Capture.Calls = []reviewer.CallCaptureMetadata{{Call: 1, Metadata: result.Capture.Metadata}}
	if _, err := manifests.EncodeReviewResult(result); err == nil {
		t.Fatal("Review accepted findings call metadata")
	}
	result.Capture.Calls = nil
	result.Capture.Identity = agentoutput.Invocation{ECS: "arn:aws:ecs:us-east-1:123456789012:task/cluster/another"}
	if _, err := manifests.EncodeReviewResult(result); err == nil {
		t.Fatal("mismatched ECS capture was accepted")
	}
	// The timing event is invalid independently of the authoritative ECS task.
	result.Measurements.Events = []telemetry.Event{{Name: "invalid timing"}}
	raw, err = result.EncodeCommit(t.Context())
	if err != nil {
		t.Fatalf("mismatched capture blocked commit: %v", err)
	}
	loaded, err = manifests.DecodeReviewResult(raw)
	if err != nil || loaded.Capture == nil || loaded.Capture.Identity.ECS != task ||
		loaded.Capture.Metadata.Gap != "review capture validation failed" || loaded.Measurements.TaskUnavailable != "review_measurements_invalid" {
		t.Fatalf("mismatched capture fallback: %+v err=%v", loaded, err)
	}
}

func TestReviewMeasurementOverflowPreservesValidCapture(t *testing.T) {
	req := contractCommit(reviewer.Codex, newMemStore())
	m := req.Manifest
	m.Outcome, m.Classification, m.CompletedAt = "failed", "native_failed", m.StartedAt
	id := agentoutput.Invocation{Local: m.ProviderAttemptID}
	inventory := make([]agentoutput.PartInfo, 0, 1)
	spool := agentoutput.NewSpool(id, false, func(p agentoutput.SealedPart) {
		_, info, err := agentoutput.EncodeSealedPart(p)
		if err != nil {
			t.Fatal(err)
		}
		inventory = append(inventory, info)
	})
	spool.Add(agentoutput.ScreenedRecord{Stream: "stdout", Data: bytes.Repeat([]byte{'x'}, agentoutput.SealBytes)})
	final, retained, _ := spool.Finish()
	finalBody, _, err := agentoutput.EncodeSealedPart(final)
	if err != nil {
		t.Fatal(err)
	}
	result := manifests.ReviewResult{
		Manifest: m, Measurements: telemetry.UnstartedMeasurements(),
		Capture: &reviewer.SealedEvidence{Identity: id, Parts: inventory, RetainedBytes: retained, FinalPart: finalBody,
			Metadata: reviewer.EvidenceIndex{Version: "execution-evidence.v1", Operation: "review",
				Provider: m.Provider, Model: m.Model, Reasoning: m.Reasoning, Complete: true}},
	}
	result.Measurements.Events = []telemetry.Event{{Version: "stage-timing.v1", Stage: "review", Name: "fixture", Time: req.Started,
		Resource: strings.Repeat("x", manifests.MaxExpandedReviewResultBytes)}}
	raw, err := result.EncodeCommit(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := manifests.DecodeReviewResult(raw)
	if err != nil || loaded.Measurements.TaskUnavailable != "review_diagnostic_encoding_failed" ||
		loaded.Capture == nil || !loaded.Capture.Metadata.Complete || len(loaded.Capture.Parts) != 1 ||
		loaded.Capture.Parts[0] != inventory[0] || !bytes.Equal(loaded.Capture.FinalPart, finalBody) {
		t.Fatalf("measurement overflow lost valid capture inventory: %+v, err=%v", loaded.Manifest.ExecutionEvidence, err)
	}
}

func TestReviewCaptureWithMalformedMeasurementTaskARN(t *testing.T) {
	req := contractCommit(reviewer.Codex, newMemStore())
	m := req.Manifest
	m.Outcome, m.Classification, m.CompletedAt = "failed", "native_failed", m.StartedAt
	const task = "arn:aws:ecs:us-east-1:123456789012:task/cluster/task"
	for _, validCapture := range []bool{true, false} {
		t.Run(map[bool]string{true: "keeps capture", false: "replacement links context task"}[validCapture], func(t *testing.T) {
			capture := &reviewer.SealedEvidence{
				Identity: agentoutput.Invocation{ECS: task}, Parts: []agentoutput.PartInfo{},
				Metadata: reviewer.EvidenceIndex{Version: "execution-evidence.v1", Operation: "review",
					Provider: m.Provider, Model: m.Model, Reasoning: m.Reasoning, Complete: true},
			}
			tail := []byte("intact capture")
			spool := agentoutput.NewSpool(capture.Identity, false, nil)
			spool.Add(agentoutput.ScreenedRecord{Stream: "stderr", Data: tail})
			final, _, _ := spool.Finish()
			part, _, err := agentoutput.EncodeSealedPart(final)
			if err != nil {
				t.Fatal(err)
			}
			if validCapture {
				capture.FinalPart = part
				capture.RetainedBytes = int64(len(tail))
			} else {
				capture.Identity = agentoutput.Invocation{ECS: "malformed"}
			}
			r := manifests.ReviewResult{Manifest: m, Capture: capture, Measurements: telemetry.Measurements{
				Task: &telemetry.TaskTiming{Version: "task-timing.v1", TaskARN: "malformed"}, Events: []telemetry.Event{},
			}}
			raw, err := r.EncodeCommit(logctx.With(t.Context(), logctx.TaskARN, task))
			if err != nil {
				t.Fatal(err)
			}
			loaded, err := manifests.DecodeReviewResult(raw)
			if err != nil || loaded.Measurements.TaskUnavailable != "review_measurements_invalid" ||
				loaded.Capture == nil || loaded.Capture.Identity.ECS != task {
				t.Fatalf("measurement failure lost the ECS capture link: %+v, err=%v", loaded, err)
			}
			if validCapture && (!loaded.Capture.Metadata.Complete || !bytes.Equal(loaded.Capture.FinalPart, part)) {
				t.Fatalf("valid capture was discarded: %+v", loaded.Capture.Metadata)
			}
			if !validCapture && (loaded.Capture.Metadata.Complete || loaded.Capture.Metadata.Gap == "") {
				t.Fatalf("invalid capture lacks a gap: %+v", loaded.Capture.Metadata)
			}
		})
	}
}

func TestReviewDiagnosticEncodingFailurePreservesReadableResult(t *testing.T) {
	req := contractCommit(reviewer.Codex, newMemStore())
	m := req.Manifest
	native := []byte("Completed native review.\n")
	size, sum := artifacts.HashBytes(native)
	m.Outcome, m.Classification, m.CompletedAt = "success", "success", m.StartedAt
	m.NativeOutput = &manifests.RetainedObject{SizeBytes: size, SHA256: sum}
	for _, name := range []string{"oversized capture gap", "non-finite measurement", "oversized capture metadata"} {
		t.Run(name, func(t *testing.T) {
			c := &reviewer.SealedEvidence{
				Identity: agentoutput.Invocation{Local: m.ProviderAttemptID}, Parts: []agentoutput.PartInfo{},
				Metadata: reviewer.EvidenceIndex{Version: "execution-evidence.v1", Operation: "review",
					Provider: m.Provider, Model: m.Model, Reasoning: m.Reasoning, Gap: "fixture capture gap"},
			}
			r := manifests.ReviewResult{Manifest: m, NativeOutput: native, Capture: c, Measurements: telemetry.UnstartedMeasurements()}
			switch name {
			case "oversized capture gap":
				c.Metadata.Gap = strings.Repeat("x", artifacts.MaxManifestBytes)
			case "non-finite measurement":
				r.Measurements.Resources.SampledSeconds = math.NaN()
			case "oversized capture metadata":
				c.Metadata.Gaps = []reviewer.EvidenceGap{{Reason: strings.Repeat("x", manifests.MaxExpandedReviewResultBytes)}}
			}
			raw, err := r.EncodeCommit(t.Context())
			if err != nil {
				t.Fatalf("unencodable diagnostics blocked commit: %v", err)
			}
			header, err := manifests.DecodeReviewManifest(bytes.NewReader(raw))
			if err != nil {
				t.Fatalf("committed manifest is unreadable: %v", err)
			}
			loaded, err := manifests.DecodeReviewResult(raw)
			if err != nil || !bytes.Equal(loaded.NativeOutput, native) || header.ExecutionEvidence == nil ||
				loaded.Capture == nil || loaded.Capture.Metadata.Complete || len(loaded.Capture.Metadata.Gap) > 128 {
				t.Fatalf("output or gap lost: outcome=%s err=%v", loaded.Manifest.Outcome, err)
			}
			if name == "non-finite measurement" {
				if loaded.Measurements.TaskUnavailable != "review_diagnostic_encoding_failed" || loaded.Capture.Metadata.Gap != "fixture capture gap" {
					t.Fatal("invalid measurement did not degrade independently")
				}
			} else if loaded.Measurements.TaskUnavailable != "task_did_not_start" || loaded.Capture.Metadata.Gap != "review diagnostic encoding failed" ||
				len(loaded.Capture.Metadata.Gaps) != 1 {
				t.Fatal("oversized capture did not degrade independently")
			}
		})
	}
}

func TestSealedReviewResultStreamsInOfflineDiagnostics(t *testing.T) {
	store := newMemStore()
	id := seedRun(t, store, nativeFixture{provider: reviewer.Codex})[0]
	path := manifests.ReviewResultPath(id.Provider, id.Provider, id.AttemptID)
	key := store.key(path)
	review, err := manifests.DecodeReviewResult(store.objects[key])
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	var capture reviewer.SealedEvidence
	cfg := reviewer.Config{Evidence: &reviewer.EvidenceConfig{
		Directory: dir, Prefix: "output", Provider: id.Provider, Operation: "review",
		Model: review.Manifest.Model, Reasoning: review.Manifest.Reasoning,
		Sealed: &reviewer.SealedCaptureConfig{
			Identity: agentoutput.Invocation{Local: id.AttemptID}, Result: &capture,
		},
	}}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	sequence := cfg.NewProcessSequence(ctx)
	result, err := sequence.Run(ctx, reviewer.ProcessSpec{
		Path: "/bin/sh", Args: []string{"-c", "printf 'fixture stdout\\n'; printf 'fixture stderr\\n' >&2; exit 1"},
		Dir: dir, Limit: 4096,
	})
	sequence.Record(result, "", err)
	if err := sequence.Finish(err); reviewer.Classify(err) != reviewer.NativeFailed {
		t.Fatalf("expected the fixture process to fail: %v", err)
	}
	review.Capture = &capture
	store.objects[key], err = manifests.EncodeReviewResult(review)
	if err != nil {
		t.Fatal(err)
	}
	download := t.TempDir()
	for name, body := range store.objects {
		file := filepath.Join(download, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, body, 0600); err != nil {
			t.Fatal(err)
		}
	}
	script := filepath.Join("..", "..", "scripts", "review-diagnostics.mjs")
	run := filepath.Join(download, "runs", testRun)
	output, err := exec.CommandContext(ctx, "node", script, run).CombinedOutput()
	if err != nil {
		t.Fatalf("offline diagnostics rejected the sealed result: %v\n%s", err, output)
	}
	var report struct {
		Captures []struct {
			Path, Integrity string
			Complete        bool
			Uploads         []struct {
				Stream     string
				Invocation int
			}
			Process struct{ Samples int } `json:"process_diagnostics"`
		}
	}
	if err := json.Unmarshal(output, &report); err != nil {
		t.Fatal(err)
	}
	if len(report.Captures) != 1 {
		t.Fatalf("offline diagnostics did not report one capture: %s", output)
	}
	evidence := report.Captures[0]
	if evidence.Path != path || !evidence.Complete || evidence.Integrity != "verified" || evidence.Process.Samples == 0 {
		t.Fatalf("offline diagnostics did not verify the capture: %s", output)
	}
	var streams []string
	for _, upload := range evidence.Uploads {
		if upload.Invocation != 1 {
			t.Fatalf("stream %q has unexpected invocation %d", upload.Stream, upload.Invocation)
		}
		streams = append(streams, upload.Stream)
	}
	slices.Sort(streams)
	if got := slices.Compact(streams); !slices.Equal(got, []string{"invocation", "process", "stderr", "stdout"}) {
		t.Fatalf("offline stream names: %v", got)
	}
}
