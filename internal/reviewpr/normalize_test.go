package reviewpr

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/containerrun"
	"github.com/conn-castle/multi-agent-reviewer/internal/finalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

func TestRunRequiresCodexAuthWhenCodexIsNotSelected(t *testing.T) {
	root := t.TempDir()
	makeAuth(t, root, reviewer.Grok)
	result, err := Run(context.Background(), Options{
		RepoRoot: root, Repository: "acme/widget", PullNumber: 3,
		Bucket: "mar-dev-bucket", Providers: []string{reviewer.Grok},
	}, Env{
		Store:      newMemoryStore(),
		Region:     "us-east-1",
		GitHubAuth: func(context.Context) error { return nil },
		Printer:    func(string) {},
	})
	if err == nil || result.RunDir != "" {
		t.Fatalf("missing Codex auth created a run dir err=%v dir=%q", err, result.RunDir)
	}
	if reviewer.Classify(err) != reviewer.AuthenticationRequired {
		t.Fatalf("class=%s err=%v", reviewer.Classify(err), err)
	}
}

func TestRunBuildsCodexImageForNormalizer(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root, reviewer.Grok)
	var built []string
	ids := []string{"abcdefghijklmnop", "grokattempt00000", "groknormal000001"}
	env := successEnv(t, root, ids, func(_ context.Context, job containerrun.Job) ([]int, error) {
		return nil, os.WriteFile(filepath.Join(job.OutputDir, "native-output"), []byte("useful review\n"), 0o600)
	}, writeApprovedNormalized)
	env.BuildImages = func(_ context.Context, _ string, providers []string) error {
		built = append([]string(nil), providers...)
		return nil
	}
	result, err := Run(context.Background(), Options{
		RepoRoot: root, Repository: "acme/widget", PullNumber: 3,
		Bucket: "mar-dev-bucket", Providers: []string{reviewer.Grok},
	}, env)
	if result.RunDir != "" {
		t.Cleanup(func() { _ = os.RemoveAll(result.RunDir) })
	}
	if err != nil {
		t.Fatal(err)
	}
	if len(built) != 2 || built[0] != reviewer.Grok || built[1] != reviewer.Codex {
		t.Fatalf("built=%v", built)
	}
}

func TestSiblingNormalizationFailureDoesNotBlockSuccess(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root, reviewer.Codex, reviewer.Grok)
	ids := []string{"abcdefghijklmnop", "codexattempt0001", "grokattempt00000", "codexnormal00001", "groknormal000001"}
	var printed []string
	env := successEnv(t, root, ids, func(_ context.Context, job containerrun.Job) ([]int, error) {
		return nil, os.WriteFile(filepath.Join(job.OutputDir, "native-output"), []byte("useful review\n"), 0o600)
	}, func(_ context.Context, job containerrun.NormalizeJob) ([]int, error) {
		if job.Provider == reviewer.Grok {
			return nil, os.WriteFile(filepath.Join(job.OutputDir, job.OutputFile), []byte("{"), 0o600)
		}
		return writeApprovedNormalized(context.Background(), job)
	})
	env.Printer = func(line string) { printed = append(printed, line) }
	result, err := Run(context.Background(), Options{
		RepoRoot: root, Repository: "acme/widget", PullNumber: 3,
		Bucket: "mar-dev-bucket", Providers: []string{reviewer.Codex, reviewer.Grok},
	}, env)
	if result.RunDir != "" {
		t.Cleanup(func() { _ = os.RemoveAll(result.RunDir) })
	}
	if err != nil || result.Failed {
		t.Fatalf("recorded normalization sibling failure failed the aggregate: err=%v failed=%v", err, result.Failed)
	}
	var codex, grok ProviderAttempt
	for _, attempt := range result.Attempts {
		switch attempt.Provider {
		case reviewer.Codex:
			codex = attempt
		case reviewer.Grok:
			grok = attempt
		}
	}
	if reviewer.Classify(codex.Err) != reviewer.Success || codex.Normalization == nil || reviewer.Classify(codex.Normalization.Err) != reviewer.Success {
		t.Fatalf("codex=%+v", codex)
	}
	if codex.Preview == "" || !strings.Contains(codex.Preview, "event: APPROVE") {
		t.Fatalf("successful preview missing: %q", codex.Preview)
	}
	if grok.Normalization == nil || reviewer.Classify(grok.Normalization.Err) != reviewer.InvalidOutput {
		t.Fatalf("grok normalization=%+v", grok.Normalization)
	}
	_, wantRaw := artifacts.HashBytes([]byte("{"))
	if grok.Normalization.Manifest.RawModelOutputSHA256 != wantRaw {
		t.Fatalf("invalid JSON dropped raw digest: %s", grok.Normalization.Manifest.RawModelOutputSHA256)
	}
	if grok.Preview != "" {
		t.Fatal("failed normalization produced a preview")
	}
	if grok.Normalization.Manifest.Instruction == nil || grok.Normalization.Manifest.OutputSchema == nil {
		t.Fatal("invalid JSON attempt did not retain instruction and schema identities")
	}
	store := env.Store.(*memoryStore)
	manifestKey := "runs/abcdefghijklmnop/providers/grok/normalization/" + grok.Normalization.AttemptID + "/manifest.json"
	validateStoredNormalizationManifest(t, store.objects[manifestKey])
	summary := strings.Join(printed, "\n")
	if !strings.Contains(summary, "codex") || !strings.Contains(summary, "normalized-output") {
		t.Fatalf("successful artifacts missing from summary:\n%s", summary)
	}
}

