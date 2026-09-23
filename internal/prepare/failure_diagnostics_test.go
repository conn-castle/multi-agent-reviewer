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
	} {
		for _, status := range []int{401, 422} {
			t.Run(fmt.Sprintf("%s/%d", endpoint, status), func(t *testing.T) {
				stub := githubStub(t, base, head)
				run := func(ctx context.Context, name string, args []string, opts RunOpts) ([]byte, error) {
					if name == "gh" && args[len(args)-1] == endpoint {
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

func TestPrepareFetchesOnlyIdentityAndProducesRequiredArtifacts(t *testing.T) {
	origin, base, head := localRepo(t)
	stub := githubStub(t, base, head)
	run := func(ctx context.Context, name string, args []string, opts RunOpts) ([]byte, error) {
		if name == "gh" {
			path := args[len(args)-1]
			if path != "repos/acme/widget" && path != "repos/acme/widget/pulls/1" {
				t.Fatalf("unnecessary GitHub request: %s", path)
			}
		}
		return stub(ctx, name, args, opts)
	}
	work := t.TempDir()
	result, err := Prepare(context.Background(), Request{RunID: "abcdefghijklmnop", Owner: "acme", Name: "widget", PullNumber: 1, ReviewerIDs: []string{"codex"}, WorkDir: work}, Deps{Run: run, RemoteURL: func(string, string) string { return origin }})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(work, "context")); !os.IsNotExist(err) {
		t.Fatal("preparation created unused context")
	}
	if len(result.Manifest.Artifacts) != 2 || result.Manifest.Artifacts[0].Path != "checkout.tar.gz" || result.Manifest.Artifacts[1].Path != "diff.patch" {
		t.Fatalf("unexpected prepared artifacts: %+v", result.Manifest.Artifacts)
	}
}

func TestPrepareRetainsMalformedResponseIdentity(t *testing.T) {
	origin, base, head := localRepo(t)
	for _, endpoint := range []string{"repos/acme/widget", "repos/acme/widget/pulls/1"} {
		t.Run(endpoint, func(t *testing.T) {
			stub := githubStub(t, base, head)
			run := func(ctx context.Context, name string, args []string, opts RunOpts) ([]byte, error) {
				if name == "gh" && args[len(args)-1] == endpoint {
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

// A failed mechanical diff says why: output over the command output limit is
// distinct from a git exit, and neither copies git output into the message.
func TestPrepareDiffFailureNamesOverflowAndExitCode(t *testing.T) {
	origin, base, head := localRepo(t)
	for _, tc := range []struct {
		name string
		fail *CommandError
		want string
	}{
		{name: "output over limit", fail: &CommandError{Name: "git", ExitCode: 0, StdoutOverflow: true, Stderr: []byte("PRIVATE_STDERR")}, want: "mechanical diff could not be produced: git output exceeds the preparation command output limit"},
		{name: "git exit", fail: &CommandError{Name: "git", ExitCode: 128, Stderr: []byte("PRIVATE_STDERR")}, want: "mechanical diff could not be produced (git exit code 128)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := githubStub(t, base, head)
			run := func(ctx context.Context, name string, args []string, opts RunOpts) ([]byte, error) {
				if name == "git" && len(args) > 0 && args[0] == "diff" {
					return []byte("PRIVATE_DIFF"), tc.fail
				}
				return stub(ctx, name, args, opts)
			}
			_, err := Prepare(context.Background(), Request{RunID: "abcdefghijklmnop", Owner: "acme", Name: "widget", PullNumber: 1, ReviewerIDs: []string{"codex"}, WorkDir: t.TempDir()}, Deps{Run: run, RemoteURL: func(string, string) string { return origin }})
			var command *CommandError
			if err == nil || err.Error() != tc.want || !errors.As(err, &command) {
				t.Fatalf("err=%v want %q", err, tc.want)
			}
			if strings.Contains(err.Error(), "PRIVATE") {
				t.Fatalf("git output leaked: %v", err)
			}
		})
	}
}
