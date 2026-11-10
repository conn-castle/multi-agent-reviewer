package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http/httptrace"
	"os"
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
				response.Body = &dynamoTraceBody{ReadCloser: response.Body, trace: d, ctx: ctx, label: label}
			}
		}
		return out, metadata, err
	}), "OperationDeserializer", middleware.After)
}

type dynamoTraceBody struct {
	io.ReadCloser
	trace *dynamoTrace
	ctx   context.Context
	label string
	bytes atomic.Int64
}

func (b *dynamoTraceBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.bytes.Add(int64(n))
	if err != nil {
		b.trace.record("%s body_read bytes=%d errors=%s %s", b.label, b.bytes.Load(), dynamoErrorTypes(err), dynamoContext(b.ctx))
	}
	return n, err
}
func (b *dynamoTraceBody) Close() error {
	err := b.ReadCloser.Close()
	b.trace.record("%s body_close bytes=%d errors=%s", b.label, b.bytes.Load(), dynamoErrorTypes(err))
	return err
}
