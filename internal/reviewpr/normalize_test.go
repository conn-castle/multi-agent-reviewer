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

func TestDockerNormalizerRejectsInvalidAttemptIdentity(t *testing.T) {
	d := &dockerNormalizer{
		runID:   "bad",
		attempt: "normalize0000001",
		run: func(context.Context, containerrun.NormalizeJob) ([]int, error) {
			t.Fatal("container must not start with invalid evidence prefix")
			return nil, nil
		},
	}
	err := d.Normalize(context.Background(), normalize.Request{})
	if reviewer.Classify(err) != reviewer.InvalidRequest {
		t.Fatalf("class=%s err=%v", reviewer.Classify(err), err)
	}
	if err == nil || !strings.Contains(err.Error(), "invalid attempt identity") {
		t.Fatalf("err=%v", err)
	}
}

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
	ids := []string{"abcdefghijklmnop", "aggregatenorm000", "grokattempt00000"}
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

func TestAllFailedProvidersSkipNormalizationAndStillFinalize(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root, reviewer.Codex, reviewer.Grok)
	ids := []string{"abcdefghijklmnop", "aggregatenorm000", "codexattempt0001", "grokattempt00000"}
	normalizeCalled := false
	env := successEnv(t, root, ids, func(_ context.Context, job containerrun.Job) ([]int, error) {
		return nil, &containerrun.ExitError{Code: 1}
	}, func(_ context.Context, job containerrun.NormalizeJob) ([]int, error) {
		normalizeCalled = true
		t.Fatal("normalizer ran after every committed provider failed")
		return nil, nil
	})
	result, err := Run(context.Background(), Options{
		RepoRoot: root, Repository: "acme/widget", PullNumber: 3,
		Bucket: "mar-dev-bucket", Providers: []string{reviewer.Codex, reviewer.Grok},
	}, env)
	if result.RunDir != "" {
		t.Cleanup(func() { _ = os.RemoveAll(result.RunDir) })
	}
	if err != nil || result.Failed {
		t.Fatalf("committed provider failures failed the aggregate: err=%v failed=%v", err, result.Failed)
	}
	if normalizeCalled {
		t.Fatal("normalizer ran after every committed provider failed")
	}
	if result.Normalization != nil {
		t.Fatalf("skipped normalization was retained: %+v", result.Normalization)
	}
	if result.Preview != "" {
		t.Fatal("skipped normalization produced a preview")
	}
	if result.Finalization == nil || result.Finalization.Publication != nil {
		t.Fatalf("all-failed run was published: %+v", result.Finalization)
	}
	if result.Finalization.Outcome != "failed" || result.Finalization.Classification != "" {
		t.Fatalf("all-failed classification=%q outcome=%q", result.Finalization.Classification, result.Finalization.Outcome)
	}
	store := env.Store.(*memoryStore)
	for _, key := range []string{
		"runs/abcdefghijklmnop/normalization/aggregatenorm000/manifest.json",
		"runs/abcdefghijklmnop/normalization/aggregatenorm000/model-input",
	} {
		if _, ok := store.objects[key]; ok {
			t.Fatalf("skipped normalization uploaded %s", key)
		}
	}
}

func TestNormalizationFailureIsRecordedWithoutPublication(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root, reviewer.Codex, reviewer.Grok)
	ids := []string{"abcdefghijklmnop", "aggregatenorm000", "codexattempt0001", "grokattempt00000"}
	var printed []string
	env := successEnv(t, root, ids, func(_ context.Context, job containerrun.Job) ([]int, error) {
		return nil, os.WriteFile(filepath.Join(job.OutputDir, "native-output"), []byte("useful review\n"), 0o600)
	}, func(_ context.Context, job containerrun.NormalizeJob) ([]int, error) {
		return nil, os.WriteFile(filepath.Join(job.OutputDir, job.OutputFile), []byte("{"), 0o600)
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
		t.Fatalf("recorded normalization failure failed the aggregate: err=%v failed=%v", err, result.Failed)
	}
	if result.Normalization == nil || reviewer.Classify(result.Normalization.Err) != reviewer.InvalidOutput {
		t.Fatalf("normalization=%+v", result.Normalization)
	}
	_, wantRaw := artifacts.HashBytes([]byte("{"))
	if result.Normalization.Manifest.RawModelOutputSHA256 != wantRaw {
		t.Fatalf("invalid JSON dropped raw digest: %s", result.Normalization.Manifest.RawModelOutputSHA256)
	}
	if result.Preview != "" {
		t.Fatal("failed normalization produced a preview")
	}
	if result.Normalization.Manifest.Instruction == nil || result.Normalization.Manifest.OutputSchema == nil {
		t.Fatal("invalid JSON attempt did not retain instruction and schema identities")
	}
	if result.Finalization == nil || result.Finalization.Publication != nil {
		t.Fatalf("failed normalization was published: %+v", result.Finalization)
	}
	store := env.Store.(*memoryStore)
	manifestKey := "runs/abcdefghijklmnop/normalization/" + result.Normalization.AttemptID + "/manifest.json"
	validateStoredNormalizationManifest(t, store.objects[manifestKey])
	summary := strings.Join(printed, "\n")
	if !strings.Contains(summary, "codex") || !strings.Contains(summary, "native-output") {
		t.Fatalf("successful artifacts missing from summary:\n%s", summary)
	}
}

