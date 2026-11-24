// Package logctx writes structured logs with process identity and correlation
// attributes. Entry points install Start as their slog default. Use With to
// attach identifiers where they become known and context-aware slog calls to
// carry those identifiers into shared code. Use CauseOf to attach failure
// facts. An error-valued attribute contributes its Go type.
package logctx

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync/atomic"
)

const (
	Component              = "component"
	RunID                  = "run_id"
	Generation             = "generation"
	ProviderAttemptID      = "provider_attempt_id"
	ConsolidationAttemptID = "normalization_attempt_id"
	LaunchAttempt          = "launch_attempt"
	ReviewerID             = "reviewer_id"
	Provider               = "provider"
	TaskARN                = "task_arn"
	LambdaRequestID        = "lambda_request_id"
	HTTPRequestID          = "http_request_id"
	CodeBuildBuildID       = "codebuild_build_id"
)

type key struct{}

// With returns a context whose correlation attributes are those of ctx plus
// args, given as slog key/value pairs or slog.Attr values. A key already in
// ctx is replaced. Attributes with an empty key, or whose value is an empty
// string, are ignored (they neither attach nor replace an existing value), so
// callers can pass identifiers that are not known yet.
// Values must be MAR-validated identifiers, never external text.
func With(ctx context.Context, args ...any) context.Context {
	// Unknown identifiers are dropped first, so they neither attach nor
	// replace a value ctx already carries.
	var added []slog.Attr
	for _, a := range slog.Group("", args...).Value.Group() {
		if a.Key == "" || (a.Value.Kind() == slog.KindString && a.Value.String() == "") || contains(added, a.Key) {
			continue
		}
		added = append(added, a)
	}
	prior := Attrs(ctx)
	merged := make([]slog.Attr, 0, len(prior)+len(added))
	for _, a := range prior {
		if !contains(added, a.Key) {
			merged = append(merged, a)
		}
	}
	merged = append(merged, added...)
	return context.WithValue(ctx, key{}, merged)
}

// Attrs returns the correlation attributes attached to ctx. The caller must
// not modify the returned slice.
func Attrs(ctx context.Context) []slog.Attr {
	if ctx == nil {
		return nil
	}
	attrs, _ := ctx.Value(key{}).([]slog.Attr)
	return attrs
}

// derivableExecution reports whether a phase record's execution ARN is the
// review workflow execution named by its own run ID and generation, so the
// record can omit it. Legacy names, other workflows and any mismatch keep it.
func derivableExecution(attrs []slog.Attr) bool {
	values := map[string]string{}
	for _, a := range attrs {
		switch a.Key {
		case RunID, Generation, "execution_arn":
			values[a.Key] = a.Value.Resolve().String()
		}
	}
	arn, run, generation := values["execution_arn"], values[RunID], values[Generation]
	parts := strings.Split(arn, ":")
	if arn == "" || run == "" || generation == "" || len(parts) != 8 || !strings.Contains(parts[6], "ReviewMachine") {
		return false
	}
	if generation == "0" {
		return parts[7] == run
	}
	return parts[7] == "resume-"+run+"-"+generation
}

func contains(attrs []slog.Attr, k string) bool {
	for _, a := range attrs {
		if a.Key == k {
			return true
		}
	}
	return false
}

// handler writes JSON records and owns their attribute layout:
//   - Top-level keys are unique. The built-in time, level and msg, the process
//     component and attributes bound with With before any group take
//     precedence, followed by record attributes (or the open group) and then
//     context correlation attributes. A later top-level attribute with a name
//     already written is dropped; this includes a group named like a bound
//     or built-in field. The one exception: a group (opened with WithGroup or
//     passed to a logging call) named like a context correlation field is
//     dropped so the field is written; a scalar record attribute still wins
//     over the context.
//   - Context correlation attributes are always top-level, whatever group is
//     open.
//   - Under WithGroup, record attributes and attributes bound with With after
//     the group was opened are nested under the group. A group opened with
//     WithGroup and a group attribute passed to a logging call are filtered the
//     same way: empty identity values are dropped, then first wins. A group
//     with no attributes is omitted.
//   - An empty value of a known identity field is dropped, so it never hides
//     the context's value.
//   - Error attributes are written as their dynamic type. Callers can attach
//     typed failure facts with CauseOf.
type handler struct {
	inner  slog.Handler // JSON writer with nothing bound
	top    []slog.Attr  // component and attributes bound before any group
	groups []group      // open groups, outermost first
}