func TestInvalidInlineLocationIsRelocatedAndPreviewed(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root, reviewer.Codex)
	ids := []string{"abcdefghijklmnop", "codexattempt0001", "codexnormal00001"}
	env := successEnv(t, root, ids, func(_ context.Context, job containerrun.Job) ([]int, error) {
		return nil, os.WriteFile(filepath.Join(job.OutputDir, "native-output"), []byte("useful review\n"), 0o600)
	}, func(_ context.Context, job containerrun.NormalizeJob) ([]int, error) {
		body := []byte(`{"overall_markdown":"Looks good.","event":"APPROVE","inline_comments":[{"body":"Unplaceable nit.","path":"README","line":99,"side":"RIGHT"}]}`)
		return nil, os.WriteFile(filepath.Join(job.OutputDir, job.OutputFile), body, 0o600)
	})
	result, err := Run(context.Background(), Options{
		RepoRoot: root, Repository: "acme/widget", PullNumber: 3,
		Bucket: "mar-dev-bucket", Providers: []string{reviewer.Codex},
	}, env)
	if result.RunDir != "" {
		t.Cleanup(func() { _ = os.RemoveAll(result.RunDir) })
	}
	if err != nil {
		t.Fatal(err)
	}
	norm := result.Attempts[0].Normalization
	if norm == nil || norm.Review == nil {
		t.Fatal("missing canonical review")
	}
	if len(norm.Review.InlineComments) != 0 {
		t.Fatalf("invalid location remained inline: %#v", norm.Review.InlineComments)
	}
	if !strings.Contains(norm.Review.OverallMarkdown, "README") || !strings.Contains(norm.Review.OverallMarkdown, "Unplaceable nit.") {
		t.Fatalf("relocated body missing: %s", norm.Review.OverallMarkdown)
	}
	if norm.Manifest.RelocatedInlineCount == nil || *norm.Manifest.RelocatedInlineCount != 1 {
		t.Fatalf("relocated count=%v", norm.Manifest.RelocatedInlineCount)
	}
	if !strings.Contains(result.Attempts[0].Preview, "Unplaceable nit.") {
		t.Fatalf("preview=%s", result.Attempts[0].Preview)
	}
	store, ok := env.Store.(*memoryStore)
	if !ok {
		t.Fatal("store")
	}
	raw := store.objects["runs/abcdefghijklmnop/providers/codex/normalization/codexnormal00001/normalized-output"]
	if bytes.Contains(raw, []byte(`"line": 99`)) {
		t.Fatalf("canonical artifact kept invalid inline: %s", raw)
	}
	var stored normalize.Review
	if err := json.Unmarshal(raw, &stored); err != nil {
		t.Fatal(err)
	}
	if got := renderPreview(result.RunID, reviewer.Codex, result.Prepared.HeadCommit, stored); got != result.Attempts[0].Preview {
		t.Fatalf("preview diverged from stored canonical result\nwant: %s\ngot: %s", got, result.Attempts[0].Preview)
	}
	if !strings.Contains(result.Attempts[0].Preview, finalize.MarkerLine(result.RunID, reviewer.Codex)) {
		t.Fatalf("preview missing publication marker: %s", result.Attempts[0].Preview)
	}
}

