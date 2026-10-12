package prepare

import (
	"context"
	"errors"
	"os"
	"strings"
	"syscall"
	"testing"
)

func TestPrepareFetchRecovery(t *testing.T) {
	for _, tc := range []struct {
		name, stderr        string
		failures, wantCalls int
		success             bool
	}{
		{"gateway", "fatal: URL returned error: 503", 1, 2, true},
		{"reset", "fatal: connection reset by peer", 1, 2, true},
		{"exhausted", "fatal: Connection timed out", 3, 3, false},
		{"permission", "fatal: Authentication failed", 1, 1, false},
		{"missing", "fatal: not our ref", 1, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			origin, base, head := localRepo(t)
			stub := githubStub(t, base, head)
			calls := 0
			run := func(ctx context.Context, name string, args []string, opts RunOpts) ([]byte, error) {
				if name == "git" && strings.Contains(strings.Join(args, " "), "fetch") {
					// Block the optional pull-ref path so the missing base cannot be
					// recovered from objects fetched by another route in failure cases.
					if strings.Contains(strings.Join(args, " "), "refs/pull/") {
						return nil, &CommandError{Name: "git", ExitCode: 128, Stderr: []byte("missing ref")}
					}
					if args[len(args)-1] == "+"+base+":refs/mar/base" {
						calls++
						if calls <= tc.failures {
							return nil, &CommandError{Name: "git", ExitCode: 128, Stderr: []byte(tc.stderr + " PRIVATE_URL_TOKEN")}
						}
					}
				}
				return stub(ctx, name, args, opts)
			}
			_, err := Prepare(context.Background(), Request{RunID: "abcdefghijklmnop", Owner: "acme", Name: "widget", PullNumber: 1, ReviewerIDs: []string{"codex"}, WorkDir: t.TempDir()}, Deps{Run: run, RemoteURL: func(string, string) string { return origin }})
			if calls != tc.wantCalls || (err == nil) != tc.success {
				t.Fatalf("calls=%d err=%v", calls, err)
			}
			if err != nil {
				var cause *fetchFailure
				if !errors.As(err, &cause) || strings.Contains(err.Error(), "PRIVATE_URL_TOKEN") {
					t.Fatalf("lost/unsafe fetch cause: %v", err)
				}
			}
		})
	}
}

func TestPrepareCapacityFetchDoesNotRetryTransportSymptoms(t *testing.T) {
	if _, err := os.Stat("/dev/full"); os.IsNotExist(err) {
		t.Skip("requires /dev/full kernel ENOSPC")
	}
	for _, symptom := range []string{"early EOF", "remote end hung up unexpectedly", "Connection timed out; URL returned error: 503"} {
		t.Run(symptom, func(t *testing.T) {
			origin, base, head := localRepo(t)
			stub := githubStub(t, base, head)
			calls := 0
			run := func(ctx context.Context, name string, args []string, opts RunOpts) ([]byte, error) {
				if name == "git" && strings.Contains(strings.Join(args, " "), "fetch") {
					calls++
					f, err := os.OpenFile("/dev/full", os.O_WRONLY, 0)
					if err != nil {
						t.Fatal(err)
					}
					_, err = f.Write([]byte("fetch pack"))
					_ = f.Close()
					if !errors.Is(err, syscall.ENOSPC) {
						t.Fatal("missing kernel ENOSPC", err)
					}
					return nil, &CommandError{Name: "git", ExitCode: 128, Stderr: []byte("No space left on device; " + symptom), Cause: err}
				}
				return stub(ctx, name, args, opts)
			}
			_, err := Prepare(context.Background(), Request{RunID: "abcdefghijklmnop", Owner: "acme", Name: "widget", PullNumber: 1, ReviewerIDs: []string{"codex"}, WorkDir: t.TempDir()}, Deps{Run: run, RemoteURL: func(string, string) string { return origin }})
			if !errors.Is(err, syscall.ENOSPC) || calls != 1 {
				t.Fatalf("capacity fetch retried or lost errno: calls=%d error=%v", calls, err)
			}
		})
	}
}
