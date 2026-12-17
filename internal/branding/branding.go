// Package branding serves the approved Multi-Agent Reviewer identity.
package branding

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/licensing"
)

var errMissingMarker = errors.New("brand asset is missing a required marker")

//go:embed assets/*
var assets embed.FS

// brandAssets is the asset source ServeHTTP reads; tests substitute it.
var brandAssets fs.ReadFileFS = assets

// Timings are measured installation stage durations in seconds, shared with
// the website's installation estimates (assets/install-timings.json).
type Timings struct {
	SetupStarted int `json:"setup_started"`
	Installing   int `json:"installing"`
	Completing   int `json:"completing"`
}

// installTimings is parsed once; an invalid embedded file is a build defect,
// so the binary refuses to start rather than show a guessed estimate.
var installTimings = func() Timings {
	raw, err := assets.ReadFile("assets/install-timings.json")
	if err != nil {
		panic("branding: install-timings.json unavailable: " + err.Error())
	}
	var t Timings
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&t); err != nil || t.SetupStarted <= 0 || t.Installing <= 0 || t.Completing <= 0 {
		panic(fmt.Sprintf("branding: install-timings.json is invalid: %v", err))
	}
	return t
}()

// InstallTimings reports the measured installation stage durations.
func InstallTimings() Timings { return installTimings }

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
	// Marketing font assets and their redistribution licenses.
	case "/fonts/inter-variable.ttf", "/fonts/sora-variable.ttf":
		name, contentType = strings.TrimPrefix(r.URL.Path, "/fonts/"), "font/ttf"
	case "/fonts/STIXTwoText-Regular.otf":
		name, contentType = "STIXTwoText-Regular.otf", "font/otf"
	case "/fonts/inter-OFL.txt", "/fonts/sora-OFL.txt", "/fonts/STIX-COPYRIGHT.txt":
		name, contentType = strings.TrimPrefix(r.URL.Path, "/fonts/"), "text/plain; charset=utf-8"
	case "/assets/notice.css":
		name, contentType = "notice.css", "text/css; charset=utf-8"
	case "/assets/journey.css":
		name, contentType = "journey.css", "text/css; charset=utf-8"
	case "/assets/github-app-logo.png":
		name, contentType = "github-app-logo.png", "image/png"
	default:
		return false
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		// The path is one of the fixed brand paths matched above.
		slog.DebugContext(r.Context(), "brand_request_rejected", "reason", "method_not_allowed", "response_status", http.StatusMethodNotAllowed, "path", r.URL.Path)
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
	if name == "journey.css" {
		w.Header().Set("Cache-Control", "no-store")
	}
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

// Journey is the shared chrome of the private installation pages (setup,
// GitHub App and dashboard sign-in/finish), matching the website's
// installation wizard so the origins read as one flow. Pages link
// /github/setup.css for its styles.
const AlertIcon = `<svg viewBox="0 0 24 24" width="22" height="22" aria-hidden="true" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="m12 3 10 18H2ZM12 9v4"/><path d="M12 17h.01"/></svg>`