func TestNormalizationClassifiesAuthFailureOnLaterCall(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root, reviewer.Codex)
	ids := []string{"abcdefghijklmnop", "aggregatenorm000", "codexattempt0001"}
	var calls []string
	env := successEnv(t, root, ids, func(_ context.Context, job containerrun.Job) ([]int, error) {
		return nil, os.WriteFile(filepath.Join(job.OutputDir, "native-output"), []byte("useful review\n"), 0o600)
	}, func(_ context.Context, job containerrun.NormalizeJob) ([]int, error) {
		calls = append(calls, job.Operation)
		if job.Operation == string(normalize.OpExtract) {
			return writeApprovedNormalized(context.Background(), job)
		}
		status := []byte(`{"classification":"authentication_required","phase":"auth","message":"need login"}`)
		if err := os.WriteFile(filepath.Join(job.OutputDir, "status.json"), status, 0o600); err != nil {
			return nil, err
		}
		return nil, &containerrun.ExitError{Code: 1}
	})
	result, err := Run(context.Background(), Options{
		RepoRoot: root, Repository: "acme/widget", PullNumber: 3,
		Bucket: "mar-dev-bucket", Providers: []string{reviewer.Codex},
	}, env)
	if result.RunDir != "" {
		t.Cleanup(func() { _ = os.RemoveAll(result.RunDir) })
	}
	if err != nil || result.Failed {
		t.Fatalf("recorded later-call auth failure failed the aggregate: err=%v failed=%v", err, result.Failed)
	}
	if len(calls) < 2 {
		t.Fatalf("later call was not attempted: %v", calls)
	}
	if result.Normalization == nil || reviewer.Classify(result.Normalization.Err) != reviewer.AuthenticationRequired {
		t.Fatalf("lost later-call auth classification: %+v", result.Normalization)
	}
}

