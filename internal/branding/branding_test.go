package branding

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
)

func TestRejectedMethodIsLoggedWithRequestCorrelation(t *testing.T) {
	logs := logctxtest.Capture(t, "branding")
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/favicon.ico", nil)
	r = r.WithContext(logctx.With(r.Context(), "http_request_id", "req-1"))
	if !ServeHTTP(w, r) || w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status %d", w.Code)
	}
	got := logctxtest.Lines(t, logs.Bytes())
	if len(got) != 1 || got[0]["level"] != "DEBUG" || got[0]["msg"] != "brand_request_rejected" || got[0]["reason"] != "method_not_allowed" || got[0]["response_status"] != float64(405) || got[0]["path"] != "/favicon.ico" || got[0]["http_request_id"] != "req-1" {
		t.Fatalf("rejection record: %v", got)
	}
}

func TestUnavailableAssetIsLoggedByCause(t *testing.T) {
	previous := brandAssets
	t.Cleanup(func() { brandAssets = previous })
	brandAssets = fstest.MapFS{"assets/logo.svg": {Data: []byte("<svg></svg>")}}
	for _, test := range []struct{ path, reason, asset string }{
		{"/favicon.svg", "asset_marker_missing", "logo.svg"},
		{"/favicon.ico", "asset_read_failed", "favicon.ico"},
	} {
		logs := logctxtest.Capture(t, "branding")
		w := httptest.NewRecorder()
		if !ServeHTTP(w, httptest.NewRequest(http.MethodGet, test.path, nil)) || w.Code != http.StatusInternalServerError {
			t.Fatalf("%s status %d", test.path, w.Code)
		}
		got := logctxtest.Lines(t, logs.Bytes())
		if len(got) != 1 || got[0]["level"] != "ERROR" || got[0]["msg"] != "brand_asset_unavailable" || got[0]["reason"] != test.reason || got[0]["asset"] != test.asset || got[0]["response_status"] != float64(500) {
			t.Fatalf("%s record: %v", test.path, got)
		}
	}
}

func TestFaviconAdaptsCanonicalLogo(t *testing.T) {
	w := httptest.NewRecorder()
	if !ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/favicon.svg", nil)) || w.Code != 200 || !strings.Contains(w.Body.String(), "prefers-color-scheme:dark") || !strings.Contains(w.Body.String(), "<defs>") {
		t.Fatal("favicon lost adaptive colors")
	}
}
