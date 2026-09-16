package prepare

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
)

func TestMergeRequirementsRetainsFailedEndpoint(t *testing.T) {
	for _, endpoint := range []string{"repos/acme/widget/branches/main/protection", "repos/acme/widget/rulesets?per_page=100", "repos/acme/widget/rulesets/7"} {
		t.Run(endpoint, func(t *testing.T) {
			hub := githubCLI{run: func(_ context.Context, _ string, args []string, _ RunOpts) ([]byte, error) {
				path := args[len(args)-1]
				if path == endpoint {
					return []byte("HTTP/2.0 422 Error\r\nX-Github-Request-Id: evidence-123\r\n\r\n{}"), &CommandError{Name: "gh", ExitCode: 1}
				}
				if path == "repos/acme/widget/rulesets?per_page=100" {
					return []byte(`[[{"id":7}]]`), nil
				}
				return []byte(`{}`), nil
			}}
			err := writeMergeRequirements(context.Background(), hub, filepath.Join(t.TempDir(), "merge.json"), time.Now(), "acme", "widget", "main")
			var failure *githubcli.RequestError
			if !errors.As(err, &failure) || failure.RequestID != "evidence-123" || failure.Diagnostic.Status != 422 {
				t.Fatalf("missing diagnostic: %v", err)
			}
		})
	}
}
