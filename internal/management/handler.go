package management

import (
	"context"
	"crypto/subtle"
	_ "embed"
	"errors"
	"html/template"
	"log/slog"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/branding"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

//go:embed page.html
var pageHTML string
var pageTemplate = template.Must(template.New("management").Parse(pageHTML + settingsHTML + branding.Templates))

const sessionCookie = "__Host-mar-session"
const flowCookie = "__Host-mar-flow"

type Handler struct {
	Settings    reviewsettings.Store
	Connections *Connections
	Readiness   func(context.Context) (InstallationStatus, error)
	Store       Store
	GitHub      GitHub
	Onboarding  http.Handler
	Config      func(context.Context) (Config, error)
	Now         func() time.Time
}

type page struct {
	Settings             *settingsView
	Title, Message, CSRF string
	User, Owner          User
	Grants               []Record
	Candidate            *User
	Connection           *connectionView
	HasConnections       bool
	BackURL              string
	Providers            []connectionView
	Installation         InstallationStatus
	GitHubMessage        string
	Ready                bool
}

func (h Handler) now() time.Time {
	if h.Now != nil {
		return h.Now()
	}
	return time.Now()
}
func userKey(id int64) string   { return strconv.FormatInt(id, 10) }
func grantsKey(c Config) string { return "grants:" + c.Generation }

func cookie(w http.ResponseWriter, name, value string, age int) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: value, Path: "/", MaxAge: age, Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode})
}

func readCookie(r *http.Request, name string) string {
	c, err := r.Cookie(name)
	if err != nil || len(c.Value) != 43 {
		return ""
	}
	return c.Value
}

func render(w http.ResponseWriter, status int, p page) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if err := pageTemplate.Execute(w, p); err != nil {
		slog.Error("management page rendering failed")
	}
}

func failure(w http.ResponseWriter, status int, message string) {
	render(w, status, page{Title: "Unable to continue", Message: message})
}

func unavailable(w http.ResponseWriter, err error) {
	// Errors returned by our storage/config clients are deliberately credential-free.
	slog.Error("management operation failed", "error", err.Error())
	failure(w, 503, "The operation could not be completed. Retry shortly; if it persists, ask your AWS operator to inspect the management logs.")
}