func TestOffDiffFindingIsRoutedToOverallBody(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root, reviewer.Codex)
	ids := []string{"abcdefghijklmnop", "aggregatenorm000", "codexattempt0001"}
	env := successEnv(t, root, ids, func(_ context.Context, job containerrun.Job) ([]int, error) {
		return nil, os.WriteFile(filepath.Join(job.OutputDir, "native-output"), []byte("Specific finding."), 0o600)
	}, func(_ context.Context, job containerrun.NormalizeJob) ([]int, error) {
		if job.Operation == string(normalize.OpExtract) {
			body, _ := json.Marshal(map[string]any{"segments": []normalize.SourceSegment{{Text: "Specific finding.", Kind: "finding", Path: "README", Line: 99, Side: normalize.SideRight}}})
			return nil, os.WriteFile(filepath.Join(job.OutputDir, job.OutputFile), body, 0600)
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
	norm := result.Normalization
	if norm == nil || norm.Review == nil {
		t.Fatal("missing canonical review")
	}
	if len(norm.Review.InlineComments) != 0 {
		t.Fatalf("off-diff finding stayed inline: %#v", norm.Review.InlineComments)
	}
	if !strings.Contains(norm.Review.OverallMarkdown, "Specific finding.") {
		t.Fatalf("overall body lost general-routed finding: %s", norm.Review.OverallMarkdown)
	}
	if !strings.Contains(result.Preview, "Specific finding.") {
		t.Fatalf("preview=%s", result.Preview)
	}
	store, ok := env.Store.(*memoryStore)
	if !ok {
		t.Fatal("store")
	}
	raw := store.objects["runs/abcdefghijklmnop/normalization/aggregatenorm000/normalized-output"]
	if bytes.Contains(raw, []byte(`"line": 99`)) {
		t.Fatalf("canonical artifact kept off-diff inline: %s", raw)
	}
	var stored normalize.Review
	if err := json.Unmarshal(raw, &stored); err != nil {
		t.Fatal(err)
	}
	if got := renderPreview(result.RunID, result.Prepared.HeadCommit, stored); got != result.Preview {
		t.Fatalf("preview diverged from stored canonical result\nwant: %s\ngot: %s", got, result.Preview)
	}
	if !strings.Contains(result.Preview, finalize.MarkerLine(result.RunID)) {
		t.Fatalf("preview missing publication marker: %s", result.Preview)
	}
}

func TestNormalizationCredentialIsDiscarded(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root, reviewer.Codex)
	ids := []string{"abcdefghijklmnop", "aggregatenorm000", "codexattempt0001"}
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
	norm := result.Normalization
	if norm == nil || norm.Manifest.NormalizedOutput != nil || norm.Manifest.DiscardedNormalizedOutput == nil {
		t.Fatalf("manifest=%+v", norm)
	}
	store, ok := env.Store.(*memoryStore)
	if !ok {
		t.Fatal("store")
	}
	prefix := "runs/abcdefghijklmnop/normalization/aggregatenorm000/"
	if _, exists := store.objects[prefix+"normalized-output"]; exists {
		t.Fatal("rejected normalized body was uploaded")
	}
	if string(store.objects[prefix+"instruction"]) != normalize.Instruction {
		t.Fatal("credential rejection dropped the retained instruction")
	}
	if len(store.objects[prefix+"output-schema"]) == 0 {
		t.Fatal("credential rejection dropped the retained output schema")
	}
	if bytes.Contains(store.objects["runs/abcdefghijklmnop/normalization/aggregatenorm000/manifest.json"], []byte("sk-ant-")) {
		t.Fatal("manifest leaked a credential")
	}
	if result.Preview != "" {
		t.Fatal("rejected content was previewed")
	}
}

func TestNormalizationArtifactsLinkIdentitiesAndUploadOrder(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root, reviewer.Codex)
	ids := []string{"abcdefghijklmnop", "aggregatenorm000", "codexattempt0001"}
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
	normPrefix := "runs/abcdefghijklmnop/normalization/aggregatenorm000/"
	instructionKey := normPrefix + "instruction"
	schemaKey := normPrefix + "output-schema"
	callLog := normPrefix + "call-log"
	normOut := normPrefix + "normalized-output"
	normMan := normPrefix + "manifest.json"
	instructionAt := strings.Index(joined, instructionKey)
	schemaAt := strings.Index(joined, schemaKey)
	logAt := strings.Index(joined, callLog)
	normOutAt := strings.Index(joined, normOut)
	normManAt := strings.Index(joined, normMan)
	modelInputKey := normPrefix + "model-input"
	modelInputAt := strings.Index(joined, modelInputKey)
	if nativeAt < 0 || reviewManifestAt <= nativeAt || instructionAt <= reviewManifestAt || schemaAt <= instructionAt || modelInputAt <= schemaAt || logAt <= modelInputAt || normOutAt <= logAt || normManAt <= normOutAt {
		t.Fatalf("upload order=%v", ordered.keys)
	}
	if string(inner.objects[instructionKey]) != normalize.Instruction {
		t.Fatalf("persisted instruction diverged from Codex adapter bytes")
	}
	schemaPath := filepath.Join(root, "schemas", normalize.SchemaFileName)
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
	if manifest.Input == nil || manifest.Input.Diff.Path != "diff.patch" || len(manifest.Input.Providers) != 1 || manifest.Input.Providers[0].NativeOutput == nil {
		t.Fatalf("input linkage=%+v", manifest.Input)
	}
	if manifest.NormalizedOutput == nil || manifest.RawModelOutputSHA256 == "" || manifest.DraftOutput != nil || manifest.CallLog == nil {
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
	schema := compileSchema(t, compiler, filepath.Join(repoRoot(t), "schemas", "normalization-attempt-manifest.v6.schema.json"))
	if err := validateJSON(schema, raw); err != nil {
		t.Fatalf("stored normalization manifest: %v\n%s", err, raw)
	}
}

func TestIndependentReviewAndNormalizeDeadlines(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root, reviewer.Codex)
	ids := []string{"abcdefghijklmnop", "aggregatenorm000", "codexattempt0001"}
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
	got := renderPreview(runID, head, normalize.Review{
		Event:           normalize.EventRequestChanges,
		OverallMarkdown: "Please fix the widget.",
		InlineComments: []normalize.InlineComment{{
			Body: "Rename this.",
			Path: "README",
			Line: 1,
			Side: normalize.SideRight,
		}},
	})
	for _, want := range []string{"multi-agent review preview", "event: REQUEST_CHANGES", "Please fix the widget.", `"README" RIGHT:1`, "Rename this.", "# Multi-agent review", finalize.MarkerLine(runID)} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in %s", want, got)
		}
	}
}

