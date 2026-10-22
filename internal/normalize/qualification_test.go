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

// The only replayed boundary is the external model: a retained CLI session
// script and grouping response. Results are checked against the independently
// audited six-defect inventory below; this does not establish live accuracy.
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
	body, err := os.ReadFile("testdata/pr24-group.json")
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
	binary := filepath.Join(work, "reviewer")
	t.Cleanup(func() {
		if err := os.Remove(binary); err != nil && !os.IsNotExist(err) {
			t.Errorf("remove qualification binary: %v", err)
		}
	})
	build := exec.Command("go", "build", "-o", binary, "./cmd/reviewer")
	build.Dir = root
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build CLI: %v %s", err, output)
	}
	t.Setenv("PATH", work+string(os.PathListSeparator)+os.Getenv("PATH"))
	body, err := os.ReadFile("testdata/pr24-grok.txt")
	if err != nil {
		t.Fatal(err)
	}
	// Independently audited inventory: six numbered defects, each a single
	// concern. The positive overview, fixed-issue recap and merge bar add no
	// new defect. A faithful extraction may split a defect section into
	// several findings but never draws one from outside the six sections.
	var sections [][2]int
	for i, heading := range []string{"### 1.", "### 2.", "### 3.", "### 4.", "### 5.", "### 6.", "## Follow-up commit check"} {
		at := strings.Index(string(body), heading)
		if at < 0 {
			t.Fatal("audited corpus changed")
		}
		if i > 0 {
			sections[i-1][1] = at
		}
		if i < 6 {
			sections = append(sections, [2]int{at, 0})
		}
	}
	section := func(f normalize.SourceFinding) int {
		for i, s := range sections {
			if f.Start >= s[0] && f.End <= s[1] {
				return i
			}
		}
		return -1
	}
	source := normalize.ProviderSource{Provider: "grok", Model: "grok-4.6", Classification: "success", Body: body}
	diff := []byte("diff --git a/unrelated.txt b/unrelated.txt\n--- a/unrelated.txt\n+++ b/unrelated.txt\n@@ -1 +1 @@\n-old\n+new\n")
	schemas, err := normalize.LoadOperationSchemas(filepath.Join(root, "schemas"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	var n normalize.Normalizer = recordedPR24Normalizer{}
	if native {
		n = normalize.NewDispatch(reviewer.Config{AuthSource: auth, Runtime: filepath.Join(work, "runtime")})
	}
	retain := func(name string, result normalize.PipelineResult) {
		raw, err := json.MarshalIndent(result, "", "  ")
		if err == nil {
			err = os.WriteFile(filepath.Join(work, name), raw, 0600)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	extracted, err := normalize.RunExtraction(ctx, n, normalize.PipelineWork{Agent: "codex", Model: model, Reasoning: effort, WorkDir: filepath.Join(work, "extract"), Schemas: schemas}, source)
	retain("extraction.json", extracted)
	if err != nil {
		t.Fatalf("extraction failed: %v", err)
	}
	covered := make([]bool, len(sections))
	for _, f := range extracted.Findings {
		i := section(f)
		if i < 0 {
			t.Errorf("finding %s [%d,%d) is outside the audited defect sections", f.ID, f.Start, f.End)
			continue
		}
		covered[i] = true
		if string(body[f.Start:f.End]) != f.Text || strings.TrimSpace(f.Comment) == "" {
			t.Errorf("finding %s lost its source text or comment", f.ID)
		}
	}
	for i, ok := range covered {
		if !ok {
			t.Errorf("audited defect %d has no finding; inspect retained result", i+1)
		}
	}
	grouped, err := normalize.RunGrouping(ctx, n, normalize.PipelineWork{Agent: "codex", Model: model, Reasoning: effort, WorkDir: filepath.Join(work, "group"), Schemas: schemas, Diff: diff}, []normalize.ProviderSource{source}, extracted.Findings)
	retain("grouping.json", grouped)
	if err != nil {
		t.Fatalf("grouping failed: %v", err)
	}
	byID := map[string]normalize.SourceFinding{}
	for _, f := range grouped.Findings {
		byID[f.ID] = f
	}
	for _, g := range grouped.Groups {
		for _, id := range g.Members {
			if section(byID[id]) != section(byID[g.Representative]) {
				t.Errorf("distinct audited defects grouped together: %v", g.Members)
			}
		}
	}
	payload, err := finalize.Render("qualifypr24grok01", strings.Repeat("a", 40), grouped.Final.Review)
	if err != nil {
		t.Fatal(err)
	}
	if len(payload.Comments) != 0 {
		t.Fatal("off-diff corpus must not invent inline locations")
	}
	if strings.Contains(payload.Body, "## Suggested merge bar") || strings.Count(payload.Body, "Grok · grok-4.6 (primary)") != len(grouped.Groups) {
		t.Fatal("repeated summary published or general findings lost attribution")
	}
	for _, g := range grouped.Groups {
		if strings.Count(payload.Body, byID[g.Representative].Comment) != 1 {
			t.Errorf("selected comment %s not published unchanged", g.Representative)
		}
	}
}
