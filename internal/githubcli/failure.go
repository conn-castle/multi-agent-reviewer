package githubcli

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/textproto"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
)

// RequestError carries only allowlisted diagnostics. The raw subprocess streams
// stay private; wrapping this error cannot accidentally print headers or tokens.
type RequestError struct {
	Operation          string
	Endpoint           string
	Diagnostic         Diagnostic
	RequestID          string
	RetryAfter         string
	RateLimitRemaining string
	RateLimitReset     string
	Transport          string
	Cause              error
	ResponseSHA256     string
	ResponseBytes      int
}

func (e *RequestError) AuthoredFailure() {}

func (e *RequestError) Error() string { return e.render(func(value string) string { return value }) }

// LogDetail is the request diagnosis for log records: Error() with every value
// GitHub sent (request ID, rate-limit headers and the error's resource, field
// and code) screened by logctx.Token. Error() keeps the stored projection.
func (e *RequestError) LogDetail() string { return e.render(logctx.Token) }

// render formats the diagnosis, passing each value GitHub sent through screen.
func (e *RequestError) render(screen func(string) string) string {
	known := func(value string) string {
		if value == "" {
			return "unavailable"
		}
		return value
	}
	status := "unavailable"
	if e.Diagnostic.Status > 0 {
		status = fmt.Sprint(e.Diagnostic.Status)
	}
	return fmt.Sprintf("GitHub %s %s: %s; http_status=%s transport=%s request_id=%s retry_after=%s rate_remaining=%s rate_reset=%s response_bytes=%d response_sha256=%s", e.Operation, e.Endpoint, e.Diagnostic.render(screen), status, known(e.Transport), known(screen(e.RequestID)), known(screen(e.RetryAfter)), known(screen(e.RateLimitRemaining)), known(screen(e.RateLimitReset)), e.ResponseBytes, known(e.ResponseSHA256))
}

// InvalidResponseContext describes a successfully received but unusable
// response. reason is a trusted validation message, not a decoder error or API
// text. The github_invalid_response record is logged with ctx, so it carries
// the caller's correlation IDs (run_id, stage).
func InvalidResponseContext(ctx context.Context, operation, path string, raw []byte, reason string) error {
	return invalidResponse(ctx, operation, path, parseResponse(raw), reason)
}

func invalidResponse(ctx context.Context, operation, path string, resp response, reason string) error {
	e := requestFailure(operation, path, nil, resp)
	status := resp.statusOr(200)
	e.Diagnostic = Diagnostic{Status: status, Code: "invalid_response", Message: reason}
	e.Transport = "response_validation"
	slog.WarnContext(ctx, "github_invalid_response", "operation", operation, "endpoint", e.Endpoint, "github_request_id", logctx.Token(e.RequestID), "github_status", status, logctx.CauseOf(e).Attr())
	return e
}
func (e *RequestError) Unwrap() error { return e.Cause }

// http2ConnectionClosed matches the HTTP/2 connection errors that net/http does
// not export. Other codes, such as ENHANCE_YOUR_CALM, reject the request.
var http2ConnectionClosed = regexp.MustCompile(`^(http2: client connection lost$|http2: server sent GOAWAY and closed the connection; LastStreamID=\d+, ErrCode=(NO_ERROR|INTERNAL_ERROR),|stream error: stream ID \d+; (REFUSED_STREAM|INTERNAL_ERROR)(;|$))`)