const Journey = `{{define "sign-in-form"}}
<script src="/assets/sign-in.js" defer></script>
<form method="post" action="/auth/login" autocomplete="off" data-sign-in-form>
  <div class="actions">
    <button type="submit"><span data-sign-in-label>Sign in with GitHub</span></button>
    {{if .}}<p>{{.}}</p>{{end}}
  </div>
</form>
{{template "sign-in-feedback"}}
{{end}}
{{define "sign-in-feedback"}}
<p class="sr-only" role="status" data-sign-in-status></p>
<p class="sign-in-recovery" data-sign-in-recovery hidden>Still connecting? <a href="">Reload this page</a> to try again.</p>
{{end}}` +
	`{{define "journey-head"}}<link rel="stylesheet" href="/assets/journey.css"><link rel="stylesheet" href="/assets/notice.css">{{end}}{{define "journey-header"}}<header><span class="brand"><img src="/assets/logo.svg" alt="" width="58" height="58"><span class="wordmark"><span>multi-agent</span><span>reviewer</span></span></span><span class="site-context"><span class="site-label">Your AWS account</span><a href="` + licensing.Origin + `/account#installations" target="_blank" rel="noopener noreferrer">Your installations ↗</a></span></header>{{end}}` +
	`{{define "journey-context"}}{{if .Account}}<dl class="context" aria-label="Installation details"><div><dt>AWS account</dt><dd>{{.Account}}</dd></div><div><dt>Region</dt><dd>{{.Region}}</dd></div><div><dt>GitHub administrator</dt><dd>@{{.Administrator}}</dd></div></dl>{{end}}{{end}}` +
	`{{define "journey-footer"}}<footer><div><span>Multi-Agent Reviewer</span><span>Runs in your AWS account. Your credentials stay there.</span></div></footer>{{end}}` +
	`{{define "journey-intro"}}<p class="overline">Your AWS installation</p><h1 id="journey-title">Let’s get MAR up and running.</h1><p class="intro">Follow your installation here. We’ll let you know when there’s something to do.</p>{{end}}` +
	`{{define "journey-steps"}}<ol class="milestones" aria-label="Installation progress">{{range .}}<li{{if .Class}} class="{{.Class}}"{{end}}{{if .Current}} aria-current="step"{{end}}><span class="step-number" aria-hidden="true">{{.Number}}</span><span>{{.Label}}<small>{{.State}}</small></span></li>{{end}}</ol>{{end}}` +
	`{{define "action-icon"}}<svg viewBox="0 0 24 24" width="22" height="22" aria-hidden="true" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="m9 9 11 4.5-4.6 1.1-1.1 4.6zM7.6 2.6l.8 2.9M2.6 7.6l2.9.8M13.6 4.1l-2 2M6.1 11.6l-2 2"/></svg>{{end}}` +
	`{{define "wait-icon"}}<svg viewBox="0 0 24 24" width="22" height="22" aria-hidden="true" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round"><path d="M6 3h12M6 21h12M7 3v4l10 10v4M17 3v4L7 17v4M8 7h8M8 17h8"/></svg>{{end}}` +
	`{{define "alert-icon"}}` + AlertIcon + `{{end}}` +
	`{{define "journey-guidance"}}<dl class="guidance"><div><dt>Your action</dt><dd>{{template "action-icon"}}<span>{{.Action}}</span></dd></div><div><dt>What happens next</dt><dd>{{template "wait-icon"}}<span>{{.Next}}</span></dd></div></dl>{{end}}`

var journeySteps = [3]string{"Prepare AWS", "Connect GitHub", "Finish setup"}

// Step is one of the three overall installation steps.
type Step struct {
	Label, State, Class, Number string
	Current                     bool
}

// Steps reports the overall installation steps. Steps before done are
// confirmed complete; current is in progress, or -1 when no step can be
// confirmed. Nothing is marked complete without that confirmation.
func Steps(current, done int) []Step {
	return LabeledSteps(journeySteps[:], current, done)
}

// LabeledSteps reuses the canonical Journey for installation and lifecycle pages.
func LabeledSteps(labels []string, current, done int) []Step {
	steps := make([]Step, len(labels))
	for i, label := range labels {
		s := Step{Label: label, Number: fmt.Sprint(i + 1), State: "Up next"}
		switch {
		case i < done:
			s.Class, s.State, s.Number = "done", "Complete", "✓"
		case i == current:
			s.Class, s.State, s.Current = "active", "In progress", true
		case current < 0:
			s.State = "Not confirmed"
		}
		if i == current && i < done {
			s.Class += " active"
			s.Current = true
		}
		steps[i] = s
	}
	return steps
}

// StepLabel names the current step, matching Steps.
func StepLabel(current, done int) string {
	switch {
	case done >= len(journeySteps):
		return "Installation finished"
	case current < 0:
		return "Installation status"
	}
	return fmt.Sprintf("Step %d of 3 · %s", current+1, journeySteps[current])
}

// Installation identifies the customer-hosted instance on authorized pages.
type Installation struct{ Account, Region, Administrator string }
type installationKey struct{}

func WithInstallation(ctx context.Context, installation Installation) context.Context {
	return context.WithValue(ctx, installationKey{}, installation)
}
func InstallationFrom(ctx context.Context) Installation {
	installation, _ := ctx.Value(installationKey{}).(Installation)
	return installation
}
