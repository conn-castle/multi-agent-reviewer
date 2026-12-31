package reviewer

import (
	"context"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
)

// CompletionReserve covers the steps that save output and commit the result
// when shutdown succeeds, using each step's full bound once. The cutoff can
// meet a dispatch launch in flight, which keeps its 30-second bound
// (normalize/dispatch.go), or interrupt an al dispatch wait, whose 2 seconds
// of TERM grace, 4-second wait delay, 4-second process-group sweep and 20 ms
// poll take 10.02 seconds (process.go, termination_linux.go); a launch in
// flight leaves no wait to interrupt, so charge the larger, 30. Detached close
// gets 30 seconds plus the same 10.02 seconds of subprocess shutdown.
// Capture's drain timer gets 45 seconds and its index 45 (evidence.go). Then
// come 4 seconds plus a 20 ms poll for the container UID sweep, 30 for result
// uploads, 15 for the callback and one for the exit margin
// (termination_linux.go, stage/common.go, ecscompletion/root.go). Saving a
// refreshed credential can wait 10 for the store lock (authstate.go), and
// rereading an incomplete one half a second (evidence.go). Round 220.54
// seconds up.
//
// The full worst-case sum of existing bounds rounds up to 421 seconds.
// The reserve excludes launch recovery, the deferred second close, and
// credential release. Diagnostic follower joins, detached
// dispatch copies to EOF, and the drain's wait for its uploader after the
// drain timer cancels it have no deadline of their own and are expected to
// take well under a second on local disk. The existing hard exit ends any
// shutdown overrun.
const CompletionReserve = 221 * time.Second

// ReserveStopReason names the native-work cutoff where its bound is created.
const ReserveStopReason = "deadline_reserve"

// NativeDeadlineError is the failure every stage kind records when native
// work fails or would start after the reserve's bound has fired: a timeout
// carrying that bound's stop reason, whatever the adapter returned.
func NativeDeadlineError(work context.Context, provider string) error {
	return &Error{Provider: provider, Phase: "native_work", Classification: TimedOut, Reason: logctx.StopReason(work), Message: "the provider did not finish within the time allowed", Cause: work.Err()}
}

// ReserveFailure replaces failed's primary failure with the reserve timeout
// and keeps every other classified failure attached, in order. The primary is
// the first failure in failed's tree, classified or not; when it is
// unclassified, every classified failure in the tree is kept.
func ReserveFailure(work context.Context, provider string, failed error) error {
	err := NativeDeadlineError(work, provider)
	primary := true
	var walk func(error)
	walk = func(e error) {
		for e != nil {
			if typed, ok := e.(*Error); ok {
				if !primary {
					err = WithSecondary(err, typed)
				}
				primary = false
				return
			}
			switch u := e.(type) {
			case interface{ Unwrap() []error }:
				for _, child := range u.Unwrap() {
					walk(child)
				}
				return
			case interface{ Unwrap() error }:
				e = u.Unwrap()
			default:
				primary = false
				return
			}
		}
		// A chain that ends without a classified failure was unclassified.
		primary = false
	}
	walk(failed)
	return err
}

// ReserveEnded reports whether the native-work cutoff has ended work.
func ReserveEnded(work context.Context) bool {
	return work.Err() != nil && logctx.StopReason(work) == ReserveStopReason
}
