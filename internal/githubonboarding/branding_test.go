package githubonboarding

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestReadyAppOffersLogoAndOwnerSettings(t *testing.T) {
	for _, ownerType := range []string{"Organization", "User"} {
		t.Run(ownerType, func(t *testing.T) {
			h, params, _, state, req := fixture(t)
			req.OwnerType = ownerType
			raw, _ := json.Marshal(req)
			params.values[path(state, "request")] = string(raw)
			params.values[path(state, "complete")] = "mar-test"
			params.values[path(state, "ready")] = "mar-test"
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/github/setup?state="+state, nil))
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
