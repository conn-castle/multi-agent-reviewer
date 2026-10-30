package githubonboarding

import "net/http"

// ServeSetupStyle exposes the canonical Journey component styles to the
// independently hosted lifecycle pages without enabling onboarding operations.
func ServeSetupStyle(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != "GET" || r.URL.Path != "/github/setup.css" {
		return false
	}
	w.Header().Set("Content-Type", "text/css; charset=utf-8")
	_, _ = w.Write(setupCSS)
	return true
}
