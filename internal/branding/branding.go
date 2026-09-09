// Package branding serves the approved Multi-Agent Reviewer identity.
package branding

import (
	"bytes"
	"embed"
	"net/http"
	"strings"
	"time"
)

//go:embed assets/*
var assets embed.FS

// Templates adds the same favicon declarations to every HTML surface.
const Templates = `{{define "brand-head"}}<link rel="icon" href="/favicon.ico" sizes="16x16 32x32 48x48"><link rel="icon" href="/favicon.svg" type="image/svg+xml" sizes="any"><link rel="apple-touch-icon" href="/apple-touch-icon.png" sizes="180x180">{{end}}`

// ServeHTTP serves only known public branding paths. It reports whether it
// handled the request, allowing callers to keep all other routes authenticated.
func ServeHTTP(w http.ResponseWriter, r *http.Request) bool {
	var name, contentType string
	switch r.URL.Path {
	case "/favicon.svg", "/assets/logo.svg", "/assets/logo-dark.svg":
		name, contentType = "logo.svg", "image/svg+xml"
	case "/favicon.ico":
		name, contentType = "favicon.ico", "image/x-icon"
	case "/apple-touch-icon.png":
		name, contentType = "apple-touch-icon.png", "image/png"
	case "/assets/github-app-logo.png":
		name, contentType = "github-app-logo.png", "image/png"
	default:
		return false
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return true
	}
	data, err := assets.ReadFile("assets/" + name)
	if err != nil {
		http.Error(w, "Brand asset unavailable", http.StatusInternalServerError)
		return true
	}
	if r.URL.Path == "/assets/logo-dark.svg" {
		data = bytes.ReplaceAll(data, []byte("#485159"), []byte("#c3cbd0"))
		data = bytes.ReplaceAll(data, []byte("#353e46"), []byte("#e1e7ea"))
	}
	if r.URL.Path == "/favicon.svg" {
		// Derive adaptive colors from the canonical mark rather than maintaining
		// another copy of its geometry. SVG favicons have their own color scheme.
		data = []byte(strings.Replace(string(data), "<defs>", `<style>@media(prefers-color-scheme:dark){.tone-stroke{stroke:#c3cbd0}.tone-stroke[stroke="#353e46"]{stroke:#e1e7ea}}</style><defs>`, 1))
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(data))
	return true
}