type group struct {
	name  string
	attrs []slog.Attr // bound with With after the group was opened
}

// Start installs the process logger using the installation's log level. Call
// it before any logging and before the process starts work or registers
// cleanup: an invalid level is logged at Error and the process exits with
// status 2. Pass stderr for a process whose stdout carries a protocol.
func Start(w io.Writer, component string, attrs ...any) {
	var level slog.Level
	value, set := os.LookupEnv("MAR_LOG_LEVEL")
	switch {
	case !set || value == "INFO":
		level = slog.LevelInfo
	case value == "DEBUG":
		level = slog.LevelDebug
	case value == "WARN":
		level = slog.LevelWarn
	case value == "ERROR":
		level = slog.LevelError
	default:
		// The rejected value is screened: a credential set in the wrong
		// variable must not reach the log.
		newLogger(w, component, slog.LevelError).With(attrs...).Error("log_level_invalid",
			"mar_log_level", Token(value), "allowed", "DEBUG INFO WARN ERROR")
		os.Exit(2)
	}
	slog.SetDefault(newLogger(w, component, level).With(attrs...))
}

// New writes JSON records at INFO and above with the given process component
// and context correlation. Use Start to configure a process logger.
func New(w io.Writer, component string) *slog.Logger {
	return newLogger(w, component, slog.LevelInfo)
}

func newLogger(w io.Writer, component string, level slog.Level) *slog.Logger {
	if component == "" {
		panic("log component must be set")
	}
	inner := slog.NewJSONHandler(w, &slog.HandlerOptions{
		Level: level,
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			if len(groups) == 0 && a.Key == slog.TimeKey {
				return slog.String(a.Key, a.Value.Time().UTC().Format("2006-01-02T15:04:05.000000000Z"))
			}
			return a
		},
	})
	return slog.New(&handler{inner: inner, top: []slog.Attr{slog.String(Component, component)}})
}

func (h *handler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.inner.Enabled(ctx, level)
}

func (h *handler) Handle(ctx context.Context, r slog.Record) error {
	var recordAttrs []slog.Attr
	r.Attrs(func(a slog.Attr) bool {
		recordAttrs = append(recordAttrs, a)
		return true
	})
	// Build the open groups from the innermost outward.
	content := recordAttrs
	for i := len(h.groups) - 1; i >= 0; i-- {
		level := merge(nil, h.groups[i].attrs, content)
		content = nil
		if len(level) > 0 {
			content = []slog.Attr{slog.Attr{Key: h.groups[i].name, Value: slog.GroupValue(level...)}}
		}
	}
	// A group never displaces a context correlation field of the same name.
	correlation := merge(nil, Attrs(ctx))
	content = slices.DeleteFunc(merge(nil, content), func(a slog.Attr) bool {
		return a.Value.Kind() == slog.KindGroup && contains(correlation, a.Key)
	})
	builtins := []slog.Attr{slog.Bool(slog.TimeKey, true), slog.Bool(slog.LevelKey, true), slog.Bool(slog.MessageKey, true)}
	top := merge(builtins, h.top, content, correlation)[len(builtins):]
	if r.Level == slog.LevelInfo && r.Message == PublishPhaseMessage {
		// The ECS log stream already identifies the task. Keep the run ID
		// so operators can find that stream without repeating the task ARN.
		top = slices.DeleteFunc(top, func(a slog.Attr) bool {
			switch a.Key {
			case Component, RunID, "operation", "phase", "duration_ms", "outcome":
				return false
			}
			return true
		})
	} else if r.Level == slog.LevelInfo && r.Message == PhaseMessage && derivableExecution(top) {
		top = slices.DeleteFunc(top, func(a slog.Attr) bool { return a.Key == "execution_arn" })
	}
	out := slog.NewRecord(r.Time, r.Level, r.Message, r.PC)
	out.AddAttrs(top...)
	if err := h.inner.Handle(ctx, out); err != nil {
		return err
	}
	if r.Level >= slog.LevelError && ctx != nil {
		if written, _ := ctx.Value(invocationErrorKey{}).(*atomic.Bool); written != nil {
			written.Store(true)
		}
	}
	return nil
}

