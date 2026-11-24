package branding

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
)

// captureRecords installs the production logger into a buffer and returns a
// reader of its JSON records.
func captureRecords(t *testing.T) func() []map[string]any {
	t.Helper()
	var buf bytes.Buffer
	previous := slog.Default()
	t.Setenv("MAR_LOG_LEVEL", "DEBUG")
	logctx.Start(&buf, "branding")
	t.Cleanup(func() { slog.SetDefault(previous) })
	return func() []map[string]any {
		var records []map[string]any
		for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
			if line == "" {
				continue
			}
			var record map[string]any
			if err := json.Unmarshal([]byte(line), &record); err != nil {
				t.Fatalf("non-JSON log line %q", line)
			}
			records = append(records, record)
		}
		return records
	}
}

func TestRejectedMethodIsLoggedWithRequestCorrelation(t *testing.T) {
	records := captureRecords(t)
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/favicon.ico", nil)
	r = r.WithContext(logctx.With(r.Context(), "http_request_id", "req-1"))
	if !ServeHTTP(w, r) || w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status %d", w.Code)
	}
	got := records()
	if len(got) != 1 || got[0]["level"] != "DEBUG" || got[0]["msg"] != "brand_request_rejected" || got[0]["reason"] != "method_not_allowed" || got[0]["response_status"] != float64(405) || got[0]["path"] != "/favicon.ico" || got[0]["http_request_id"] != "req-1" {
		t.Fatalf("rejection record: %v", got)
	}
}

func TestUnavailableAssetIsLoggedByCause(t *testing.T) {
	previous := brandAssets
	t.Cleanup(func() { brandAssets = previous })
	// A logo without the tone markers the dark variant rewrites, and no favicon.
	brandAssets = fstest.MapFS{"assets/logo.svg": {Data: []byte("<svg></svg>")}}
	for _, test := range []struct{ path, reason, asset string }{
		{"/assets/logo-dark.svg", "asset_marker_missing", "logo.svg"},
		{"/favicon.ico", "asset_read_failed", "favicon.ico"},
	} {
		records := captureRecords(t)
		w := httptest.NewRecorder()
		if !ServeHTTP(w, httptest.NewRequest(http.MethodGet, test.path, nil)) || w.Code != http.StatusInternalServerError {
			t.Fatalf("%s status %d", test.path, w.Code)
		}
		got := records()
		if len(got) != 1 || got[0]["level"] != "ERROR" || got[0]["msg"] != "brand_asset_unavailable" || got[0]["reason"] != test.reason || got[0]["asset"] != test.asset || got[0]["response_status"] != float64(500) {
			t.Fatalf("%s record: %v", test.path, got)
		}
	}
}

func TestDarkLogoAndFaviconRequireMarkers(t *testing.T) {
	if _, err := applyPathTransform("/assets/logo-dark.svg", []byte(`<svg></svg>`)); err == nil {
		t.Fatal("missing tone colors were accepted")
	}
	if _, err := applyPathTransform("/favicon.svg", []byte(`<svg></svg>`)); err == nil {
		t.Fatal("missing defs marker was accepted")
	}
}

func TestCanonicalLogoTransforms(t *testing.T) {
	w := httptest.NewRecorder()
	if !ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/assets/logo-dark.svg", nil)) || w.Code != 200 {
		t.Fatal(w.Code)
	}
	body := w.Body.String()
	if strings.Contains(body, "#485159") || strings.Contains(body, "#353e46") || !strings.Contains(body, "#c3cbd0") || !strings.Contains(body, "#e1e7ea") {
		t.Fatal("dark logo retained light colors")
	}
	w = httptest.NewRecorder()
	if !ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/favicon.svg", nil)) || w.Code != 200 || !strings.Contains(w.Body.String(), "prefers-color-scheme:dark") || !strings.Contains(w.Body.String(), "<defs>") {
		t.Fatal("favicon lost adaptive colors")
	}
}
