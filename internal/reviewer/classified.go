package reviewer

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"strings"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
)

// Closed termination classifications recorded in safe manifests.
const (
	Success                Classification = "success"
	InvalidRequest         Classification = "invalid_request"
	AuthenticationRequired Classification = "authentication_required"
	LaunchFailed           Classification = "launch_failed"
	NativeFailed           Classification = "native_failed"
	UsageLimit             Classification = "usage_limit"
	InvalidOutput          Classification = "invalid_output"
	CredentialDetected     Classification = "credential_detected"
	TimedOut               Classification = "timed_out"
	Cancelled              Classification = "cancelled"
	ArtifactTransfer       Classification = "artifact_transfer_failed"
)

// Classification is a closed failure/success label. It never includes native
// streams or credential material.
type Classification string

// Error is a secret-safe classified failure. Error() contains only provider,
// phase, classification, and a short safe message.
//
// Reason is an optional stable snake_case slug that separates failures sharing
// one classification and phase (for example renderer_stall versus
// native_exit_nonzero). Invocation is the 1-based native invocation that
// failed when a provider runs more than one. Both are for structured logs
// only; manifests never serialize them.
type Error struct {
	Cause           error
	DiscardedSHA256 string
	Provider        string
	Classification  Classification
	Phase           string
	Message         string
	Reason          string
	Invocation      int
	ExitCode        *int
	Signal          string
}

func (e *Error) Unwrap() error { return e.Cause }

// AuthoredFailure marks a MAR-constructed error whose Error() text is written
// from allowlisted fields rather than copied from a subprocess or SDK.
type AuthoredFailure interface {
	error
	AuthoredFailure()
}

func (e *Error) AuthoredFailure() {}

// FailureMessage is suitable for a private manifest and a rendered diagnostic.
// Only MAR's classified, credential-screened messages are retained, not arbitrary
// subprocess/SDK errors. The original chain remains available to its caller.
func FailureMessage(err error) string {
	if err == nil {
		return ""
	}
	var message string
	var authored AuthoredFailure
	if errors.As(err, &authored) {
		message = authored.Error()
	} else if msg, ok := artifacts.ServiceMessage(err); ok {
		message = msg
	}
	if message != "" && len(message) <= 2048 && SafeDiagnostic([]byte(message)) && !ContainsCredential([]byte(message)) {
		return message
	}
	return "an unexpected error occurred; check the MAR logs for details"
}

// SecondaryFailures returns the classified failures in err after the primary
// one (the first that errors.As finds), in the same depth-first order: for
// example a shared-credential failure joined behind a native failure. A
// classified failure's own cause chain belongs to it and is not searched.
func SecondaryFailures(err error) []*Error {
	var found []*Error
	var walk func(error)
	walk = func(e error) {
		for e != nil {
			if typed, ok := e.(*Error); ok {
				found = append(found, typed)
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
				return
			}
		}
	}
	walk(err)
	if len(found) < 2 {
		return nil
	}
	return found[1:]
}

// FailureSummary is FailureMessage of err followed by each distinct secondary
// classified failure's message, "; " separated and bounded to the 2048-byte
// manifest diagnostic limit, so a joined failure (such as a lost shared
// credential behind a native failure) is not dropped from the record.
func FailureSummary(err error) string {
	message := FailureMessage(err)
	for _, secondary := range SecondaryFailures(err) {
		extra := FailureMessage(secondary)
		if strings.Contains(message, extra) {
			continue
		}
		if len(message)+len("; ")+len(extra) > 2048 {
			break
		}
		message += "; " + extra
	}
	return message
}

// WithSecondary fixes the primary classification before joining a diagnostic
// failure. A diagnostic timeout must not replace a native failure, or vice versa.
func WithSecondary(primary, secondary error) error {
	if primary == nil {
		return secondary
	}
	if secondary == nil {
		return primary
	}
	var typed *Error
	if !errors.As(primary, &typed) {
		primary = &Error{Classification: Classify(primary), Phase: "execution", Message: "the run failed; check the MAR logs for details", Cause: primary}
	}
	return &secondaryError{primary: primary, secondary: secondary}
}

