package management

import (
	"bytes"
	"context"
	"encoding/base64"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambdacontext"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
)

type response struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func requestBodyLimit(path string) int64 {
	if path == "/settings" {
		return 2 << 20
	}
	return 4096
}

func (w *response) Header() http.Header { return w.header }
func (w *response) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}
func (w *response) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = 200
	}
	return w.body.Write(b)
}

// FunctionURL adapts only AWS's documented HTTP payload; callback origins never
// come from request headers or the event domain name. Every record logged with
// the request's context, by management or a dependency, carries the Function
// URL request_id and the Lambda lambda_request_id (logctx).
func FunctionURL(h http.Handler) func(context.Context, events.LambdaFunctionURLRequest) (events.LambdaFunctionURLResponse, error) {
	return func(ctx context.Context, event events.LambdaFunctionURLRequest) (events.LambdaFunctionURLResponse, error) {
		fields := []any{"request_id", event.RequestContext.RequestID}
		if invocation, ok := lambdacontext.FromContext(ctx); ok {
			fields = append(fields, "lambda_request_id", invocation.AwsRequestID)
		}
		ctx = logctx.With(ctx, fields...)
		bad := func(reason string) (events.LambdaFunctionURLResponse, error) {
			rejected(ctx, 400, reason)
			return events.LambdaFunctionURLResponse{StatusCode: 400, Body: "Invalid request", Headers: map[string]string{"Cache-Control": "no-store"}}, nil
		}
		limit := int(requestBodyLimit(event.RawPath))
		encodedLimit := limit
		if event.IsBase64Encoded {
			encodedLimit = base64.StdEncoding.EncodedLen(limit)
		}
		if len(event.Body) > encodedLimit || len(event.RawQueryString) > 4096 {
			return bad("request_too_large")
		}
		if !strings.HasPrefix(event.RawPath, "/") || strings.ContainsAny(event.RawPath, "?#\r\n") {
			return bad("request_path_invalid")
		}
		body := []byte(event.Body)
		if event.IsBase64Encoded {
			var err error
			body, err = base64.StdEncoding.DecodeString(event.Body)
			if err != nil {
				return bad("request_body_invalid")
			}
		}
		target := "https://management.invalid" + event.RawPath
		if len(body) > limit {
			return bad("request_too_large")
		}
		if event.RawQueryString != "" {
			target += "?" + event.RawQueryString
		}
		r, err := http.NewRequestWithContext(ctx, event.RequestContext.HTTP.Method, target, bytes.NewReader(body))
		if err != nil {
			return bad("request_invalid")
		}
		if ip := event.RequestContext.HTTP.SourceIP; ip != "" {
			r.RemoteAddr = ip
		}
		for k, v := range event.Headers {
			if !strings.EqualFold(k, "cookie") {
				r.Header.Set(k, v)
			}
		}
		for _, c := range event.Cookies {
			r.Header.Add("Cookie", c)
		}
		w := &response{header: make(http.Header)}
		h.ServeHTTP(w, r)
		out := events.LambdaFunctionURLResponse{StatusCode: w.status, Body: w.body.String(), Headers: map[string]string{}, Cookies: w.header.Values("Set-Cookie")}
		if !utf8.Valid(w.body.Bytes()) {
			out.Body = base64.StdEncoding.EncodeToString(w.body.Bytes())
			out.IsBase64Encoded = true
		}
		if out.StatusCode == 0 {
			out.StatusCode = 200
		}
		for k, v := range w.header {
			if !strings.EqualFold(k, "set-cookie") {
				out.Headers[k] = strings.Join(v, ",")
			}
		}
		return out, nil
	}
}