func TestNormalizationCredentialIsDiscarded(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root, reviewer.Codex)
	ids := []string{"abcdefghijklmnop", "codexattempt0001", "codexnormal00001"}
	secret := `{"overall_markdown":"token sk-ant-api03-` + strings.Repeat("A", 24) + `","event":"APPROVE","inline_comments":[]}`
	env := successEnv(t, root, ids, func(_ context.Context, job containerrun.Job) ([]int, error) {
		return nil, os.WriteFile(filepath.Join(job.OutputDir, "native-output"), []byte("useful review\n"), 0o600)
	}, func(_ context.Context, job containerrun.NormalizeJob) ([]int, error) {
		return nil, os.WriteFile(filepath.Join(job.OutputDir, job.OutputFile), []byte(secret), 0o600)
	})
	result, err := Run(context.Background(), Options{
		RepoRoot: root, Repository: "acme/widget", PullNumber: 3,
		Bucket: "mar-dev-bucket", Providers: []string{reviewer.Codex},
	}, env)
	if result.RunDir != "" {
		t.Cleanup(func() { _ = os.RemoveAll(result.RunDir) })
	}
	if err != nil {
		t.Fatalf("recorded credential rejection failed the aggregate: %v", err)
	}
	norm := result.Attempts[0].Normalization
	if norm == nil || norm.Manifest.NormalizedOutput != nil || norm.Manifest.DiscardedNormalizedOutput == nil {
		t.Fatalf("manifest=%+v", norm)
	}
	store, ok := env.Store.(*memoryStore)
	if !ok {
		t.Fatal("store")
	}
	prefix := "runs/abcdefghijklmnop/providers/codex/normalization/codexnormal00001/"
	if _, exists := store.objects[prefix+"normalized-output"]; exists {
		t.Fatal("rejected normalized body was uploaded")
	}
	if string(store.objects[prefix+"instruction"]) != normalize.Instruction {
		t.Fatal("credential rejection dropped the retained instruction")
	}
	if len(store.objects[prefix+"output-schema"]) == 0 {
		t.Fatal("credential rejection dropped the retained output schema")
	}
	if bytes.Contains(store.objects["runs/abcdefghijklmnop/providers/codex/normalization/codexnormal00001/manifest.json"], []byte("sk-ant-")) {
		t.Fatal("manifest leaked a credential")
	}
	if result.Attempts[0].Preview != "" {
		t.Fatal("rejected content was previewed")
	}
}

func TestNormalizationArtifactsLinkIdentitiesAndUploadOrder(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root, reviewer.Codex)
	ids := []string{"abcdefghijklmnop", "codexattempt0001", "codexnormal00001"}
	inner := newMemoryStore()
	ordered := &orderStore{inner: inner}
	env := successEnv(t, root, ids, func(_ context.Context, job containerrun.Job) ([]int, error) {
		if err := os.WriteFile(filepath.Join(job.OutputDir, "native-output"), []byte("useful review\n"), 0o600); err != nil {
			return nil, err
		}
		return nil, nil
	}, writeApprovedNormalized)
	env.Store = ordered
	result, err := Run(context.Background(), Options{
		RepoRoot: root, Repository: "acme/widget", PullNumber: 3,
		Bucket: "mar-dev-bucket", Providers: []string{reviewer.Codex},
	}, env)
	if result.RunDir != "" {
		t.Cleanup(func() { _ = os.RemoveAll(result.RunDir) })
	}
	if err != nil {
		t.Fatal(err)
	}
	nativeKey := "runs/abcdefghijklmnop/providers/codex/review/codexattempt0001/native-output"
	if string(inner.objects[nativeKey]) != "useful review\n" {
		t.Fatalf("native output changed: %q", inner.objects[nativeKey])
	}
	joined := strings.Join(ordered.keys, "\n")
	nativeAt := strings.Index(joined, nativeKey)
	reviewManifestAt := strings.Index(joined, nativeKey[:len(nativeKey)-len("native-output")]+"manifest.json")
	normPrefix := "runs/abcdefghijklmnop/providers/codex/normalization/codexnormal00001/"
	instructionKey := normPrefix + "instruction"
	schemaKey := normPrefix + "output-schema"
	normOut := normPrefix + "normalized-output"
	normMan := normPrefix + "manifest.json"
	instructionAt := strings.Index(joined, instructionKey)
	schemaAt := strings.Index(joined, schemaKey)
	normOutAt := strings.Index(joined, normOut)
	normManAt := strings.Index(joined, normMan)
	if nativeAt < 0 || reviewManifestAt <= nativeAt || instructionAt <= reviewManifestAt || schemaAt <= instructionAt || normOutAt <= schemaAt || normManAt <= normOutAt {
		t.Fatalf("upload order=%v", ordered.keys)
	}
	if string(inner.objects[instructionKey]) != normalize.Instruction {
		t.Fatalf("persisted instruction diverged from Codex adapter bytes")
	}
	schemaPath := filepath.Join(root, "schemas", "normalized-review.v1.schema.json")
	wantSchema, err := os.ReadFile(schemaPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(inner.objects[schemaKey], wantSchema) {
		t.Fatal("persisted schema diverged from the bytes used by the attempt")
	}
	var manifest NormalizationManifest
	if err := json.Unmarshal(inner.objects[normMan], &manifest); err != nil {
		t.Fatal(err)
	}
	validateStoredNormalizationManifest(t, inner.objects[normMan])
	if manifest.Input.NativeOutput.SHA256 == "" || manifest.Input.Diff.Path != "diff.patch" || manifest.Input.ProviderAttempt.Path == "" {
		t.Fatalf("input linkage=%+v", manifest.Input)
	}
	if manifest.NormalizedOutput == nil || manifest.RawModelOutputSHA256 == "" {
		t.Fatalf("output identity=%+v", manifest)
	}
	if manifest.Instruction == nil || manifest.Instruction.Path != "instruction" || manifest.Instruction.Version != normalize.InstructionVersion || manifest.Instruction.SHA256 == "" {
		t.Fatalf("instruction identity=%+v", manifest.Instruction)
	}
	if manifest.OutputSchema == nil || manifest.OutputSchema.Path != "output-schema" || manifest.OutputSchema.Version != normalize.SchemaVersion || manifest.OutputSchema.SHA256 == "" {
		t.Fatalf("schema identity=%+v", manifest.OutputSchema)
	}
}