// HTTPFailure shares the same safe diagnostics with the trusted direct HTTP
// clients (App token minting and Check reporting). No response headers outside
// this allowlist or token-bearing body fields survive.
func HTTPFailure(operation, path string, status int, headers http.Header, body []byte, cause error) error {
	e := requestFailure(operation, path, cause, response{})
	e.Diagnostic = ParseDiagnostic(status, body)
	// An error status takes precedence over a failure reading its body.
	switch {
	case status >= 300 || status > 0 && cause == nil:
		e.Transport = "http"
	case errors.Is(cause, syscall.ECONNRESET):
		e.Transport = "connection_reset"
	case errors.Is(cause, syscall.ECONNREFUSED):
		e.Transport = "connection_refused"
	case errors.Is(cause, io.EOF), errors.Is(cause, io.ErrUnexpectedEOF), errors.Is(cause, syscall.EPIPE):
		e.Transport = "connection_closed"
	case cause != nil && e.Transport == "unavailable":
		var u *url.Error
		if errors.As(cause, &u) {
			cause = u.Err
		}
		if cause != nil && http2ConnectionClosed.MatchString(cause.Error()) {
			e.Transport = "connection_closed"
		}
	}
	e.RequestID = clipToken(headers.Get("X-Github-Request-Id"), 128)
	e.RetryAfter = retryAfterHeader(headers.Get("Retry-After"))
	e.RateLimitRemaining = clipToken(headers.Get("X-Ratelimit-Remaining"), 32)
	e.RateLimitReset = clipToken(headers.Get("X-Ratelimit-Reset"), 32)
	return e
}

// RetryDelay returns the delay requested by GitHub, saturated at the largest
// representable duration. A missing, invalid, or expired value returns zero.
func (e *RequestError) RetryDelay() time.Duration {
	if when, err := time.Parse(time.RFC3339, e.RetryAfter); err == nil {
		return max(time.Until(when), 0)
	}
	if strings.Trim(e.RetryAfter, "0123456789") != "" {
		return 0
	}
	seconds, err := strconv.ParseUint(e.RetryAfter, 10, 64)
	if errors.Is(err, strconv.ErrRange) || seconds > uint64(math.MaxInt64/int64(time.Second)) {
		return time.Duration(math.MaxInt64)
	}
	return time.Duration(seconds) * time.Second
}

func retryAfterHeader(value string) string {
	value = strings.TrimSpace(value)
	if when, err := http.ParseTime(value); err == nil {
		return when.UTC().Format(time.RFC3339)
	}
	if len(value) > 64 && strings.Trim(value, "0123456789") == "" {
		value = strings.TrimLeft(value, "0")
		if len(value) > 64 {
			return strconv.FormatUint(math.MaxUint64, 10)
		}
	}
	return clipToken(value, 64)
}

// response is one captured gh --include output: the body without header
// frames and the last frame's headers (X-Mar-HTTP-Status carries its status).
type response struct {
	raw     []byte
	body    []byte
	headers textproto.MIMEHeader
}

func parseResponse(out []byte) response {
	body, headers := responseBody(out)
	return response{raw: out, body: body, headers: headers}
}

// includedStatus is the HTTP status of the last --include frame, or 0 when the
// capture carried no frame (for example a runner returning a plain body).
func (r response) includedStatus() int {
	if r.headers == nil {
		return 0
	}
	status, err := strconv.Atoi(r.headers.Get("X-Mar-HTTP-Status"))
	if err != nil || status < 100 || status > 599 {
		return 0
	}
	return status
}

// statusOr returns the included status, or fallback when none was captured.
func (r response) statusOr(fallback int) int {
	if status := r.includedStatus(); status != 0 {
		return status
	}
	return fallback
}

// failureStatus extracts an HTTP status from a secret-safe command failure.
func (r response) failureStatus(err error) int {
	if status := r.includedStatus(); status != 0 {
		return status
	}
	var ce *CommandError
	blob := append([]byte{}, r.raw...)
	if errors.As(err, &ce) {
		blob = append(blob, ce.Stderr...)
		blob = append(blob, ce.Stdout...)
	}
	return statusFromOutput(blob)
}

