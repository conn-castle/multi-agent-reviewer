// Package logctx carries correlation attributes (run_id, lambda_request_id,
// reviewer_id, ...) in a context.Context so records emitted deep in shared
// code (artifacts, retry, githubcli) identify the caller's work without every
// package threading identifiers through its API.
//
// Callers attach identifiers once, where they become known:
//
//	ctx = logctx.With(ctx, "run_id", runID, "lambda_request_id", id)
//
// and every entrypoint installs the production logger, which is this handler
// over slog's JSON handler:
//
//	slog.SetDefault(logctx.NewJSONLogger(os.Stdout))
//
// Only records logged with a context (slog.InfoContext, slog.Log(ctx, ...),
// logger.ErrorContext, ...) receive the attributes. An attribute the record or
// the logger (logger.With) already sets wins over the context copy, so no key
// is emitted twice. The package has no internal imports so any package can use
// it.
package logctx

import (
	"context"
	"io"
	"log/slog"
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

func contains(attrs []slog.Attr, k string) bool {
	for _, a := range attrs {
		if a.Key == k {
			return true
		}
	}
	return false
}

// Handler adds the context's correlation attributes to each record before
// passing it to the wrapped handler. Under logger.WithGroup the attributes
// land inside the open group, like any other record attribute; MAR does not
// open groups on its loggers.
type Handler struct {
	inner slog.Handler
	// keys set through WithAttrs, which take precedence over context copies.
	fixed []string
}

// NewJSONLogger is the production logger: JSON records on w with the
// context's correlation attributes. Lambdas write to stdout; CLIs and
// containers write to stderr so stdout stays reserved for their output.
// Logging tests install it over a buffer.
func NewJSONLogger(w io.Writer) *slog.Logger {
	return slog.New(NewHandler(slog.NewJSONHandler(w, nil)))
}

// NewHandler wraps inner (in production, slog.NewJSONHandler).
func NewHandler(inner slog.Handler) *Handler {
	return &Handler{inner: inner}
}

func (h *Handler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.inner.Enabled(ctx, level)
}

func (h *Handler) Handle(ctx context.Context, r slog.Record) error {
	attrs := Attrs(ctx)
	if len(attrs) == 0 {
		return h.inner.Handle(ctx, r)
	}
	present := make(map[string]bool, r.NumAttrs()+len(h.fixed))
	for _, k := range h.fixed {
		present[k] = true
	}
	r.Attrs(func(a slog.Attr) bool {
		present[a.Key] = true
		return true
	})
	out := r.Clone()
	for _, a := range attrs {
		if !present[a.Key] {
			out.AddAttrs(a)
		}
	}
	return h.inner.Handle(ctx, out)
}

func (h *Handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	fixed := append([]string(nil), h.fixed...)
	for _, a := range attrs {
		fixed = append(fixed, a.Key)
	}
	return &Handler{inner: h.inner.WithAttrs(attrs), fixed: fixed}
}

func (h *Handler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	// Record attributes now land inside the group, apart from earlier keys.
	return &Handler{inner: h.inner.WithGroup(name)}
}