func (h *handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	out := &handler{inner: h.inner, top: h.top, groups: h.groups}
	if len(h.groups) == 0 {
		builtins := []slog.Attr{slog.Bool(slog.TimeKey, true), slog.Bool(slog.LevelKey, true), slog.Bool(slog.MessageKey, true)}
		out.top = merge(builtins, h.top, attrs)[len(builtins):]
		return out
	}
	out.groups = append([]group(nil), h.groups...)
	last := &out.groups[len(out.groups)-1]
	last.attrs = merge(nil, last.attrs, attrs)
	return out
}

func (h *handler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	return &handler{inner: h.inner, top: h.top, groups: append(append([]group(nil), h.groups...), group{name: name})}
}

// merge returns a new slice holding fixed and then, in order, every attribute
// of lists whose key is not already present. Inline groups are expanded first.
func merge(fixed []slog.Attr, lists ...[]slog.Attr) []slog.Attr {
	out := append([]slog.Attr(nil), fixed...)
	for _, list := range lists {
		for _, a := range list {
			visit(a, func(a slog.Attr) {
				if !emptyIdentity(a) && !contains(out, a.Key) {
					out = append(out, a)
				}
			})
		}
	}
	return out
}

// visit expands inline groups so their keys follow the same precedence as
// directly added attributes.
func visit(a slog.Attr, add func(slog.Attr)) {
	// Resolution reports a panicking or endlessly nested LogValuer as an error
	// value, which is screened like any other.
	a.Value = guardError(guardError(a.Value).Resolve())
	if a.Value.Kind() == slog.KindGroup {
		group := a.Value.Group()
		if len(group) == 0 {
			return
		}
		if a.Key == "" {
			for _, child := range group {
				visit(child, add)
			}
			return
		}
		// The same filtering and first-wins as a group opened with WithGroup.
		children := merge(nil, group)
		if len(children) == 0 {
			return
		}
		a.Value = slog.GroupValue(children...)
	}
	if !a.Equal(slog.Attr{}) {
		add(a)
	}
}

// Unknown identities do not obscure a known value from the context.
func emptyIdentity(a slog.Attr) bool {
	switch a.Key {
	case RunID, Provider, ReviewerID, ProviderAttemptID, ConsolidationAttemptID, TaskARN,
		LambdaRequestID, HTTPRequestID, CodeBuildBuildID, "attempt_id", "execution_arn",
		"github_request_id", "service_request_id":
		return a.Value.Kind() == slog.KindString && a.Value.String() == ""
	default:
		return false
	}
}

// guardedLogValuer screens each step of slog's bounded resolution, including
// an error returned by a LogValuer that is not itself an error.
type guardedLogValuer struct{ slog.LogValuer }

func (g guardedLogValuer) LogValue() slog.Value { return guardError(g.LogValuer.LogValue()) }

func guardError(value slog.Value) slog.Value {
	if err, ok := value.Any().(error); ok {
		return slog.StringValue(fmt.Sprintf("%T", err))
	}
	if value.Kind() == slog.KindLogValuer {
		return slog.AnyValue(guardedLogValuer{value.LogValuer()})
	}
	return value
}
