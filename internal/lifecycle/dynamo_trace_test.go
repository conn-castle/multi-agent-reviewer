package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http/httptrace"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

// A per-fixture flight recorder: no HTTP client/transport replacement, request
// data, header dumps or error messages. SDK defaults and retries stay intact.
type dynamoTrace struct {
	fixture           string
	socketTimeoutGate bool
	mu                sync.Mutex
	start             time.Time
	calls             atomic.Uint64
	anomalies         atomic.Uint64
	events            [256]string
	total             uint64
}

func newDynamoTrace(t *testing.T, table string) *dynamoTrace {
	d := &dynamoTrace{start: time.Now(), fixture: table, socketTimeoutGate: os.Getenv("AWS_ENABLE_DEFAULT_SOCKET_TIMEOUT_2026") == "true"}

	// Registered before fixture deletion so cleanup failures are included too.
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		for _, line := range d.snapshot() {
			t.Log("dynamodb trace:", line)
		}
	})
	return d
}

func (d *dynamoTrace) record(format string, args ...any) {
	line := fmt.Sprintf("utc=%s elapsed=%s %s", time.Now().UTC().Format(time.RFC3339Nano), time.Since(d.start), fmt.Sprintf(format, args...))
	if len(line) > 1024 {
		line = line[:1024]
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.events[d.total%uint64(len(d.events))] = line
	d.total++
}

// Emit anomalies even when SDK retries recover, with bounded output per fixture.
func (d *dynamoTrace) anomaly(format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	if len(line) > 1024 {
		line = line[:1024]
	}
	d.record("%s", line)
	if d.anomalies.Add(1) <= 16 {
		fmt.Fprintf(os.Stderr, "dynamodb anomaly: fixture=%s %s\n", d.fixture, line)
	}
}

func (d *dynamoTrace) snapshot() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	start := uint64(0)
	if d.total > uint64(len(d.events)) {
		start = d.total - uint64(len(d.events))
	}
	lines := []string{fmt.Sprintf("fixture=%s socket_timeout_gate=%t events=%d retained=%d", d.fixture, d.socketTimeoutGate, d.total, d.total-start)}
	for i := start; i < d.total; i++ {
		lines = append(lines, d.events[i%uint64(len(d.events))])
	}
	return lines
}

// Only error types are safe here: dependency errors can contain request data.
func dynamoErrorTypes(err error) string {
	var kinds []string
	for i := 0; err != nil && i < 8; i++ {
		kinds = append(kinds, fmt.Sprintf("%T", err))
		err = errors.Unwrap(err)
	}
	return strings.Join(kinds, "/")
}

func dynamoContext(ctx context.Context) string {
	deadline, has := ctx.Deadline()
	return fmt.Sprintf("deadline_set=%t deadline=%s ctx_error=%T ctx_cause=%T canceled=%t deadline_exceeded=%t", has, deadline.UTC().Format(time.RFC3339Nano), ctx.Err(), context.Cause(ctx), errors.Is(ctx.Err(), context.Canceled), errors.Is(ctx.Err(), context.DeadlineExceeded))
}

type dynamoAttemptKey struct{}

