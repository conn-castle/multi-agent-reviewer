package normalize

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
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
		return fmt.Errorf("unexpected call after credential-bearing response")
	}
	return os.WriteFile(req.OutputPath, []byte(n.responses[i]), 0o600)
}

func TestPipelineDiscardsEscapedCredentialsBeforeRetainingOrContinuing(t *testing.T) {
	schemas, err := LoadOperationSchemas(filepath.Join("..", "..", "schemas"))
	if err != nil {
		t.Fatal(err)
	}
	const draft = `{"overall_markdown":"Check this change.","event":"REQUEST_CHANGES","inline_comments":[{"body":"Check navigation.","path":"file.go","line":99,"side":"RIGHT"}]}`
	const general = `{"outcome":"general","target_id":null,"added_content":"Check navigation.","rationale":"Useful PR-wide concern."}`
	// Deliberately fake credential, escaped in JSON so raw-byte scanning alone
	// cannot detect it. Every model-output operation has the same safety rule.
	escaped := `\u0073k-ant-api03-` + strings.Repeat("A", 24)
	for _, tc := range []struct {
		name      string
		responses []string
	}{
		{"draft", []string{strings.Replace(draft, "Check this change.", escaped, 1)}},
		{"draft-invalid-field", []string{`{"unexpected":"` + escaped + `"}`}},
		{"draft-large-json-number", []string{`{"number":1e1000,"unexpected":"` + escaped + `"}`}},
		{"disposition", []string{draft, `{"outcome":"drop","target_id":null,"added_content":null,"rationale":"` + escaped + `"}`}},
		{"disposition-invalid-outcome", []string{draft, `{"outcome":"invalid","target_id":null,"added_content":null,"rationale":"` + escaped + `"}`}},
		{"reconciliation", []string{draft, general, `{"overall_markdown":"` + escaped + `","event":"COMMENT"}`}},
		{"reconciliation-invalid-event", []string{draft, general, `{"overall_markdown":"` + escaped + `","event":"INVALID"}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := &credentialContractNormalizer{responses: tc.responses}
			result, err := RunPipeline(context.Background(), n, PipelineWork{
				Model: "test", Reasoning: "low", ModelInput: []byte("Safe review input."),
				Diff:    []byte("diff --git a/file.go b/file.go\n--- a/file.go\n+++ b/file.go\n@@ -1 +1 @@\n-old\n+new\n"),
				WorkDir: t.TempDir(), Schemas: schemas,
			})
			if reviewer.Classify(err) != reviewer.CredentialDetected {
				t.Errorf("expected credential rejection, got %v", err)
			}
			if result.Final != nil || n.calls != len(tc.responses) {
				t.Errorf("continued after credential rejection: final=%v calls=%d", result.Final != nil, n.calls)
			}
			if len(result.Log) < len(tc.responses) {
				t.Fatal("lost completed call accounting")
			}
			bad := result.Log[len(tc.responses)-1]
			if bad.Output != "" || bad.Rationale != "" || bad.AddedContent != "" || bad.DiscardedSHA256 == "" {
				t.Error("credential-bearing call must retain only its rejected-output digest, not its prose")
			}
			if len(tc.responses) > 1 && result.Log[0].Output != draft {
				t.Error("previous safe draft was not preserved exactly")
			}
		})
	}
}
