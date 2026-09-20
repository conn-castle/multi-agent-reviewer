package prepare

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
)

// Exercise the public preparation boundary: real Git and files, with only the
// external GitHub responses controlled. Failed reads must remain diagnosable.
func TestPrepareRetainsGitHubFailure(t *testing.T) {
	origin, base, head := localRepo(t)
	for _, endpoint := range []string{
		"repos/acme/widget",
		"repos/acme/widget/pulls/1",
		"repos/acme/widget/pulls/1/commits?per_page=100",
		"repos/acme/widget/pulls/1/reviews?per_page=100",
		"repos/acme/widget/commits/" + head + "/check-runs?filter=all&per_page=100",
		"repos/acme/widget/commits/" + head + "/status",
		"repos/acme/widget/commits/" + head + "/statuses?per_page=100",
		"graphql",
	} {
		for _, status := range []int{401, 422} {
			t.Run(fmt.Sprintf("%s/%d", endpoint, status), func(t *testing.T) {
				stub := githubStub(t, base, head)
				run := func(ctx context.Context, name string, args []string, opts RunOpts) ([]byte, error) {
					if name == "gh" && (args[len(args)-1] == endpoint || endpoint == "graphql" && strings.Contains(strings.Join(args, " "), "graphql")) {
						return []byte(fmt.Sprintf("HTTP/2.0 %d Error\r\nX-Github-Request-Id: request-42\r\n\r\n{\"message\":\"test failure\",\"unlisted_field\":\"PRIVATE_RESPONSE\"}", status)), &CommandError{Name: "gh", ExitCode: 1, Stderr: []byte("PRIVATE_STDERR")}
					}
					return stub(ctx, name, args, opts)
				}
				work := t.TempDir()
				_, err := Prepare(context.Background(), Request{RunID: "abcdefghijklmnop", Owner: "acme", Name: "widget", PullNumber: 1, ReviewerIDs: []string{"codex"}, WorkDir: work}, Deps{Run: run, RemoteURL: func(string, string) string { return origin }})
				var cause *githubcli.RequestError
				if !errors.As(err, &cause) || cause.RequestID != "request-42" || cause.Diagnostic.Status != status || !strings.Contains(err.Error(), strings.Split(endpoint, "?")[0]) {
					t.Fatalf("missing safe request diagnosis: %v", err)
				}
				if strings.Contains(err.Error(), "PRIVATE_RESPONSE") || strings.Contains(err.Error(), "PRIVATE_STDERR") {
					t.Fatal("raw response leaked into error")
				}
				if _, err := os.Stat(filepath.Join(work, "run-manifest.json")); !os.IsNotExist(err) {
					t.Fatal("failed preparation produced completion manifest")
				}
			})
		}
	}
}

func TestPrepareDoesNotFetchMergePolicy(t *testing.T) {
	origin, base, head := localRepo(t)
	stub := githubStub(t, base, head)
	run := func(ctx context.Context, name string, args []string, opts RunOpts) ([]byte, error) {
		if name == "gh" {
			path := args[len(args)-1]
			if strings.Contains(path, "/protection") || strings.Contains(path, "/rulesets") {
				t.Fatalf("unnecessary merge-policy request: %s", path)
			}
		}
		return stub(ctx, name, args, opts)
	}
	work := t.TempDir()
	result, err := Prepare(context.Background(), Request{RunID: "abcdefghijklmnop", Owner: "acme", Name: "widget", PullNumber: 1, ReviewerIDs: []string{"codex"}, WorkDir: work}, Deps{Run: run, RemoteURL: func(string, string) string { return origin }})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(work, "context", "merge-requirements.json")); !os.IsNotExist(err) {
		t.Fatal("preparation retained merge-policy context")
	}
	readme, err := os.ReadFile(filepath.Join(work, "context", "README.md"))
	if err != nil || strings.Contains(string(readme), "merge-requirements") || strings.Contains(string(result.ManifestBytes), "merge-requirements") {
		t.Fatal("reviewer handoff still advertises merge-policy context", err)
	}
}

func TestPrepareRetainsMalformedResponseIdentity(t *testing.T) {
	origin, base, head := localRepo(t)
	for _, endpoint := range []string{"repos/acme/widget", "repos/acme/widget/pulls/1", "repos/acme/widget/pulls/1/commits?per_page=100", "graphql"} {
		t.Run(endpoint, func(t *testing.T) {
			stub := githubStub(t, base, head)
			run := func(ctx context.Context, name string, args []string, opts RunOpts) ([]byte, error) {
				if name == "gh" && (args[len(args)-1] == endpoint || endpoint == "graphql" && strings.Contains(strings.Join(args, " "), "graphql")) {
					// Syntactically valid JSON with the wrong resource shape exercises
					// preparation's validation, not only the HTTP client's JSON check.
					return []byte(`"PRIVATE_RESPONSE"`), nil
				}
				return stub(ctx, name, args, opts)
			}
			work := t.TempDir()
			_, err := Prepare(context.Background(), Request{RunID: "abcdefghijklmnop", Owner: "acme", Name: "widget", PullNumber: 1, ReviewerIDs: []string{"codex"}, WorkDir: work}, Deps{Run: run, RemoteURL: func(string, string) string { return origin }})
			var cause *githubcli.RequestError
			if !errors.As(err, &cause) || cause.ResponseSHA256 == "" || cause.ResponseBytes == 0 || !strings.Contains(err.Error(), strings.Split(endpoint, "?")[0]) || strings.Contains(err.Error(), "PRIVATE_RESPONSE") {
				t.Fatalf("missing or unsafe invalid-response diagnosis: %v", err)
			}
			if _, err := os.Stat(filepath.Join(work, "run-manifest.json")); !os.IsNotExist(err) {
				t.Fatal("invalid response published completion")
			}
		})
	}
}