func (h Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	// no-referrer makes browsers send Origin: null on HTML form POSTs. Keep
	// same-origin forms verifiable, but never send referrers off this origin.
	w.Header().Set("Referrer-Policy", "same-origin")
	if r.URL.Path == "/auth/callback" {
		w.Header().Set("Referrer-Policy", "no-referrer")
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	// Browsers enforce form-action on the POST's redirect chain too. Permit
	// only our trusted OAuth origin in addition to this application's origin.
	w.Header().Set("Content-Security-Policy", "default-src 'none'; img-src 'self'; script-src 'self'; connect-src 'self'; style-src 'unsafe-inline'; form-action 'self' "+h.GitHub.OAuthURL+"; frame-ancestors 'none'; base-uri 'none'")
	w.Header().Set("Strict-Transport-Security", "max-age=31536000")
	if branding.ServeHTTP(w, r) {
		return
	}
	if r.Method == "GET" && r.URL.Path == "/assets/connection.js" {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		_, _ = w.Write(connectionScript)
		return
	}
	if r.Method == "GET" && r.URL.Path == "/assets/settings.js" {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		_, _ = w.Write(settingsScript)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/github/") {
		if h.Onboarding == nil {
			failure(w, 404, "This page does not exist.")
			return
		}
		h.Onboarding.ServeHTTP(w, r)
		return
	}
	if r.Method != "GET" && r.Method != "POST" {
		w.Header().Set("Allow", "GET, POST")
		failure(w, 405, "Method not allowed.")
		return
	}
	c, err := h.Config(r.Context())
	if errors.Is(err, ErrMissing) {
		render(w, 503, page{Title: "Connect GitHub", Message: "This installation is locked until its AWS operator completes mar github connect. The recovery-only mar access configure command can adopt an existing App. No visitor can claim access."})
		return
	}
	if err != nil || !c.Valid() {
		if err == nil {
			err = errors.New("invalid auth configuration")
		}
		unavailable(w, err)
		return
	}
	if r.Method == "POST" {
		if r.Header.Get("Origin") != c.Origin {
			failure(w, 403, "Request origin did not match this installation.")
			return
		}
		limit := requestBodyLimit(r.URL.Path)
		r.Body = http.MaxBytesReader(w, r.Body, limit)
		if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") || r.ParseForm() != nil {
			failure(w, 400, "Invalid form submission.")
			return
		}
	}
	if r.URL.Path == "/auth/login" && r.Method == "POST" {
		h.login(w, r, c)
		return
	}
	if r.URL.Path == "/auth/callback" && r.Method == "GET" {
		h.callback(w, r, c)
		return
	}
	s, err := h.session(r, c)
	if errors.Is(err, ErrMissing) {
		cookie(w, sessionCookie, "", -1)
		if r.URL.Path == "/" && r.Method == "GET" {
			render(w, 200, page{Title: "Your review workspace"})
			return
		}
		if r.URL.Path == "/settings" && r.Method == "GET" {
			render(w, 200, page{Title: "Sign in to configure reviews"})
			return
		}
		failure(w, 401, "Sign in before accessing this page.")
		return
	}
	if err != nil {
		unavailable(w, err)
		return
	}
	if r.Method == "POST" && (len(s.CSRF) != 43 || subtle.ConstantTimeCompare([]byte(r.PostForm.Get("csrf")), []byte(s.CSRF)) != 1) {
		failure(w, 403, "This form has expired. Reload the page and try again.")
		return
	}
	switch {
	case r.URL.Path == "/settings":
		h.settings(w, r, c, s)
	case strings.HasPrefix(r.URL.Path, "/connections/") && providerNames[strings.TrimPrefix(r.URL.Path, "/connections/")] != "":
		h.connection(w, r, c, s)
	case r.URL.Path == "/" && r.Method == "GET":
		h.home(w, r, c, s, nil)
	case r.URL.Path == "/auth/logout" && r.Method == "POST":
		_, err = h.Store.Take(r.Context(), "session:"+digest(readCookie(r, sessionCookie)), "value")
		if err != nil && !errors.Is(err, ErrMissing) {
			unavailable(w, err)
			return
		}
		cookie(w, sessionCookie, "", -1)
		http.Redirect(w, r, "/", 303)
	case (r.URL.Path == "/access/preview" || r.URL.Path == "/access/add") && r.Method == "POST":
		u, lookupErr := h.GitHub.Lookup(r.Context(), strings.TrimSpace(r.PostForm.Get("username")))
		if lookupErr != nil {
			failure(w, 400, lookupErr.Error()+". Check the username or retry later.")
			return
		}
		if u.ID == c.Owner.ID {
			failure(w, 409, "This account is already the installation owner.")
			return
		}
		if r.URL.Path == "/access/preview" {
			h.home(w, r, c, s, &u)
			return
		}
		if userKey(u.ID) != r.PostForm.Get("id") {
			failure(w, 409, "The account changed. Look up the username again before granting access.")
			return
		}
		err = h.Store.Create(r.Context(), grantsKey(c), userKey(u.ID), Record{User: u, Grant: secret()})
		if errors.Is(err, ErrExists) {
			failure(w, 409, "This account already has administrator access.")
			return
		}
		if err != nil {
			unavailable(w, err)
			return
		}
		slog.Info("management access granted", "actor_id", s.User.ID, "subject_id", u.ID)
		http.Redirect(w, r, "/", 303)
	case r.URL.Path == "/access/remove" && r.Method == "POST":
		id, parseErr := strconv.ParseInt(r.PostForm.Get("id"), 10, 64)
		if parseErr != nil || id <= 0 {
			failure(w, 400, "The account to remove is missing or invalid.")
			return
		}
		if id == c.Owner.ID {
			failure(w, 400, "The installation owner cannot be removed here.")
			return
		}
		_, err = h.Store.Take(r.Context(), grantsKey(c), userKey(id))
		if err != nil && !errors.Is(err, ErrMissing) {
			unavailable(w, err)
			return
		}
		slog.Info("management access removed", "actor_id", s.User.ID, "subject_id", id)
		http.Redirect(w, r, "/", 303)
	default:
		failure(w, 404, "Page not found.")
	}
}

func (h Handler) grant(ctx context.Context, c Config, u User) (string, error) {
	if u.ID == c.Owner.ID {
		return "owner", nil
	}
	r, err := h.Store.Get(ctx, grantsKey(c), userKey(u.ID))
	if err != nil {
		return "", err
	}
	if r.User.ID != u.ID || len(r.Grant) != 43 {
		return "", ErrMissing
	}
	return r.Grant, nil
}

func (h Handler) session(r *http.Request, c Config) (Record, error) {
	token := readCookie(r, sessionCookie)
	if token == "" {
		return Record{}, ErrMissing
	}
	s, err := h.Store.Get(r.Context(), "session:"+digest(token), "value")
	if err != nil {
		return s, err
	}
	if s.Expires <= h.now().Unix() || s.Generation != c.Generation || !s.User.valid() {
		return s, ErrMissing
	}
	g, err := h.grant(r.Context(), c, s.User)
	if err != nil {
		return s, err
	}
	if g != s.Grant {
		return s, ErrMissing
	}
	return s, nil
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil {
		return host
	}
	return strings.TrimSpace(r.RemoteAddr)
}