// secondaryError is WithSecondary's join. Its text and Unwrap order match
// errors.Join, so errors.Is/As still reach both failures; PrimaryFailure can
// tell which one is the primary.
type secondaryError struct{ primary, secondary error }

func (e *secondaryError) Error() string   { return errors.Join(e.primary, e.secondary).Error() }
func (e *secondaryError) Unwrap() []error { return []error{e.primary, e.secondary} }

// PrimaryFailure views err without every secondary that WithSecondary joined,
// anywhere in its tree, so errors.Is/As describe the primary failure alone:
// a later timing, evidence or cleanup deadline must not relabel it. Ordinary
// joins and wrappers keep all their causes. err itself is unchanged.
func PrimaryFailure(err error) error {
	primary, _ := withoutSecondaries(err)
	return primary
}

func withoutSecondaries(err error) (error, bool) {
	switch e := err.(type) {
	case nil:
		return nil, false
	case *secondaryError:
		primary, _ := withoutSecondaries(e.primary)
		return primary, true
	case interface{ Unwrap() []error }:
		children := e.Unwrap()
		kept := make([]error, len(children))
		changed := false
		for i, child := range children {
			var childChanged bool
			kept[i], childChanged = withoutSecondaries(child)
			changed = changed || childChanged
		}
		if !changed {
			return err, false
		}
		return primaryView{node: err, causes: kept}, true
	case interface{ Unwrap() error }:
		cause, changed := withoutSecondaries(e.Unwrap())
		if !changed {
			return err, false
		}
		return primaryView{node: err, causes: []error{cause}}, true
	}
	return err, false
}

// primaryView keeps a wrapper's own identity and text while exposing only the
// causes that remain after removing secondaries.
type primaryView struct {
	node   error
	causes []error
}

func (v primaryView) Error() string   { return v.node.Error() }
func (v primaryView) Unwrap() []error { return v.causes }

func (v primaryView) Is(target error) bool {
	if is, ok := v.node.(interface{ Is(error) bool }); ok && is.Is(target) {
		return true
	}
	return target != nil && reflect.TypeOf(target).Comparable() && v.node == target
}

func (v primaryView) As(target any) bool {
	if as, ok := v.node.(interface{ As(any) bool }); ok && as.As(target) {
		return true
	}
	value := reflect.ValueOf(target)
	if value.Kind() != reflect.Pointer || value.IsNil() || !reflect.TypeOf(v.node).AssignableTo(value.Type().Elem()) {
		return false
	}
	value.Elem().Set(reflect.ValueOf(v.node))
	return true
}

func (e *Error) Error() string {
	if e == nil {
		return "reviewer error"
	}
	provider := e.Provider
	if provider == "" {
		provider = "reviewer"
	}
	phase := e.Phase
	if phase == "" {
		phase = "review"
	}
	message := e.Message
	if message == "" {
		message = string(e.Classification)
	}
	detail := ""
	if e.ExitCode != nil {
		detail = fmt.Sprintf(" (exit code %d)", *e.ExitCode)
	}
	if e.Signal != "" {
		detail += fmt.Sprintf(" (signal %s)", e.Signal)
	}
	return fmt.Sprintf("%s %s: %s: %s%s", provider, phase, e.Classification, message, detail)
}

func (e *Error) Is(target error) bool {
	other, ok := target.(*Error)
	if !ok || e == nil || other == nil {
		return false
	}
	if other.Classification != "" && e.Classification != other.Classification {
		return false
	}
	return true
}

// Classify maps an error to a closed classification. Unknown errors are native
// failures. Nil is success.
func Classify(err error) Classification {
	if err == nil {
		return Success
	}
	var classified *Error
	if errors.As(err, &classified) && classified.Classification != "" {
		return classified.Classification
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return TimedOut
	case errors.Is(err, context.Canceled):
		return Cancelled
	default:
		return NativeFailed
	}
}

