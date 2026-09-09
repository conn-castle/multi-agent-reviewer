package management

import (
	"bytes"
	"context"
	"encoding/base64"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/aws/aws-lambda-go/events"
)

type response struct {
	header http.Header
	status int
	body   bytes.Buffer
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
// come from request headers or the event domain name.
func FunctionURL(h http.Handler) func(context.Context, events.LambdaFunctionURLRequest) (events.LambdaFunctionURLResponse, error) {
	return func(ctx context.Context, event events.LambdaFunctionURLRequest) (events.LambdaFunctionURLResponse, error) {
		bad := events.LambdaFunctionURLResponse{StatusCode: 400, Body: "Invalid request", Headers: map[string]string{"Cache-Control": "no-store"}}
		if len(event.Body) > 8192 || len(event.RawQueryString) > 4096 || !strings.HasPrefix(event.RawPath, "/") || strings.ContainsAny(event.RawPath, "?#\r\n") {
			return bad, nil
		}
		body := []byte(event.Body)
		if event.IsBase64Encoded {
			var err error
			body, err = base64.StdEncoding.DecodeString(event.Body)
			if err != nil {
				return bad, nil
			}
		}
		target := "https://management.invalid" + event.RawPath
		if event.RawQueryString != "" {
			target += "?" + event.RawQueryString
		}
		r, err := http.NewRequestWithContext(ctx, event.RequestContext.HTTP.Method, target, bytes.NewReader(body))
		if err != nil {
			return bad, nil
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
