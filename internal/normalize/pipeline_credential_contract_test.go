package normalize

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

type credentialContractNormalizer struct {
	responses []string
	calls     int
}

func (n *credentialContractNormalizer) Normalize(_ context.Context, req Request) error {
	i := n.calls
	n.calls++
	if i >= len(n.responses) {
		return fmt.Errorf("unexpected call after unsafe response")
	}
	if req.Operation == OpExtract && n.responses[i] == "use-finding-tool" {
		return saveTestFinding(req.InputPath, req.OutputPath)
	}
	return os.WriteFile(req.OutputPath, []byte(n.responses[i]), 0600)
}

func TestPipelineDiscardsEscapedCredentialsBeforeRetainingOrContinuing(t *testing.T) {
	const extracted = "use-finding-tool"
	escaped := `\u0073k-ant-api03-` + strings.Repeat("A", 24)
	for _, responses := range [][]string{
		{`{"unexpected":"` + escaped + `"}`},
		{`{"number":1e1000,"unexpected":"` + escaped + `"}`},
		{extracted, `{"groups":[],"event":"APPROVE","overall_markdown":"` + escaped + `"}`},
	} {
		n := &credentialContractNormalizer{responses: responses}
		input, err := ComposeModelInput([]ProviderSource{{Provider: "codex", Classification: "success", Body: []byte("Safe finding.")}}, []byte(hunkDiff))
		if err != nil {
			t.Fatal(err)
		}
		result, err := RunPipeline(context.Background(), n, PipelineWork{Model: "test", Reasoning: "high", ModelInput: input, Diff: []byte(hunkDiff), WorkDir: t.TempDir(), Schemas: testSchemas(t)})
		if reviewer.Classify(err) != reviewer.CredentialDetected {
			t.Fatalf("expected credential rejection: %v", err)
		}
		if result.Final != nil || n.calls != len(responses) || len(result.Log) != len(responses) {
			t.Fatal("continued after rejection or lost accounting")
		}
		bad := result.Log[len(result.Log)-1]
		if bad.Output != "" || bad.DiscardedSHA256 == "" || result.Inspected == nil || !result.Inspected.CredentialDetected {
			t.Fatal("unsafe output was retained or rejection identity lost")
		}
	}
}