// responseBody removes gh --include headers, retaining only the explicit safe
// header allowlist. Test runners that return a plain body remain supported.
func responseBody(out []byte) ([]byte, textproto.MIMEHeader) {
	// gh --include --paginate --slurp emits [HTTP...<body>,HTTP...<body>].
	// Headers occur outside JSON strings; never strip header-looking source text.
	var body bytes.Buffer
	var headers textproto.MIMEHeader
	inString, escaped := false, false
	for i := 0; i < len(out); {
		if !inString && bytes.HasPrefix(out[i:], []byte("HTTP/")) {
			frame := out[i:]
			at, skip := bytes.Index(frame, []byte("\r\n\r\n")), 4
			if at < 0 {
				at, skip = bytes.Index(frame, []byte("\n\n")), 2
			}
			line := bytes.IndexByte(frame, '\n')
			if at >= 0 && line >= 0 && line < at {
				h, err := textproto.NewReader(bufio.NewReader(bytes.NewReader(frame[line+1 : at+skip]))).ReadMIMEHeader()
				fields := strings.Fields(string(frame[:line]))
				if err == nil && len(fields) >= 2 {
					h.Set("X-Mar-HTTP-Status", fields[1])
					headers = h
					i += at + skip
					continue
				}
			}
		}
		b := out[i]
		body.WriteByte(b)
		i++
		if inString && escaped {
			escaped = false
			continue
		}
		if inString && b == '\\' {
			escaped = true
			continue
		}
		if b == '"' {
			inString = !inString
		}
	}
	return body.Bytes(), headers
}

func requestFailure(operation, path string, err error, resp response) *RequestError {
	body, h := resp.body, resp.headers
	status := resp.failureStatus(err)
	endpoint, _, _ := strings.Cut(path, "?")
	e := &RequestError{Operation: operation, Endpoint: endpoint, Diagnostic: ParseDiagnostic(status, body), Transport: "unavailable", Cause: err}
	e.ResponseBytes = len(body)
	if len(resp.raw) > 0 {
		e.ResponseSHA256 = fmt.Sprintf("%x", sha256.Sum256(body))
	}
	if h != nil {
		e.RequestID = clipToken(h.Get("X-Github-Request-Id"), 128)
		e.RetryAfter = retryAfterHeader(h.Get("Retry-After"))
		e.RateLimitRemaining = clipToken(h.Get("X-Ratelimit-Remaining"), 32)
		e.RateLimitReset = clipToken(h.Get("X-Ratelimit-Reset"), 32)
	}
	var ce *CommandError
	if errors.As(err, &ce) {
		lower := strings.ToLower(string(ce.Stderr))
		switch {
		case ce.StdoutOverflow || ce.StderrOverflow:
			e.Transport = "output_limit"
		case strings.Contains(lower, "no such host") || strings.Contains(lower, "name resolution"):
			e.Transport = "dns"
		case strings.Contains(lower, "x509:") || strings.Contains(lower, "tls handshake"):
			e.Transport = "tls"
		case strings.Contains(lower, "connection refused"):
			e.Transport = "connection_refused"
		case strings.Contains(lower, "connection reset"):
			e.Transport = "connection_reset"
		case strings.HasSuffix(strings.TrimSpace(lower), ": eof"),
			strings.Contains(lower, "unexpected eof"),
			strings.Contains(lower, "broken pipe"),
			strings.Contains(lower, "client connection lost"),
			strings.Contains(lower, "stream error: stream id"):
			e.Transport = "connection_closed"
		case strings.Contains(lower, "timeout") || strings.Contains(lower, "timed out"):
			e.Transport = "timeout"
		default:
			e.Transport = "command_failed"
		}
	}
	if e.Transport == "output_limit" {
		return e
	}
	if status >= 100 {
		e.Transport = "http"
	}
	var dns *net.DNSError
	var network net.Error
	if errors.As(err, &dns) {
		e.Transport = "dns"
	} else if errors.As(err, &network) && network.Timeout() {
		e.Transport = "timeout"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		e.Transport = "timeout"
	}
	if errors.Is(err, context.Canceled) {
		e.Transport = "cancelled"
	}
	return e
}

// TransientHTTPFailure allows safe requests to retry after a client timeout,
// connection failure or transient HTTP status. retry.Do enforces the caller's deadline.
func TransientHTTPFailure(err error) bool {
	var request *RequestError
	return !errors.Is(err, context.Canceled) && errors.As(err, &request) &&
		(request.Transport == "connection_closed" || transientReadFailure(request))
}
