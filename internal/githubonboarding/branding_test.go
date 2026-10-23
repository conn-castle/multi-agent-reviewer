package githubonboarding

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestReadyAppOffersLogoAndOwnerSettings(t *testing.T) {
	for _, test := range []struct{ ownerType, name, flow string }{{"Organization", "cli", ""}, {"User", "cli", ""}, {"Organization", "browser", "&flow=browser"}, {"User", "browser", "&flow=browser"}} {
		ownerType := test.ownerType
		t.Run(ownerType+" "+test.name, func(t *testing.T) {
			h, params, _, state, req := fixture(t)
			req.OwnerType = ownerType
			raw, _ := json.Marshal(req)
			params.values[path(state, "request")] = string(raw)
			params.values[path(state, "complete")] = "mar-test"
			params.values[path(state, "ready")] = "mar-test"
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/github/setup?state="+state+test.flow, nil))
			settings := "https://github.com/settings/apps/mar-test"
			if ownerType == "Organization" {
				settings = "https://github.com/organizations/conn-castle/settings/apps/mar-test"
			}
			for _, want := range []string{settings, "/assets/github-app-logo.png", "Set new avatar", "/favicon.svg", "/assets/logo.svg"} {
				if w.Code != 200 || !strings.Contains(w.Body.String(), want) {
					t.Errorf("ready page missing %q (status %d)", want, w.Code)
				}
			}
		})
	}
}

func TestJourneyAssetsLoadWithoutSetupAuthority(t *testing.T) {
	for _, tc := range []struct{ path, media string }{
		{"/assets/journey.css", "text/css"}, {"/github/setup.css", "text/css"}, {"/fonts/inter-variable.ttf", "font/ttf"}, {"/fonts/STIXTwoText-Regular.otf", "font/otf"},
	} {
		w := httptest.NewRecorder()
		Handler{}.ServeHTTP(w, httptest.NewRequest("GET", tc.path, nil))
		if w.Code != 200 || !strings.HasPrefix(w.Header().Get("Content-Type"), tc.media) || w.Body.Len() == 0 {
			t.Fatalf("public style/font unavailable: %s %d", tc.path, w.Code)
		}
		if tc.path == "/assets/journey.css" && w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("new installation UI can reuse stale stylesheet")
		}
	}
}
