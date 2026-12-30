package management

import (
	"bytes"
	"context"
	"encoding/base64"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aws/aws-lambda-go/events"
)

func TestBrandingAvailableBeforeConfiguration(t *testing.T) {
	h := Handler{Config: func(context.Context) (Config, error) {
		t.Fatal("public branding must not access auth configuration")
		return Config{}, ErrMissing
	}}
	for _, tc := range []struct{ path, media string }{
		{"/assets/journey.css", "text/css; charset=utf-8"}, {"/assets/wizard.css", "text/css; charset=utf-8"},
		{"/assets/progress.css", "text/css; charset=utf-8"}, {"/fonts/inter-variable.ttf", "font/ttf"}, {"/fonts/STIXTwoText-Regular.otf", "font/otf"},
		{"/favicon.svg", "image/svg+xml"}, {"/favicon.ico", "image/x-icon"},
		{"/assets/logo.svg", "image/svg+xml"},
		{"/apple-touch-icon.png", "image/png"}, {"/assets/github-app-logo.png", "image/png"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			for _, method := range []string{http.MethodGet, http.MethodHead} {
				w := httptest.NewRecorder()
				h.ServeHTTP(w, httptest.NewRequest(method, tc.path, nil))
				if w.Code != 200 || w.Header().Get("Content-Type") != tc.media {
					t.Fatalf("%s: status=%d type=%q", method, w.Code, w.Header().Get("Content-Type"))
				}
				if method == http.MethodHead && w.Body.Len() != 0 || method == http.MethodGet && w.Body.Len() == 0 {
					t.Fatalf("%s: incorrect body length %d", method, w.Body.Len())
				}
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, tc.path, nil))
			if w.Code != 405 || w.Header().Get("Allow") != "GET, HEAD" {
				t.Fatal("asset accepted a mutation method")
			}
		})
	}
}

func TestBrandingSurvivesFunctionURLBinaryTransport(t *testing.T) {
	h := Handler{}
	for _, tc := range []struct {
		path string
		size int
	}{
		{"/assets/github-app-logo.png", 200}, {"/apple-touch-icon.png", 180},
	} {
		direct := httptest.NewRecorder()
		h.ServeHTTP(direct, httptest.NewRequest(http.MethodGet, tc.path, nil))
		event := events.LambdaFunctionURLRequest{RawPath: tc.path}
		event.RequestContext.HTTP.Method = http.MethodGet
		out, err := FunctionURL(h)(context.Background(), event)
		if err != nil || out.StatusCode != 200 || !out.IsBase64Encoded {
			t.Fatalf("%s: binary response not encoded: %v", tc.path, err)
		}
		data, err := base64.StdEncoding.DecodeString(out.Body)
		if err != nil || !bytes.Equal(data, direct.Body.Bytes()) {
			t.Fatalf("%s: response bytes changed in Lambda transport", tc.path)
		}
		img, err := png.Decode(bytes.NewReader(data))
		if err != nil || img.Bounds().Dx() != tc.size || img.Bounds().Dy() != tc.size {
			t.Fatalf("%s: invalid PNG dimensions or encoding: %v", tc.path, err)
		}
	}
}

func TestManagementBrandingOnLockedPage(t *testing.T) {
	h := Handler{Config: func(context.Context) (Config, error) { return Config{}, ErrMissing }}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
	for _, want := range []string{"/favicon.svg", "/favicon.ico", "/apple-touch-icon.png", "/assets/logo.svg"} {
		if !strings.Contains(w.Body.String(), want) {
			t.Errorf("page missing %s", want)
		}
	}
	if !strings.Contains(w.Header().Get("Content-Security-Policy"), "img-src 'self';") {
		t.Fatal("CSP blocks the approved logo")
	}
}
