package artifacts

import (
	"context"
	"crypto/tls"
	"errors"
	"log/slog"
	"net/http/httptrace"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go/tracing"
)

// This state contains only fixed phase names, counters and durations. Never
// retain SDK properties, URLs, addresses, headers, credentials or error text.
// httptrace callbacks can run concurrently with the operation returning.
type s3TransportTrace struct {
	mu       sync.Mutex
	start    time.Time
	phases   map[string]transportPhase
	last     string
	requests int
	reused   bool
}

type transportPhase struct {
	ElapsedMS  int64 `json:"elapsed_ms"`
	Count      int   `json:"count,omitempty"`
	Started    int   `json:"started,omitempty"`
	Completed  int   `json:"completed,omitempty"`
	Failed     int   `json:"failed,omitempty"`
	DurationMS int64 `json:"duration_ms,omitempty"`
}

type transportTraceKey struct{}
type uploadAttemptKey struct{}

func (t *s3TransportTrace) begin(name string) func() {
	start := time.Now()
	t.mu.Lock()
	p := t.phases[name]
	p.Started++
	p.ElapsedMS = time.Since(t.start).Milliseconds()
	t.phases[name], t.last = p, name
	t.mu.Unlock()
	return func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		p := t.phases[name]
		p.Completed++
		p.DurationMS += time.Since(start).Milliseconds()
		t.phases[name] = p
	}
}

func (t *s3TransportTrace) mark(name string, failed bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	p := t.phases[name]
	p.Count++
	p.ElapsedMS = time.Since(t.start).Milliseconds()
	if failed {
		p.Failed++
	}
	t.phases[name], t.last = p, name
}

// observeS3 adds local phase observation to the real SDK operation, including
// time spent resolving credentials before an HTTP request even exists.
func observeS3(ctx context.Context) (context.Context, func(*s3.Options)) {
	t := &s3TransportTrace{start: time.Now(), phases: make(map[string]transportPhase)}
	ctx = context.WithValue(ctx, transportTraceKey{}, t)

	return ctx, func(o *s3.Options) {
		base := o.TracerProvider
		if base == nil {
			base = tracing.NopTracerProvider{}
		}
		o.TracerProvider = phaseTracerProvider{TracerProvider: base, state: t}
	}
}

func (t *s3TransportTrace) clientTrace() *httptrace.ClientTrace {
	// HTTP hooks have no operation IDs, so retain aggregate milestones rather
	// than pairing concurrent DNS/connect callbacks by potentially secret hosts.
	return &httptrace.ClientTrace{
		GetConn: func(string) { t.mark("connection_acquire_started", false) },
		GotConn: func(info httptrace.GotConnInfo) {
			t.mu.Lock()
			t.reused = info.Reused
			t.mu.Unlock()
			t.mark("connection_acquired", false)
		},
		DNSStart:          func(httptrace.DNSStartInfo) { t.mark("dns_started", false) },
		DNSDone:           func(info httptrace.DNSDoneInfo) { t.mark("dns_completed", info.Err != nil) },
		ConnectStart:      func(string, string) { t.mark("connect_started", false) },
		ConnectDone:       func(_, _ string, err error) { t.mark("connect_completed", err != nil) },
		TLSHandshakeStart: func() { t.mark("tls_started", false) },
		TLSHandshakeDone:  func(_ tls.ConnectionState, err error) { t.mark("tls_completed", err != nil) },
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			t.mu.Lock()
			if info.Err == nil {
				t.requests++
			}
			t.mu.Unlock()
			t.mark("request_written", info.Err != nil)
		},
		GotFirstResponseByte: func() { t.mark("first_response_byte", false) },
	}
}

type phaseTracerProvider struct {
	tracing.TracerProvider
	state *s3TransportTrace
}

func (p phaseTracerProvider) Tracer(scope string, opts ...tracing.TracerOption) tracing.Tracer {
	return phaseTracer{Tracer: p.TracerProvider.Tracer(scope, opts...), state: p.state}
}

type phaseTracer struct {
	tracing.Tracer
	state *s3TransportTrace
}

func (t phaseTracer) StartSpan(ctx context.Context, name string, opts ...tracing.SpanOption) (context.Context, tracing.Span) {
	ctx, span := t.Tracer.StartSpan(ctx, name, opts...)
	phase := ""
	switch name {
	case "ResolveAuthScheme":
		phase = "auth_scheme"
	case "GetIdentity":
		phase = "credentials"
	case "ResolveEndpoint":
		phase = "endpoint"
	case "SignRequest":
		phase = "signing"
	case "DoHTTPRequest":
		phase = "http_request"
		// Attach network hooks only to the S3 request. The root SDK context also
		// reaches credential providers, which can make their own HTTP calls.
		ctx = httptrace.WithClientTrace(ctx, t.state.clientTrace())
	}
	if phase == "" {
		return ctx, span
	}
	end := t.state.begin(phase)
	return ctx, phaseSpan{Span: span, end: sync.OnceFunc(func() { end(); span.End() })}
}

type phaseSpan struct {
	tracing.Span
	end func()
}

func (s phaseSpan) End() { s.end() }

func transportAttrs(ctx context.Context) []any {
	t, _ := ctx.Value(transportTraceKey{}).(*s3TransportTrace)
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	phases := make(map[string]transportPhase, len(t.phases))
	for k, v := range t.phases {
		phases[k] = v
	}
	cause := "none"
	switch {
	case errors.Is(context.Cause(ctx), errAttemptDeadline):
		cause = "attempt_deadline"
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		cause = "caller_deadline"
	case errors.Is(ctx.Err(), context.Canceled):
		cause = "caller_cancelled"
	}
	attrs := []any{"s3_elapsed_ms", time.Since(t.start).Milliseconds(), "s3_last_phase", t.last, "s3_phases", phases, "s3_requests_written", t.requests, "s3_connection_reused", t.reused, "deadline_cause", cause}
	if attempt, ok := ctx.Value(uploadAttemptKey{}).(int); ok {
		attrs = append(attrs, "upload_attempt", attempt)
	}
	return attrs
}

// transportSummary is transportAttrs without the per-phase detail.
func transportSummary(ctx context.Context) slog.Attr {
	attrs := transportAttrs(ctx)
	summary := make([]any, 0, len(attrs))
	for i := 0; i+1 < len(attrs); i += 2 {
		if attrs[i] != "s3_phases" {
			summary = append(summary, attrs[i], attrs[i+1])
		}
	}
	return slog.Group("", summary...)
}