func validateStoredNormalizationManifest(t *testing.T, raw []byte) {
	t.Helper()
	compiler := jsonschema.NewCompiler()
	schema := compileSchema(t, compiler, filepath.Join(repoRoot(t), "schemas", "normalization-attempt-manifest.v1.schema.json"))
	if err := validateJSON(schema, raw); err != nil {
		t.Fatalf("stored normalization manifest: %v\n%s", err, raw)
	}
}

func TestIndependentReviewAndNormalizeDeadlines(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root, reviewer.Codex)
	ids := []string{"abcdefghijklmnop", "codexattempt0001", "codexnormal00001"}
	var reviewRemain, normRemain time.Duration
	env := successEnv(t, root, ids, func(ctx context.Context, job containerrun.Job) ([]int, error) {
		deadline, ok := ctx.Deadline()
		if !ok {
			t.Error("review context has no deadline")
			return nil, nil
		}
		reviewRemain = time.Until(deadline)
		time.Sleep(150 * time.Millisecond)
		return nil, os.WriteFile(filepath.Join(job.OutputDir, "native-output"), []byte("useful review\n"), 0o600)
	}, func(ctx context.Context, job containerrun.NormalizeJob) ([]int, error) {
		deadline, ok := ctx.Deadline()
		if !ok {
			t.Error("normalize context has no deadline")
			return nil, nil
		}
		normRemain = time.Until(deadline)
		return writeApprovedNormalized(ctx, job)
	})
	result, err := Run(context.Background(), Options{
		RepoRoot: root, Repository: "acme/widget", PullNumber: 3,
		Bucket: "mar-dev-bucket", Providers: []string{reviewer.Codex},
		Timeout: 800 * time.Millisecond,
	}, env)
	if result.RunDir != "" {
		t.Cleanup(func() { _ = os.RemoveAll(result.RunDir) })
	}
	if err != nil {
		t.Fatal(err)
	}
	if reviewRemain > time.Second {
		t.Fatalf("review budget=%s", reviewRemain)
	}
	if normRemain < 10*time.Second {
		t.Fatalf("normalize inherited the review deadline: review=%s normalize=%s", reviewRemain, normRemain)
	}
}

func TestPreviewRendersCanonicalEventAndComments(t *testing.T) {
	runID := "abcdefghijklmnop"
	head := strings.Repeat("b", 40)
	got := renderPreview(runID, reviewer.Codex, head, normalize.Review{
		Event:           normalize.EventRequestChanges,
		OverallMarkdown: "Please fix the widget.",
		InlineComments: []normalize.InlineComment{{
			Body: "Rename this.",
			Path: "README",
			Line: 1,
			Side: normalize.SideRight,
		}},
	})
	for _, want := range []string{"codex review preview", "event: REQUEST_CHANGES", "Please fix the widget.", `"README" RIGHT:1`, "Rename this.", "# Codex review", finalize.MarkerLine(runID, reviewer.Codex)} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in %s", want, got)
		}
	}
}

