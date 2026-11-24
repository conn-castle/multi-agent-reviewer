package findings

import (
	"context"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

type agentFunc func(context.Context, Request) error

func (f agentFunc) Run(ctx context.Context, req Request) error { return f(ctx, req) }

// reserveBound bounds native work as the stage does at its cutoff.
func reserveBound(ctx context.Context, after time.Duration) context.Context {
	bounded, cancel := context.WithTimeout(ctx, after)
	_ = cancel
	return logctx.WithDeadlineStopReason(bounded, ctx, reviewer.ReserveStopReason)
}

// nativeTimeoutBound bounds native work as a native timeout does.
func nativeTimeoutBound(ctx context.Context, after time.Duration) context.Context {
	bounded, cancel := context.WithTimeout(ctx, after)
	_ = cancel
	return logctx.WithDeadlineStopReason(bounded, ctx, "native_timeout")
}

func reserveSource() ProviderSource {
	return ProviderSource{Provider: "claude", ReviewerID: "opus-low", Model: "opus", Attempt: "a1", Classification: "success", Body: []byte("The cache never expires.\n")}
}

// A model call that fails after the reserve's bound fired records the reserve
// timeout whatever the agent returned; a native timeout keeps the agent's
// failure, and a success after the cutoff stays a success.
func TestModelCallAfterReserveRecordsReserveTimeout(t *testing.T) {
	failAtBound := agentFunc(func(ctx context.Context, _ Request) error {
		<-ctx.Done()
		// A failure an agent can return when its bound ends it.
		return &reviewer.Error{Classification: reviewer.LaunchFailed, Phase: "dispatch", Message: "native process could not start"}
	})
	succeedAfterBound := &coreAgent{entries: func(src string) []coreEntry {
		return []coreEntry{coreFinding(src, src, "### Cache never expires\n\nEntries are never expired.")}
	}}
	for _, tc := range []struct {
		name  string
		bound func(context.Context) context.Context
		agent Agent
		check func(t *testing.T, result PipelineResult, err error)
	}{
		{"reserve", func(ctx context.Context) context.Context { return reserveBound(ctx, time.Minute) }, failAtBound, func(t *testing.T, _ PipelineResult, err error) {
			var got *reviewer.Error
			if !asError(err, &got) || got.Classification != reviewer.TimedOut || got.Phase != "native_work" || got.Reason != reviewer.ReserveStopReason || strings.Contains(err.Error(), "\n") {
				t.Fatalf("error = %v, want the reserve timeout", err)
			}
		}},
		{"native_timeout", func(ctx context.Context) context.Context {
			return nativeTimeoutBound(reserveBound(ctx, 2*time.Minute), time.Minute)
		}, failAtBound, func(t *testing.T, _ PipelineResult, err error) {
			var got *reviewer.Error
			if !asError(err, &got) || got.Classification != reviewer.LaunchFailed || got.Phase != "dispatch" {
				t.Fatalf("error = %v, want the agent's own failure", err)
			}
		}},
		{"success_after_cutoff", func(ctx context.Context) context.Context { return reserveBound(ctx, time.Minute) }, agentFunc(func(ctx context.Context, req Request) error {
			<-ctx.Done()
			return succeedAfterBound.Run(ctx, req)
		}), func(t *testing.T, result PipelineResult, err error) {
			if err != nil || len(result.Findings) != 1 {
				t.Fatalf("success after the cutoff = %d findings, %v", len(result.Findings), err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			work := coreWork(t)
			synctest.Test(t, func(t *testing.T) {
				work.NativeWork = tc.bound(context.Background())
				result, err := RunNormalize(context.Background(), tc.agent, work, reserveSource())
				tc.check(t, result, err)
			})
		})
	}
}

func asError(err error, target **reviewer.Error) bool {
	e, ok := err.(*reviewer.Error)
	*target = e
	return ok
}

// flipContext is cancelled exactly between callModel's stage-context check
// and its native-work check.
type flipContext struct {
	context.Context
	once sync.Once
	done chan struct{}
	mu   sync.Mutex
	gone bool
}

func newFlipContext() *flipContext {
	return &flipContext{Context: context.Background(), done: make(chan struct{})}
}

func (c *flipContext) Done() <-chan struct{} { return c.done }

func (c *flipContext) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gone {
		return context.Canceled
	}
	if pc, _, _, ok := runtime.Caller(1); ok && strings.HasSuffix(runtime.FuncForPC(pc).Name(), "findings.callModel") {
		c.gone = true
		close(c.done)
	}
	return nil
}

// An ordinary cancellation between callModel's two checks takes main's path,
// with or without a reserve, whether native work is the stage context
// (fixtures) or bounded by the cutoff (hosted work).
func TestCancellationBetweenModelCallChecksTakesMainPath(t *testing.T) {
	// The reserve bound learns of its custom parent's cancellation
	// asynchronously, so the agent waits for it.
	agent := agentFunc(func(ctx context.Context, _ Request) error {
		<-ctx.Done()
		return ctx.Err()
	})
	outcome := func(native func(context.Context) context.Context) (reviewer.Classification, string) {
		ctx := newFlipContext()
		work := coreWork(t)
		if native != nil {
			work.NativeWork = native(ctx)
		}
		_, err := RunNormalize(ctx, agent, work, reserveSource())
		if !ctx.gone {
			t.Fatal("cancellation did not fall between the checks")
		}
		return reviewer.Classify(err), reviewer.FailureMessage(err)
	}
	wantClass, wantMessage := outcome(nil)
	if wantClass == reviewer.TimedOut {
		t.Fatalf("main's path recorded %s", wantClass)
	}
	for name, native := range map[string]func(context.Context) context.Context{
		"stage context": func(ctx context.Context) context.Context { return ctx },
		"reserve bound": func(ctx context.Context) context.Context { return reserveBound(ctx, time.Hour) },
	} {
		if class, message := outcome(native); class != wantClass || message != wantMessage {
			t.Fatalf("%s: %s %q, want main's %s %q", name, class, message, wantClass, wantMessage)
		}
	}
}

// A model call failure carrying a secondary failure, returned after the
// reserve fired, returns the reserve timeout as its primary failure and keeps
// the secondary failure as main does when a native timeout ends the call.
// TestModelCallReserveTimeoutKeepsSecondaryFailures and consolidation record only the primary failure, as on main, so
// the returned error is where the secondary failure is kept.
func TestModelCallReserveTimeoutKeepsSecondaryFailures(t *testing.T) {
	cleanup := &reviewer.Error{Classification: reviewer.NativeFailed, Phase: "dispatch-close", Message: "Agent Layer could not confirm the worker stopped"}
	agent := agentFunc(func(ctx context.Context, _ Request) error {
		<-ctx.Done()
		return reviewer.WithSecondary(&reviewer.Error{Classification: reviewer.LaunchFailed, Phase: "dispatch", Message: "native process could not start"}, cleanup)
	})
	call := func(bound func(context.Context) context.Context) error {
		work := coreWork(t)
		var err error
		synctest.Test(t, func(t *testing.T) {
			work.NativeWork = bound(context.Background())
			_, err = RunNormalize(context.Background(), agent, work, reserveSource())
		})
		return err
	}
	err := call(func(ctx context.Context) context.Context { return reserveBound(ctx, time.Minute) })
	mainErr := call(func(ctx context.Context) context.Context {
		return nativeTimeoutBound(reserveBound(ctx, 2*time.Minute), time.Minute)
	})
	var primary *reviewer.Error
	if !asError(reviewer.PrimaryFailure(err), &primary) || primary.Phase != "native_work" || primary.Reason != reviewer.ReserveStopReason || reviewer.Classify(err) != reviewer.TimedOut {
		t.Fatalf("primary failure = %v, want the reserve timeout", err)
	}
	if got, want := reviewer.SecondaryFailures(err), reviewer.SecondaryFailures(mainErr); len(got) != 1 || got[0] != cleanup || len(want) != 1 || want[0] != cleanup {
		t.Fatalf("secondary failures = %v, want main's %v", got, want)
	}
}

// When the failure's primary is unclassified (a raw deadline from setup joined
// with the deferred credential check, as the dispatch findings agent combines
// them), the reserve timeout replaces that primary and keeps the classified
// credential failure.
func TestModelCallReserveTimeoutKeepsFailureBehindUnclassifiedPrimary(t *testing.T) {
	credential := &reviewer.Error{Classification: reviewer.LaunchFailed, Phase: "auth-source", Message: "native credential writer replaced the shared credential link; authentication storage requires attention"}
	agent := agentFunc(func(ctx context.Context, _ Request) error {
		<-ctx.Done()
		return reviewer.CombineRunAuthCheck(context.DeadlineExceeded, credential)
	})
	work := coreWork(t)
	var err error
	synctest.Test(t, func(t *testing.T) {
		work.NativeWork = reserveBound(context.Background(), time.Minute)
		_, err = RunNormalize(context.Background(), agent, work, reserveSource())
	})
	var primary *reviewer.Error
	if !asError(reviewer.PrimaryFailure(err), &primary) || primary.Phase != "native_work" || primary.Reason != reviewer.ReserveStopReason {
		t.Fatalf("primary failure = %v, want the reserve timeout", err)
	}
	if got := reviewer.SecondaryFailures(err); len(got) != 1 || got[0] != credential {
		t.Fatalf("secondary failures = %v, want the credential failure", got)
	}
}