func TestPreviewOmitsFileCommentSection(t *testing.T) {
	got := renderPreview("abcdefghijklmnop", strings.Repeat("b", 40), normalize.Review{
		Event:           normalize.EventRequestChanges,
		OverallMarkdown: "Check previous navigation in ReviewDetail.",
	})
	if strings.Contains(got, "file comments:") {
		t.Fatalf("preview still renders file comments: %s", got)
	}
	if !strings.Contains(got, "Check previous navigation in ReviewDetail.") || !strings.Contains(got, "inline comments: none") {
		t.Fatalf("preview=%s", got)
	}
}

func TestPreviewQuotesControlCharactersInPath(t *testing.T) {
	got := renderPreview("abcdefghijklmnop", strings.Repeat("b", 40), normalize.Review{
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

func TestPublicationDoesNotFetchDiffAfterNormalization(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root, reviewer.Codex)
	ids := []string{"abcdefghijklmnop", "aggregatenorm000", "codexattempt0001"}
	counted := &countingGetStore{inner: newMemoryStore()}
	var getsAtNormalize int
	env := successEnv(t, root, ids, func(_ context.Context, job containerrun.Job) ([]int, error) {
		return nil, os.WriteFile(filepath.Join(job.OutputDir, "native-output"), []byte("useful review\n"), 0o600)
	}, func(ctx context.Context, job containerrun.NormalizeJob) ([]int, error) {
		getsAtNormalize = counted.diffGets()
		return writeApprovedNormalized(ctx, job)
	})
	env.Store = counted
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
	if result.Finalization == nil || result.Finalization.Publication == nil {
		t.Fatalf("expected published finalization: %+v", result.Finalization)
	}
	after := counted.diffGets()
	if after != getsAtNormalize {
		t.Fatalf("orchestrator reread verified diff: at-normalize=%d after=%d keys=%v", getsAtNormalize, after, counted.keys)
	}
}

func TestNormalizerInputIsMaterializedFromS3NotProviderMemory(t *testing.T) {
	root := t.TempDir()
	setupRepo(t, root, reviewer.Codex)
	ids := []string{"abcdefghijklmnop", "aggregatenorm000", "codexattempt0001"}
	var sawInput string
	env := successEnv(t, root, ids, func(_ context.Context, job containerrun.Job) ([]int, error) {
		return nil, os.WriteFile(filepath.Join(job.OutputDir, "native-output"), []byte("useful review\n"), 0o600)
	}, func(_ context.Context, job containerrun.NormalizeJob) ([]int, error) {
		input, err := os.ReadFile(filepath.Join(job.InputDir, "model-input"))
		if err != nil {
			return nil, err
		}
		if job.Operation == string(normalize.OpExtract) {
			sawInput = string(input)
		}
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
	if !strings.Contains(sawInput, "useful review") {
		t.Fatalf("native missing from composed input=%q", sawInput)
	}
	if strings.Contains(sawInput, "diff --git") {
		t.Fatal("text extraction unnecessarily repeats the full diff")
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

func (o *orderStore) GetExact(ctx context.Context, bucket, key string, dest io.Writer, maxBytes int64) (int64, string, error) {
	return o.inner.GetExact(ctx, bucket, key, dest, maxBytes)
}

type countingGetStore struct {
	inner *memoryStore
	mu    sync.Mutex
	keys  []string
}

func (c *countingGetStore) HeadBucket(ctx context.Context, bucket string) error {
	return c.inner.HeadBucket(ctx, bucket)
}

func (c *countingGetStore) PutImmutable(ctx context.Context, bucket, key string, body io.Reader, size int64, sha256hex, contentType string) error {
	return c.inner.PutImmutable(ctx, bucket, key, body, size, sha256hex, contentType)
}

func (c *countingGetStore) GetVerified(ctx context.Context, bucket, key string, dest io.Writer, size int64, sha256hex string) error {
	c.mu.Lock()
	c.keys = append(c.keys, key)
	c.mu.Unlock()
	return c.inner.GetVerified(ctx, bucket, key, dest, size, sha256hex)
}

func (c *countingGetStore) GetExact(ctx context.Context, bucket, key string, dest io.Writer, maxBytes int64) (int64, string, error) {
	return c.inner.GetExact(ctx, bucket, key, dest, maxBytes)
}

func (c *countingGetStore) diffGets() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, key := range c.keys {
		if strings.HasSuffix(key, "/diff.patch") {
			n++
		}
	}
	return n
}