func classified(provider, phase string, class Classification, message string) error {
	return &Error{Provider: provider, Classification: class, Phase: phase, Message: message}
}

// classifiedReason is classified with a stable Reason slug.
func classifiedReason(provider, phase string, class Classification, message, reason string) error {
	return &Error{Provider: provider, Classification: class, Phase: phase, Message: message, Reason: reason}
}

func classifyRunError(provider, phase string, err error) error {
	if err == nil {
		return nil
	}
	var classifiedErr *Error
	if errors.As(err, &classifiedErr) {
		if classifiedErr.Provider == "" {
			classifiedErr.Provider = provider
		}
		if classifiedErr.Phase == "" {
			classifiedErr.Phase = phase
		}
		return err
	}
	class, message, reason := NativeFailed, "the provider's tool failed", "native_process_failed"
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		class, message, reason = TimedOut, "review deadline exceeded", "review_deadline_exceeded"
	case errors.Is(err, context.Canceled):
		class, message, reason = Cancelled, "review cancelled", "review_cancelled"
	}
	return classifiedReason(provider, phase, class, message, reason)
}

// failureLabel is the "provider phase: classification: " prefix that Error adds
// to each failure in a saved summary.
var failureLabel = regexp.MustCompile(`(^|; )[a-z][a-z0-9_-]* [a-z][a-z0-9_-]*: (?:invalid_request|authentication_required|launch_failed|native_failed|usage_limit|invalid_output|credential_detected|timed_out|cancelled|artifact_transfer_failed): `)

// DiagnosticText is a saved failure summary without its machine-readable
// labels, for display to people. Logs and manifests keep the labels.
func DiagnosticText(failure string) string {
	return failureLabel.ReplaceAllString(failure, "$1")
}

// OutcomeText is MAR's common user-facing explanation of a recorded outcome.
// Unknown classifications receive guidance without exposing their raw value.
func OutcomeText(class string) string {
	switch class {
	case "success":
		return "finished successfully"
	case "pending":
		return "waiting to start"
	case "running":
		return "running"
	case "not_started":
		return "did not run"
	case "authentication_required":
		return "sign-in required — ask the operator to reconnect this provider in MAR Connections"
	case "usage_limit":
		return "subscription usage limit reached — reconnect another account in MAR management, wait for the provider allowance to reset, or update the subscription; this review will not retry automatically"
	case "timed_out":
		return "ran out of time before finishing — ask the operator to check the logs for this run"
	case "cancelled":
		return "cancelled"
	case "missing_outcome":
		return "stopped without saving a result — ask the operator to check the logs for this run"
	case "invalid_manifest":
		return "the saved result is damaged or does not match this run — ask the operator to check this run's saved files"
	case "launch_failed":
		return "could not finish because of a MAR setup problem — ask the operator to check the details and logs for this run"
	case "artifact_transfer_failed":
		return "MAR could not save or read this run's files in S3 — ask the operator to check S3 access and the logs for this run"
	case "credential_detected":
		return "output was withheld because it appeared to contain a credential — ask the operator to check for an exposed secret"
	case "invalid_output":
		return "the provider returned a result MAR could not use — ask the operator to check the logs for this run"
	case "native_failed":
		return nativeExitMessage + " — ask the operator to check the logs for this run"
	default:
		return "failed — ask the operator to check the logs for this run"
	}
}

// ProviderOutcomeText returns MAR's user-facing explanation for one reviewer
// attempt. Only a trusted MAR-authored startup failure for a reviewer that
// provably never began work receives the startup-specific explanation; every
// other outcome uses OutcomeText unchanged.
func ProviderOutcomeText(provider, class, failure string) string {
	if provider == Antigravity && class == string(NativeFailed) && antigravityStartupFailure.MatchString(failure) {
		return antigravityStartupOutcomeText
	}
	return OutcomeText(class)
}
