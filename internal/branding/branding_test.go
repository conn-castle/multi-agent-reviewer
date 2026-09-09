package branding

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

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