func TestPreviewQuotesControlCharactersInPath(t *testing.T) {
	got := renderPreview("abcdefghijklmnop", reviewer.Codex, strings.Repeat("b", 40), normalize.Review{
		Event:           normalize.EventApprove,
		OverallMarkdown: "Looks good.",
		InlineComments: []normalize.InlineComment{{
			Body: "Check this.", Path: "odd\nname.go", Line: 1, Side: normalize.SideRight,
		}},
	})
	if strings.Contains(got, "odd\nname.go") || !strings.Contains(got, `"odd\nname.go"`) {
		t.Fatalf("path was not escaped: %q", got)
	}
}

func TestNormalizerInputIsMaterializedFromS3NotProviderMemory(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root, reviewer.Codex)
	ids := []string{"abcdefghijklmnop", "codexattempt0001", "codexnormal00001"}
	var sawNative, sawDiff string
	env := successEnv(t, root, ids, func(_ context.Context, job containerrun.Job) ([]int, error) {
		return nil, os.WriteFile(filepath.Join(job.OutputDir, "native-output"), []byte("useful review\n"), 0o600)
	}, func(_ context.Context, job containerrun.NormalizeJob) ([]int, error) {
		native, err := os.ReadFile(filepath.Join(job.InputDir, "native-output"))
		if err != nil {
			return nil, err
		}
		diff, err := os.ReadFile(filepath.Join(job.InputDir, "diff.patch"))
		if err != nil {
			return nil, err
		}
		sawNative = string(native)
		sawDiff = string(diff)
		if job.InputDir == filepath.Join(filepath.Dir(job.OutputDir), "output") {
			t.Error("normalizer reused the provider output directory")
			return nil, nil
		}
		return writeApprovedNormalized(context.Background(), job)
	})
	result, err := Run(context.Background(), Options{
		RepoRoot: root, Repository: "acme/widget", PullNumber: 3,
		Bucket: "mar-dev-bucket", Providers: []string{reviewer.Codex},
	}, env)
	if result.RunDir != "" {
		t.Cleanup(func() { _ = os.RemoveAll(result.RunDir) })
	}
	if err != nil {
		t.Fatal(err)
	}
	if sawNative != "useful review\n" {
		t.Fatalf("native=%q", sawNative)
	}
	if !strings.Contains(sawDiff, "diff --git") {
		t.Fatalf("diff=%q", sawDiff)
	}
}

func successEnv(t *testing.T, root string, ids []string, run func(context.Context, containerrun.Job) ([]int, error), normalizeFn func(context.Context, containerrun.NormalizeJob) ([]int, error)) Env {
	t.Helper()
	var idMu sync.Mutex
	return Env{
		Store:  newMemoryStore(),
		Region: "us-east-1",
		Now:    func() time.Time { return time.Date(2026, 9, 4, 4, 0, 0, 0, time.UTC) },
		NewID: func() (string, error) {
			idMu.Lock()
			defer idMu.Unlock()
			id := ids[0]
			ids = ids[1:]
			return id, nil
		},
		GitHubAuth:  func(context.Context) error { return nil },
		BuildImages: func(context.Context, string, []string) error { return nil },
		Prepare: func(_ context.Context, req prepare.Request, _ prepare.Deps) (prepare.Result, error) {
			return writePrepared(t, req)
		},
		RunContainer: run,
		RunNormalize: normalizeFn,
		Printer:      func(string) {},
		Database:     &testDatabase{},
		Publisher:    testPublisher{},
	}
}

type orderStore struct {
	inner *memoryStore
	keys  []string
}

func (o *orderStore) HeadBucket(ctx context.Context, bucket string) error {
	return o.inner.HeadBucket(ctx, bucket)
}

func (o *orderStore) PutImmutable(ctx context.Context, bucket, key string, body io.Reader, size int64, sha256hex, contentType string) error {
	err := o.inner.PutImmutable(ctx, bucket, key, body, size, sha256hex, contentType)
	if err == nil {
		o.keys = append(o.keys, key)
	}
	return err
}

func (o *orderStore) GetVerified(ctx context.Context, bucket, key string, dest io.Writer, size int64, sha256hex string) error {
	return o.inner.GetVerified(ctx, bucket, key, dest, size, sha256hex)
}
