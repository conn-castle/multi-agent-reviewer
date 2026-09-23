// Package branding serves the approved Multi-Agent Reviewer identity.
package branding

import (
	"bytes"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

var errMissingMarker = errors.New("brand asset is missing a required marker")

//go:embed assets/*
var assets embed.FS

// brandAssets is the asset source ServeHTTP reads; tests substitute it.
var brandAssets fs.ReadFileFS = assets

// Templates adds the same favicon declarations to every HTML surface.
const Templates = `{{define "brand-head"}}<link rel="icon" href="/favicon.ico" sizes="16x16 32x32 48x48"><link rel="icon" href="/favicon.svg" type="image/svg+xml" sizes="any"><link rel="apple-touch-icon" href="/apple-touch-icon.png" sizes="180x180">{{end}}`

// ServeHTTP serves only known public branding paths. It reports whether it
// handled the request, allowing callers to keep all other routes authenticated.
// A rejected method (WARN brand_request_rejected) and an unavailable asset
// (ERROR brand_asset_unavailable) are logged with the request context, so
// they carry the caller's request correlation.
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
		// The path is one of the fixed brand paths matched above.
		slog.WarnContext(r.Context(), "brand_request_rejected", "reason", "method_not_allowed", "response_status", http.StatusMethodNotAllowed, "path", r.URL.Path)
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return true
	}
	unavailable := func(reason string, err error) bool {
		slog.ErrorContext(r.Context(), "brand_asset_unavailable", "reason", reason, "response_status", http.StatusInternalServerError, "path", r.URL.Path, "asset", name, "error_type", fmt.Sprintf("%T", err))
		http.Error(w, "Brand asset unavailable", http.StatusInternalServerError)
		return true
	}
	data, err := brandAssets.ReadFile("assets/" + name)
	if err != nil {
		return unavailable("asset_read_failed", err)
	}
	data, err = applyPathTransform(r.URL.Path, data)
	if err != nil {
		return unavailable("asset_marker_missing", err)
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(data))
	return true
}

func applyPathTransform(path string, data []byte) ([]byte, error) {
	switch path {
	case "/assets/logo-dark.svg":
		if !bytes.Contains(data, []byte("#485159")) || !bytes.Contains(data, []byte("#353e46")) {
			return nil, errMissingMarker
		}
		data = bytes.ReplaceAll(data, []byte("#485159"), []byte("#c3cbd0"))
		return bytes.ReplaceAll(data, []byte("#353e46"), []byte("#e1e7ea")), nil
	case "/favicon.svg":
		// Derive adaptive colors from the canonical mark rather than maintaining
		// another copy of its geometry. SVG favicons have their own color scheme.
		if !bytes.Contains(data, []byte("<defs>")) {
			return nil, errMissingMarker
		}
		return []byte(strings.Replace(string(data), "<defs>", `<style>@media(prefers-color-scheme:dark){.tone-stroke{stroke:#c3cbd0}.tone-stroke[stroke="#353e46"]{stroke:#e1e7ea}}</style><defs>`, 1)), nil
	default:
		return data, nil
	}
}