func (d *dynamoTrace) install(stack *middleware.Stack) error {
	call := d.calls.Add(1)
	attempt := 0
	// Inside Retry: each invocation observes one actual SDK attempt.
	err := stack.Finalize.Insert(middleware.FinalizeMiddlewareFunc("LoopbackDynamoTrace", func(ctx context.Context, in middleware.FinalizeInput, next middleware.FinalizeHandler) (middleware.FinalizeOutput, middleware.Metadata, error) {
		attempt++
		label := fmt.Sprintf("call=%d op=%s attempt=%d", call, middleware.GetOperationName(ctx), attempt)
		ctx = context.WithValue(ctx, dynamoAttemptKey{}, label)
		ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
			GotConn: func(info httptrace.GotConnInfo) {
				d.record("%s conn reused=%t idle=%t idle_time=%s local=%s remote=%s", label, info.Reused, info.WasIdle, info.IdleTime, info.Conn.LocalAddr(), info.Conn.RemoteAddr())
			},
			WroteRequest: func(info httptrace.WroteRequestInfo) {
				d.record("%s wrote_request errors=%s", label, dynamoErrorTypes(info.Err))
				if info.Err != nil {
					d.anomaly("%s request_write %s", label, dynamoSafeClass(info.Err))
				}
			},
			GotFirstResponseByte: func() { d.record("%s first_byte", label) },
		})
		d.record("%s begin %s", label, dynamoContext(ctx))
		out, metadata, err := next.HandleFinalize(ctx, in)
		d.record("%s end errors=%s %s", label, dynamoErrorTypes(err), dynamoContext(ctx))
		return out, metadata, err
	}), "Retry", middleware.After)
	if err != nil {
		return err
	}
	// Immediately inside the operation deserializer, before it reads/closes the
	// returned body. This counts bytes without buffering or consuming ahead.
	return stack.Deserialize.Insert(middleware.DeserializeMiddlewareFunc("LoopbackDynamoBody", func(ctx context.Context, in middleware.DeserializeInput, next middleware.DeserializeHandler) (middleware.DeserializeOutput, middleware.Metadata, error) {
		out, metadata, err := next.HandleDeserialize(ctx, in)
		label, _ := ctx.Value(dynamoAttemptKey{}).(string)
		if response, ok := out.RawResponse.(*smithyhttp.Response); ok && response.Response != nil {
			d.record("%s headers status=%d request_id=%q content_length=%d", label, response.StatusCode, response.Header.Get("x-amzn-RequestId"), response.ContentLength)
			if response.Body != nil {
				response.Body = &dynamoTraceBody{ReadCloser: response.Body, trace: d, ctx: ctx, label: label, expected: response.ContentLength}
			}
		}
		return out, metadata, err
	}), "OperationDeserializer", middleware.After)
}

type dynamoTraceBody struct {
	io.ReadCloser
	trace    *dynamoTrace
	ctx      context.Context
	label    string
	bytes    atomic.Int64
	expected int64
}

func (b *dynamoTraceBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.bytes.Add(int64(n))
	if err != nil && !errors.Is(err, io.EOF) {
		b.trace.anomaly("%s body_read bytes=%d expected=%d %s", b.label, b.bytes.Load(), b.expected, dynamoSafeClass(err))
	}
	if err != nil {
		b.trace.record("%s body_read bytes=%d errors=%s %s", b.label, b.bytes.Load(), dynamoErrorTypes(err), dynamoContext(b.ctx))
	}
	return n, err
}
func (b *dynamoTraceBody) Close() error {
	if b.expected > 0 && b.bytes.Load() < b.expected {
		var pcs [20]uintptr
		n := runtime.Callers(2, pcs[:])
		frames := runtime.CallersFrames(pcs[:n])
		names := []string{}
		for {
			f, more := frames.Next()
			names = append(names, f.Function)
			if !more {
				break
			}
		}
		b.trace.anomaly("%s early_body_close bytes=%d expected=%d stack=%s", b.label, b.bytes.Load(), b.expected, strings.Join(names, ";"))
	}
	err := b.ReadCloser.Close()
	b.trace.record("%s body_close bytes=%d errors=%s", b.label, b.bytes.Load(), dynamoErrorTypes(err))
	return err
}

// Safe fixed categories only; no request, header, URL, credential or arbitrary error text.
func dynamoSafeClass(err error) string {
	labels := []string{}
	for _, s := range []struct {
		name string
		err  error
	}{{"net_closed", net.ErrClosed}, {"eof", io.EOF}, {"unexpected_eof", io.ErrUnexpectedEOF}, {"closed_pipe", io.ErrClosedPipe}, {"context_canceled", context.Canceled}, {"context_deadline", context.DeadlineExceeded}, {"os_deadline", os.ErrDeadlineExceeded}} {
		if errors.Is(err, s.err) {
			labels = append(labels, s.name)
		}
	}
	for depth, e := 0, err; e != nil && depth < 8; depth, e = depth+1, errors.Unwrap(e) {
		text := e.Error()
		switch {
		case strings.HasPrefix(text, "http: ContentLength="):
			labels = append(labels, "http_content_length_mismatch")
		case text == "http: invalid Read on closed Body":
			labels = append(labels, "http_read_closed_body")
		case text == "http: invalid Write on closed Body":
			labels = append(labels, "http_write_closed_body")
		case text == "use of closed network connection":
			labels = append(labels, "closed_network_connection")
		case text == "http: server closed idle connection":
			labels = append(labels, "http_server_closed_idle")
		case text == "net/http: request canceled":
			labels = append(labels, "http_request_canceled")
		}
	}
	return "types=" + dynamoErrorTypes(err) + " sentinels=" + strings.Join(labels, ",")
}
