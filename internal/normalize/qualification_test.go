package normalize_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/finalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// This is deliberately opt-in: it invokes the REAL configured native model.
// Once requested, missing configuration or authentication fails, never skips.
func TestNativePR24Qualification(t *testing.T) {
	if os.Getenv("MAR_NATIVE_QUALIFICATION") != "1" {
		t.Skip("explicit native qualification required")
	}
	testPR24Qualification(t, true)
}

// The only replayed boundary is the external model response. These are retained
// successful responses, checked against the independently audited six-defect
// inventory below; this test does not establish live model accuracy.
func TestPR24PipelineReplay(t *testing.T) { testPR24Qualification(t, false) }

type recordedPR24Normalizer struct{}

func (recordedPR24Normalizer) Normalize(_ context.Context, req normalize.Request) error {
	if req.Operation == normalize.OpExtract {
		cmd := exec.Command("sh", "testdata/pr24-findings.sh")
		cmd.Env = append(os.Environ(), "MAR_FINDINGS_SOURCE="+req.InputPath, "MAR_FINDINGS_STATE="+req.OutputPath)
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("finding CLI: %w: %s", err, out)
		}
		return nil
	}
	body, err := os.ReadFile("testdata/pr24-" + string(req.Operation) + ".json")
	if err != nil {
		return err
	}
	return os.WriteFile(req.OutputPath, body, 0600)
}

func testPR24Qualification(t *testing.T, native bool) {
	model, effort, auth := os.Getenv("MAR_QUALIFICATION_MODEL"), os.Getenv("MAR_QUALIFICATION_REASONING"), os.Getenv("MAR_QUALIFICATION_AUTH")
	if native && (model == "" || effort == "" || !filepath.IsAbs(auth)) {
		t.Fatal("set model, reasoning and absolute auth directory for qualification")
	}
	if !native {
		model, effort = "gpt-5.6-luna", "xhigh"
	}
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	scratch := filepath.Join(root, ".agent-layer/tmp")
	if err := os.MkdirAll(scratch, 0700); err != nil {
		t.Fatal(err)
	}
	work, err := os.MkdirTemp(scratch, "native-qualification-")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("retained qualification evidence: %s", work)
	build := exec.Command("go", "build", "-o", filepath.Join(work, "reviewer"), "./cmd/reviewer")
	build.Dir = root
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build CLI: %v %s", err, output)
	}
	t.Setenv("PATH", work+string(os.PathListSeparator)+os.Getenv("PATH"))
	body, err := os.ReadFile("testdata/pr24-grok.txt")
	if err != nil {
		t.Fatal(err)
	}
	// Independently audited inventory: six numbered defects. The merge bar,
	// fixed-issue recap and positive overview add no new defect.
	source := normalize.ProviderSource{Provider: "grok", Model: "grok-4.6", Classification: "success", Body: body}
	diff := []byte("diff --git a/unrelated.txt b/unrelated.txt\n--- a/unrelated.txt\n+++ b/unrelated.txt\n@@ -1 +1 @@\n-old\n+new\n")
	input, err := normalize.ComposeModelInput([]normalize.ProviderSource{source}, diff)
	if err != nil {
		t.Fatal(err)
	}
	schemas, err := normalize.LoadOperationSchemas(filepath.Join(root, "schemas"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	var n normalize.Normalizer = recordedPR24Normalizer{}
	if native {
		n = normalize.NewCodex(reviewer.Config{AuthSource: auth, Runtime: filepath.Join(work, "runtime")})
	}
	result, runErr := normalize.RunPipeline(ctx, n, normalize.PipelineWork{Model: model, Reasoning: effort, WorkDir: work, Schemas: schemas, ModelInput: input, Diff: diff})
	raw, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "result.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	if runErr != nil {
		t.Fatalf("native qualification failed: %v", runErr)
	}
	if len(result.Findings) != 6 {
		t.Fatalf("want six independent defects, got %d; inspect retained result", len(result.Findings))
	}
	for i, f := range result.Findings {
		if !strings.HasPrefix(f.Text, "### "+string(rune('1'+i))+".") {
			t.Errorf("finding %d does not start at its original heading", i+1)
		}
		if strings.Contains(f.Text, "## Suggested merge bar") || strings.Contains(f.Text, "## Follow-up commit check") {
			t.Errorf("finding %d includes repeated summary", i+1)
		}
		if f.Start < 0 || f.End > len(body) || string(body[f.Start:f.End]) != f.Text {
			t.Errorf("finding %d changed native wording", i+1)
		}
	}
	if len(result.Groups) != 6 {
		t.Errorf("distinct defects incorrectly grouped: %d groups", len(result.Groups))
	}
	if result.Final == nil {
		t.Fatal("missing publishable result")
	}
	payload, err := finalize.Render("qualifypr24grok01", strings.Repeat("a", 40), result.Final.Review)
	if err != nil {
		t.Fatal(err)
	}
	if len(payload.Comments) != 0 {
		t.Fatal("off-diff corpus must not invent inline locations")
	}
	if strings.Contains(payload.Body, "## Suggested merge bar") {
		t.Fatal("repeated merge bar published as finding")
	}
	if strings.Count(payload.Body, "Grok · grok-4.6 (primary)") != 6 {
		t.Fatal("general findings lost attribution")
	}
}
