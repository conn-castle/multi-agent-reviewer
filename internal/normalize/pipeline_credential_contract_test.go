package normalize

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// extractWholeSource is a controlled extraction turn: one finding covering the
// source's first line through the real finding CLI, then finish.
func extractWholeSource(sourcePath, statePath string) error {
	source, err := os.ReadFile(sourcePath)
	if err != nil {
		return err
	}
	passage := strings.TrimRight(string(source), "\n")
	entry, _ := json.Marshal(map[string]any{"kind": "finding", "start_index": 0, "end_index": len(passage), "body": passage, "comment": "### Finding\n\n" + passage})
	env := func(key string) string {
		return map[string]string{"MAR_FINDINGS_SOURCE": sourcePath, "MAR_FINDINGS_STATE": statePath}[key]
	}
	for _, command := range []struct {
		args  []string
		stdin []byte
	}{{[]string{"add"}, entry}, {[]string{"finish"}, nil}} {
		var out bytes.Buffer
		if RunFindingTool(command.args, bytes.NewReader(command.stdin), &out, io.Discard, env) != 0 {
			return errors.New(out.String())
		}
	}
	return nil
}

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
		return extractWholeSource(req.InputPath, req.OutputPath)
	}
	return os.WriteFile(req.OutputPath, []byte(n.responses[i]), 0600)
}

func TestNormalizationDiscardsEscapedCredentialsBeforeRetainingOrContinuing(t *testing.T) {
	escaped := `sk-ant-api03-` + strings.Repeat("A", 24)
	source := ProviderSource{Provider: "codex", Model: "m", Classification: "success", Body: []byte("Safe finding.")}
	work := func() PipelineWork {
		return PipelineWork{Agent: "codex", Model: "test", Reasoning: "high", Diff: []byte(sampleDiff), WorkDir: t.TempDir()}
	}
	check := func(t *testing.T, n *credentialContractNormalizer, result PipelineResult, err error) {
		t.Helper()
		if reviewer.Classify(err) != reviewer.CredentialDetected {
			t.Fatalf("expected credential rejection: %v", err)
		}
		if result.Final != nil || n.calls != len(n.responses) || len(result.Log) != 1 {
			t.Fatal("continued after rejection or lost accounting")
		}
		bad := result.Log[0]
		if bad.Output != "" || bad.DiscardedSHA256 == "" || result.Inspected == nil || !result.Inspected.CredentialDetected {
			t.Fatal("unsafe output was retained or rejection identity lost")
		}
	}
	for _, response := range []string{`{"unexpected":"` + escaped + `"}`, `{"number":1e1000,"unexpected":"` + escaped + `"}`} {
		n := &credentialContractNormalizer{responses: []string{response}}
		result, err := RunExtraction(context.Background(), n, work(), source)
		check(t, n, result, err)
		if result.Extraction != nil || result.Findings != nil {
			t.Fatal("unsafe extraction produced findings")
		}
	}
	n := &credentialContractNormalizer{responses: []string{"use-finding-tool"}}
	extracted, err := RunExtraction(context.Background(), n, work(), source)
	if err != nil || len(extracted.Findings) != 1 {
		t.Fatalf("controlled extraction failed: %v", err)
	}
	n = &credentialContractNormalizer{responses: []string{`{"groups":[],"warnings":[{"finding_id":"` + extracted.Findings[0].ID + `","reason":"` + escaped + `"}]}`}}
	result, err := RunGrouping(context.Background(), n, work(), []ProviderSource{source}, extracted.Findings)
	check(t, n, result, err)
}