func (h Handler) login(w http.ResponseWriter, r *http.Request, c Config) {
	if old := readCookie(r, flowCookie); old != "" {
		f, err := h.Store.Get(r.Context(), "flow:"+digest(old), "value")
		if err == nil && f.Expires > h.now().Unix() && f.Generation == c.Generation && len(f.Verifier) == 43 {
			http.Redirect(w, r, h.GitHub.Authorize(c, old, f.Verifier), 303)
			return
		}
		if err != nil && !errors.Is(err, ErrMissing) {
			unavailable(w, err)
			return
		}
		if _, err = h.Store.Take(r.Context(), "flow:"+digest(old), "value"); err != nil && !errors.Is(err, ErrMissing) {
			unavailable(w, err)
			return
		}
	}
	if !h.admitLogin(w, r) {
		return
	}
	state, verifier := secret(), secret()
	err := h.Store.Create(r.Context(), "flow:"+digest(state), "value", Record{Verifier: verifier, Generation: c.Generation, Expires: h.now().Add(5 * time.Minute).Unix()})
	if err != nil {
		unavailable(w, err)
		return
	}
	cookie(w, flowCookie, state, 300)
	http.Redirect(w, r, h.GitHub.Authorize(c, state, verifier), 303)
}

func (h Handler) admitLogin(w http.ResponseWriter, r *http.Request) bool {
	ip := clientIP(r)
	if ip == "" {
		failure(w, 400, "Sign-in could not be started from this request.")
		return false
	}
	key := "login-rate:" + digest(ip)
	existing, err := h.Store.Get(r.Context(), key, "value")
	switch {
	case err == nil && existing.Expires > h.now().Unix():
		failure(w, 429, "Too many sign-in attempts. Retry shortly.")
		return false
	case err == nil:
		if _, err = h.Store.Take(r.Context(), key, "value"); err != nil && !errors.Is(err, ErrMissing) {
			unavailable(w, err)
			return false
		}
	case errors.Is(err, ErrMissing):
	default:
		unavailable(w, err)
		return false
	}
	err = h.Store.Create(r.Context(), key, "value", Record{Expires: h.now().Add(5 * time.Second).Unix()})
	if errors.Is(err, ErrExists) {
		failure(w, 429, "Too many sign-in attempts. Retry shortly.")
		return false
	}
	if err != nil {
		unavailable(w, err)
		return false
	}
	return true
}

func (h Handler) callback(w http.ResponseWriter, r *http.Request, c Config) {
	state := r.URL.Query().Get("state")
	if len(state) != 43 || subtle.ConstantTimeCompare([]byte(state), []byte(readCookie(r, flowCookie))) != 1 {
		failure(w, 400, "Sign-in did not match this browser. Start again.")
		return
	}
	f, err := h.Store.Take(r.Context(), "flow:"+digest(state), "value")
	if errors.Is(err, ErrMissing) {
		failure(w, 400, "Sign-in was already used or expired. Start again.")
		return
	}
	if err != nil {
		unavailable(w, err)
		return
	}
	cookie(w, flowCookie, "", -1)
	code := r.URL.Query().Get("code")
	if f.Expires <= h.now().Unix() || f.Generation != c.Generation || len(f.Verifier) != 43 || code == "" || len(code) > 512 || r.URL.Query().Get("error") != "" {
		failure(w, 400, "Sign-in expired or was cancelled. Start again.")
		return
	}
	u, err := h.GitHub.Authenticate(r.Context(), c, code, f.Verifier)
	if err != nil {
		failure(w, 502, err.Error())
		return
	}
	g, err := h.grant(r.Context(), c, u)
	if errors.Is(err, ErrMissing) {
		failure(w, 403, "You signed in successfully, but this GitHub account has not been granted access. Ask the installation owner to add your username.")
		return
	}
	if err != nil {
		unavailable(w, err)
		return
	}
	if old := readCookie(r, sessionCookie); old != "" {
		if _, err = h.Store.Take(r.Context(), "session:"+digest(old), "value"); err != nil && !errors.Is(err, ErrMissing) {
			unavailable(w, err)
			return
		}
	}
	token := secret()
	s := Record{User: u, Generation: c.Generation, Grant: g, CSRF: secret(), Expires: h.now().Add(8 * time.Hour).Unix()}
	if err = h.Store.Create(r.Context(), "session:"+digest(token), "value", s); err != nil {
		unavailable(w, err)
		return
	}
	cookie(w, sessionCookie, token, 8*3600)
	slog.Info("management sign-in succeeded", "user_id", u.ID)
	http.Redirect(w, r, "/", 303)
}

func (h Handler) home(w http.ResponseWriter, r *http.Request, c Config, s Record, candidate *User) {
	grants, err := h.Store.List(r.Context(), grantsKey(c))
	if err != nil {
		unavailable(w, err)
		return
	}
	sort.Slice(grants, func(i, j int) bool { return grants[i].User.Login < grants[j].User.Login })
	p := page{Title: "Your workspace", User: s.User, Owner: c.Owner, Grants: grants, CSRF: s.CSRF, Candidate: candidate, HasConnections: h.Connections != nil}
	if h.Connections != nil {
		h.readiness(r.Context(), &p)
	}
	render(w, 200, p)
}
