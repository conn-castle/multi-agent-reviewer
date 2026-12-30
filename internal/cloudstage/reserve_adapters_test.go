package cloudstage

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// adapterReview is what one hosted review records.
type adapterReview struct {
	Outcome    Outcome
	Reason     any
	Diagnostic any
	Ran        bool
}

// adapterReviews runs hosted reviews of one provider over one verified
// snapshot. Each review runs its adapter with the given runner under the
// stage context bound returns, on the fake clock when fake is set.
func adapterReviews(t *testing.T, provider string) func(bound func(context.Context) context.Context, runner reviewer.Runner, fake bool) adapterReview {
	t.Helper()
	review := recordedReviews(t, provider)
	return func(bound func(context.Context) context.Context, runner reviewer.Runner, fake bool) adapterReview {
		t.Helper()
		r, _, _ := review(bound, runner, fake)
		return r
	}
}

// recordedReviews is adapterReviews that also returns each review's
// review_completion record and committed manifest failure.
func recordedReviews(t *testing.T, provider string) func(bound func(context.Context) context.Context, runner reviewer.Runner, fake bool) (adapterReview, map[string]any, string) {
	t.Helper()
	const attempt = "providerattempt1"
	base := hostedSnapshotFor(t, provider, attempt)
	raw, err := json.Marshal(ReviewRequest{RunID: "abcdefghijklmnop", Bucket: "mar-dev-bucket", Provider: provider, ProviderAttemptID: attempt})
	if err != nil {
		t.Fatal(err)
	}
	return func(bound func(context.Context) context.Context, runner reviewer.Runner, fake bool) (adapterReview, map[string]any, string) {
		t.Helper()
		var r adapterReview
		store := newMemStore()
		for key, body := range base.Objects {
			store.Objects[key] = body
		}
		useTaskWorkRoot(t)
		restoreWritable(t, taskWorkRoot)
		auth := t.TempDir()
		credential := filepath.Join(auth, reviewer.CredentialRelPaths(provider)[0])
		if err := os.MkdirAll(filepath.Dir(credential), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(credential, []byte(`{"token":"synthetic","providers":{"meta":{"mechanism":"oauth","access_token":"synthetic"}}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		runtime := t.TempDir()
		host := Host{Store: store, PrepareRuntime: func() error { return nil }, ReviewerConfig: func(string) (reviewer.Config, error) {
			return reviewer.Config{Binary: "/bin/true", AuthSource: auth, Runtime: runtime, Runner: runnerFunc(func(ctx context.Context, spec reviewer.ProcessSpec) (reviewer.ProcessResult, error) {
				r.Ran = true
				return runner.Run(ctx, spec)
			})}, nil
		}}
		records := logctxtest.Capture(t, "cloudstage")
		review := func(t *testing.T) {
			out, err := Review(bound(context.Background()), raw, host)
			if err != nil {
				t.Fatal(err)
			}
			r.Outcome = Outcome{Status: out.Status, Classification: out.Classification, Phase: out.Phase, Message: out.Message}
		}
		if fake {
			synctest.Test(t, review)
		} else {
			review(t)
		}
		completion := logctxtest.OnlyRecord(t, records.Bytes(), "review_completion")
		r.Reason, r.Diagnostic = completion["reason"], completion["diagnostic"]
		manifest := storedReviewResult(t, store, "abcdefghijklmnop", provider, attempt).Manifest
		return r, completion, manifest.Failure
	}
}

// recorded adds the one-line diagnostic review_completion carries.
func recorded(provider string, r adapterReview) adapterReview {
	r.Diagnostic = provider + " " + r.Outcome.Phase + ": " + r.Outcome.Classification + ": " + r.Outcome.Message
	return r
}

// reserveTimeout is what a review records once the reserve's bound has fired.
var reserveTimeout = adapterReview{Outcome: Outcome{Status: StatusRecorded, Classification: "timed_out", Phase: "native_work", Message: "the provider did not finish within the time allowed"}, Reason: "deadline_reserve", Ran: true}

// mainTimeout is what main records when a native timeout stops review.
func mainTimeout(phase string) adapterReview {
	return adapterReview{Outcome: Outcome{Status: StatusRecorded, Classification: "timed_out", Phase: phase, Message: "review deadline exceeded"}, Reason: "review_deadline_exceeded", Ran: true}
}

// mainLaunchFailure is what main records when a native timeout prevents start.
var mainLaunchFailure = adapterReview{Outcome: Outcome{Status: StatusRecorded, Classification: "launch_failed", Phase: "process", Message: "the provider's tool could not start; check that it is installed and executable in the MAR worker image"}, Ran: true}

// Once the reserve's bound has fired, a failed review records the reserve
// timeout whatever its adapter returns, at process start and mid-run. A native
// timeout at the same points records what main records (taken from main), and
// a failure before the cutoff keeps its own classification.
func TestReserveFiredRecordsReserveTimeoutForEveryAdapter(t *testing.T) {
	start := runnerFunc(func(ctx context.Context, spec reviewer.ProcessSpec) (reviewer.ProcessResult, error) {
		<-ctx.Done()
		return reviewer.NativeRunner{}.Run(ctx, spec)
	})
	midRun := runnerFunc(func(ctx context.Context, _ reviewer.ProcessSpec) (reviewer.ProcessResult, error) {
		<-ctx.Done()
		// NativeRunner's result when its context ends a running process.
		return reviewer.ProcessResult{}, ctx.Err()
	})
	exits := runnerFunc(func(context.Context, reviewer.ProcessSpec) (reviewer.ProcessResult, error) {
		return reviewer.ProcessResult{ExitCode: 2}, nil
	})
	reserve := func(ctx context.Context) context.Context { return WithNativeDeadline(ctx, time.Now().Add(time.Minute)) }
	// The native timeout comes first; the reserve is installed, as in ECS.
	native := func(ctx context.Context) context.Context {
		return nativeTimeout(time.Minute)(WithNativeDeadline(ctx, time.Now().Add(2*time.Minute)))
	}
	for _, tc := range []struct {
		provider, phase string
		mainStart       adapterReview
	}{
		{reviewer.Codex, "exec-review", mainLaunchFailure},
		{reviewer.Claude, "print-review", mainLaunchFailure},
		// Antigravity classifies an ended context itself, before or after start.
		{reviewer.Antigravity, "print", mainTimeout("print")},
		{reviewer.Grok, "single", mainLaunchFailure},
		{reviewer.Muse, "exec", mainLaunchFailure},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			review := adapterReviews(t, tc.provider)
			for _, point := range []struct {
				name         string
				runner       reviewer.Runner
				underTimeout adapterReview
			}{
				{"start", start, tc.mainStart},
				{"mid-run", midRun, mainTimeout(tc.phase)},
			} {
				if got, want := review(reserve, point.runner, true), recorded(tc.provider, reserveTimeout); got != want {
					t.Errorf("%s under the reserve = %+v, want %+v", point.name, got, want)
				}
				if got, want := review(native, point.runner, true), recorded(tc.provider, point.underTimeout); got != want {
					t.Errorf("%s under the native timeout = %+v, want main's %+v", point.name, got, want)
				}
			}
			own := recorded(tc.provider, adapterReview{Outcome: Outcome{Status: StatusRecorded, Classification: "native_failed", Phase: tc.phase, Message: "the provider's tool stopped with an error"}, Reason: "native_exit_nonzero", Ran: true})
			own.Diagnostic = own.Diagnostic.(string) + " (exit code 2)"
			if got := review(reserve, exits, true); got != own {
				t.Errorf("failure before the cutoff = %+v, want its own %+v", got, own)
			}
		})
	}
}

// Grok configures Git before it starts its process. A cutoff during that
// setup records the reserve timeout; a native timeout there records main's
// launch failure. The setup runs a real process, so this uses the real clock
// and checks that the bound fired during setup.
func TestReserveDuringGrokSetupRecordsReserveTimeout(t *testing.T) {
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	marker := filepath.Join(dir, "configuring")
	script := "#!/bin/sh\nif [ \"$1\" = config ] && [ \"$2\" = --file ]; then : > " + marker + "; exec sleep 600; fi\nexec " + git + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	review := adapterReviews(t, reviewer.Grok)
	unused := runnerFunc(func(context.Context, reviewer.ProcessSpec) (reviewer.ProcessResult, error) {
		t.Error("Grok started its process after its setup failed")
		return reviewer.ProcessResult{}, nil
	})
	const bound = 3 * time.Second
	notStarted := func(r adapterReview) adapterReview { r.Ran = false; return r }
	for _, tc := range []struct {
		name  string
		bound func(context.Context) context.Context
		want  adapterReview
	}{
		{"deadline_reserve", func(ctx context.Context) context.Context { return WithNativeDeadline(ctx, time.Now().Add(bound)) }, recorded(reviewer.Grok, notStarted(reserveTimeout))},
		{"native_timeout", func(ctx context.Context) context.Context {
			return nativeTimeout(bound)(WithNativeDeadline(ctx, time.Now().Add(2*bound)))
		}, recorded(reviewer.Grok, adapterReview{Outcome: Outcome{Status: StatusRecorded, Classification: "launch_failed", Phase: "runtime", Message: "MAR could not prepare Git settings for Grok; check the task's disk space and permissions"}})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_ = os.Remove(marker)
			got := review(tc.bound, unused, false)
			if _, err := os.Stat(marker); err != nil {
				t.Fatalf("review did not reach Grok's setup before the bound: %v", err)
			}
			if got != tc.want {
				t.Fatalf("outcome = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// A review whose native process succeeds after the cutoff records success.
func TestReviewSucceedingAfterCutoffRecordsSuccess(t *testing.T) {
	ran := false
	_, raw, host := hostedReviewRun(t, runnerFunc(func(ctx context.Context, spec reviewer.ProcessSpec) (reviewer.ProcessResult, error) {
		<-ctx.Done()
		ran = true
		// The native process finishes its review after the cutoff.
		return reviewer.NativeRunner{}.Run(context.WithoutCancel(ctx), spec)
	}))
	synctest.Test(t, func(t *testing.T) {
		out, err := Review(WithNativeDeadline(context.Background(), time.Now().Add(time.Minute)), raw, host)
		if err != nil || !ran || out.Classification != string(reviewer.Success) {
			t.Fatalf("outcome = %+v, %v (native process ran: %t), want success", out, err, ran)
		}
	})
}

// A review failure carrying a secondary failure, returned after the reserve
// fired, records the reserve timeout and keeps the secondary failure as main
// records it: the same review_completion entry and manifest failure text as
// when a native timeout ends the same review.
func TestReserveTimeoutKeepsSecondaryFailures(t *testing.T) {
	review := recordedReviews(t, reviewer.Codex)
	// The native process loses its shared credential link before its bound
	// ends it; the adapter joins that failure behind its own.
	loses := runnerFunc(func(ctx context.Context, spec reviewer.ProcessSpec) (reviewer.ProcessResult, error) {
		<-ctx.Done()
		if _, err := (credentialLossRunner{reviewer.Codex}).Run(ctx, spec); err != nil {
			return reviewer.ProcessResult{}, err
		}
		return reviewer.ProcessResult{}, ctx.Err()
	})
	got, completion, failure := review(func(ctx context.Context) context.Context {
		return WithNativeDeadline(ctx, time.Now().Add(time.Minute))
	}, loses, true)
	if want := recorded(reviewer.Codex, reserveTimeout); got != want {
		t.Fatalf("outcome = %+v, want %+v", got, want)
	}
	_, mainCompletion, mainFailure := review(func(ctx context.Context) context.Context {
		return nativeTimeout(time.Minute)(WithNativeDeadline(ctx, time.Now().Add(2*time.Minute)))
	}, loses, true)
	secondaries, _ := completion["secondary_failures"].([]any)
	if len(secondaries) != 1 || !reflect.DeepEqual(completion["secondary_failures"], mainCompletion["secondary_failures"]) {
		t.Fatalf("secondary_failures = %v, want main's %v", completion["secondary_failures"], mainCompletion["secondary_failures"])
	}
	_, mainSecondary, _ := strings.Cut(mainFailure, "; ")
	if want := got.Diagnostic.(string) + "; " + mainSecondary; !strings.Contains(mainSecondary, "could not confirm that this provider's updated sign-in was saved") || failure != want {
		t.Fatalf("manifest failure = %q, want %q", failure, want)
	}
}
