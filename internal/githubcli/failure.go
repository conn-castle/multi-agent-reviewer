package githubcli

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/textproto"
	"strings"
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

func (e *RequestError) Error() string {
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
	return fmt.Sprintf("GitHub %s %s: %s; http_status=%s transport=%s request_id=%s retry_after=%s rate_remaining=%s rate_reset=%s response_bytes=%d response_sha256=%s", e.Operation, e.Endpoint, e.Diagnostic.Error(), status, known(e.Transport), known(e.RequestID), known(e.RetryAfter), known(e.RateLimitRemaining), known(e.RateLimitReset), e.ResponseBytes, known(e.ResponseSHA256))
}

// InvalidResponse describes a successfully received but unusable response.
// reason is a trusted validation message, not a decoder error or API text.
func InvalidResponse(operation, path string, raw []byte, reason string) error {
	e := requestFailure(operation, path, nil, raw).(*RequestError)
	e.Diagnostic = Diagnostic{Status: 200, Code: "invalid_response", Message: reason}
	e.Transport = "response_validation"
	slog.Warn("github_invalid_response", "diagnostic", e.Error())
	return e
}
func (e *RequestError) Unwrap() error { return e.Cause }

// HTTPFailure shares the same safe diagnostics with the trusted direct HTTP
// clients (App token minting and Check reporting). No response headers outside
// this allowlist or token-bearing body fields survive.
func HTTPFailure(operation, path string, status int, headers http.Header, body []byte, cause error) error {
	e := requestFailure(operation, path, cause, nil).(*RequestError)
	e.Diagnostic = ParseDiagnostic(status, body)
	if status > 0 {
		e.Transport = "http"
	}
	e.RequestID = clipToken(headers.Get("X-Github-Request-Id"), 128)
	e.RetryAfter = clipToken(headers.Get("Retry-After"), 64)
	e.RateLimitRemaining = clipToken(headers.Get("X-Ratelimit-Remaining"), 32)
	e.RateLimitReset = clipToken(headers.Get("X-Ratelimit-Reset"), 32)
	return e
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

func requestFailure(operation, path string, err error, out []byte) error {
	body, h := responseBody(out)
	status := StatusFromError(err, out)
	endpoint, _, _ := strings.Cut(path, "?")
	e := &RequestError{Operation: operation, Endpoint: endpoint, Diagnostic: ParseDiagnostic(status, body), Transport: "unavailable", Cause: err}
	e.ResponseBytes = len(body)
	if len(out) > 0 {
		e.ResponseSHA256 = fmt.Sprintf("%x", sha256.Sum256(body))
	}
	if h != nil {
		e.RequestID = clipToken(h.Get("X-Github-Request-Id"), 128)
		e.RetryAfter = clipToken(h.Get("Retry-After"), 64)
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
