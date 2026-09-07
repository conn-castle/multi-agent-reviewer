package management

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-lambda-go/events"
)

type memoryStore struct {
	mu      sync.Mutex
	records map[string]Record
	fail    bool
}

func newMemory() *memoryStore { return &memoryStore{records: map[string]Record{}} }
func (s *memoryStore) Get(_ context.Context, pk, sk string) (Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail {
		return Record{}, errors.New("store unavailable")
	}
	r, ok := s.records[pk+"/"+sk]
	if !ok {
		return r, ErrMissing
	}
	return r, nil
}
func (s *memoryStore) Create(_ context.Context, pk, sk string, r Record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail {
		return errors.New("store unavailable")
	}
	k := pk + "/" + sk
	if _, ok := s.records[k]; ok {
		return ErrExists
	}
	s.records[k] = r
	return nil
}
func (s *memoryStore) Take(_ context.Context, pk, sk string) (Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail {
		return Record{}, errors.New("store unavailable")
	}
	k := pk + "/" + sk
	r, ok := s.records[k]
	if !ok {
		return r, ErrMissing
	}
	delete(s.records, k)
	return r, nil
}
func (s *memoryStore) List(_ context.Context, pk string) ([]Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail {
		return nil, errors.New("store unavailable")
	}
	var out []Record
	for k, r := range s.records {
		if strings.HasPrefix(k, pk+"/") {
			out = append(out, r)
		}
	}
	return out, nil
}

type fixture struct {
	h         Handler
	config    Config
	store     *memoryStore
	user      User
	now       time.Time
	exchanges atomic.Int64
	challenge string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{store: newMemory(), user: User{ID: 10, Login: "owner", Type: "User"}, now: time.Unix(1800000000, 0)}
	f.config = Config{ClientID: "client", ClientSecret: "never-print-this-secret", Origin: "https://workspace.example", Owner: f.user, Generation: secret()}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/login/oauth/access_token":
			f.exchanges.Add(1)
			_ = r.ParseForm()
			if r.Method != "POST" || r.Form.Get("client_secret") != f.config.ClientSecret || r.Form.Get("code") == "" || digest(r.Form.Get("code_verifier")) != f.challenge || r.Form.Get("redirect_uri") != f.config.Origin+"/auth/callback" {
				t.Error("invalid OAuth exchange")
				http.Error(w, "bad", 400)
				return
			}
			fmt.Fprint(w, `{"access_token":"discard-me","refresh_token":"also-discard-me"}`)
		case "/user":
			if r.Header.Get("Authorization") != "Bearer discard-me" {
				t.Error("missing token")
			}
			_ = json.NewEncoder(w).Encode(f.user)
		case "/users/alice":
			_ = json.NewEncoder(w).Encode(User{ID: 20, Login: "alice", Type: "User"})
		case "/users/owner":
			_ = json.NewEncoder(w).Encode(f.config.Owner)
		case "/users/org":
			_ = json.NewEncoder(w).Encode(User{ID: 30, Login: "org", Type: "Organization"})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	f.h = Handler{Store: f.store, Config: func(context.Context) (Config, error) { return f.config, nil }, Now: func() time.Time { return f.now }, GitHub: GitHub{HTTP: server.Client(), APIURL: server.URL, OAuthURL: server.URL}}
	return f
}

func (f *fixture) request(method, path string, form url.Values, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, f.config.Origin+path, strings.NewReader(form.Encode()))
	if method == "POST" {
		r.Header.Set("Origin", f.config.Origin)
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for _, c := range cookies {
		r.AddCookie(c)
	}
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	return w
}
func resultCookie(t *testing.T, w *httptest.ResponseRecorder, name string) *http.Cookie {
	t.Helper()
	for _, c := range w.Result().Cookies() {
		if c.Name == name && c.MaxAge > 0 {
			return c
		}
	}
	t.Fatalf("missing %s cookie: %d %s", name, w.Code, w.Body.String())
	return nil
}
func (f *fixture) start(t *testing.T) (string, *http.Cookie) {
	t.Helper()
	w := f.request("POST", "/auth/login", nil)
	if w.Code != 303 {
		t.Fatalf("login: %d %s", w.Code, w.Body.String())
	}
	u, _ := url.Parse(w.Header().Get("Location"))
	f.challenge = u.Query().Get("code_challenge")
	if u.Query().Get("code_challenge_method") != "S256" || len(f.challenge) != 43 {
		t.Fatal("PKCE missing")
	}
	return u.Query().Get("state"), resultCookie(t, w, flowCookie)
}
func (f *fixture) login(t *testing.T) *http.Cookie {
	t.Helper()
	state, c := f.start(t)
	w := f.request("GET", "/auth/callback?code=valid&state="+state, nil, c)
	if w.Code != 303 {
		t.Fatalf("callback: %d %s", w.Code, w.Body.String())
	}
	return resultCookie(t, w, sessionCookie)
}
func csrf(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	m := regexp.MustCompile(`name="csrf" value="([^"]+)"`).FindStringSubmatch(w.Body.String())
	if len(m) != 2 {
		t.Fatalf("no csrf in %d %s", w.Code, w.Body.String())
	}
	return m[1]
}

func TestOwnerSignInAndProtectedPage(t *testing.T) {
	f := newFixture(t)
	if w := f.request("GET", "/", nil); w.Code != 200 || !strings.Contains(w.Body.String(), "Sign in with GitHub") {
		t.Fatal("missing sign-in page")
	}
	s := f.login(t)
	if !s.Secure || !s.HttpOnly || s.SameSite != http.SameSiteLaxMode || s.Path != "/" {
		t.Fatal("unsafe session cookie")
	}
	w := f.request("GET", "/", nil, s)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "@owner") || !strings.Contains(w.Body.String(), "GitHub username") {
		t.Fatalf("home: %d", w.Code)
	}
	if w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Content-Security-Policy") == "" {
		t.Fatal("security headers missing")
	}
	if w.Header().Get("Referrer-Policy") != "same-origin" {
		t.Fatal("HTML forms must preserve same-origin Origin headers")
	}
	if !strings.Contains(w.Header().Get("Content-Security-Policy"), "form-action 'self' "+f.h.GitHub.OAuthURL+";") {
		t.Fatal("OAuth form redirect blocked by CSP")
	}
	for _, r := range f.store.records {
		b, _ := json.Marshal(r)
		if strings.Contains(string(b), "discard-me") || strings.Contains(string(b), f.config.ClientSecret) {
			t.Fatal("provider credential persisted")
		}
	}
}

func TestAddConfirmRevokeAndRegrant(t *testing.T) {
	f := newFixture(t)
	owner := f.login(t)
	token := csrf(t, f.request("GET", "/", nil, owner))
	form := url.Values{"csrf": {token}, "username": {"alice"}}
	w := f.request("POST", "/access/preview", form, owner)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Confirm administrator access") {
		t.Fatal("missing confirmation")
	}
	f.user = User{ID: 20, Login: "alice", Type: "User"}
	state, c := f.start(t)
	if w = f.request("GET", "/auth/callback?code=valid&state="+state, nil, c); w.Code != 403 {
		t.Fatal("lookup granted access without confirmation")
	}
	form.Set("id", "21")
	if w = f.request("POST", "/access/add", form, owner); w.Code != 409 {
		t.Fatal("accepted changed account")
	}
	form.Set("id", "20")
	if w = f.request("POST", "/access/add", form, owner); w.Code != 303 {
		t.Fatalf("add: %d %s", w.Code, w.Body.String())
	}
	alice := f.login(t)
	if w = f.request("GET", "/", nil, alice); w.Code != 200 || !strings.Contains(w.Body.String(), "Signed in as") {
		t.Fatal("allowed user cannot enter")
	}
	remove := url.Values{"csrf": {token}, "id": {"20"}}
	if w = f.request("POST", "/access/remove", remove, owner); w.Code != 303 {
		t.Fatal("remove failed")
	}
	if w = f.request("GET", "/", nil, alice); strings.Contains(w.Body.String(), "Signed in as") {
		t.Fatal("removed user session survived")
	}
	if w = f.request("POST", "/access/add", form, owner); w.Code != 303 {
		t.Fatal("regrant failed")
	}
	if w = f.request("GET", "/", nil, alice); strings.Contains(w.Body.String(), "Signed in as") {
		t.Fatal("old session revived after regrant")
	}
	f.user.Login = "renamed"
	renamed := f.login(t)
	if w = f.request("GET", "/", nil, renamed); !strings.Contains(w.Body.String(), "@renamed") {
		t.Fatal("stable ID did not survive rename")
	}
}

func TestOAuthBrowserBindingExpiryReplayAndConcurrentConsume(t *testing.T) {
	f := newFixture(t)
	state, c := f.start(t)
	path := "/auth/callback?code=valid&state=" + state
	if w := f.request("GET", path, nil); w.Code != 400 || f.exchanges.Load() != 0 {
		t.Fatal("unbound callback exchanged code")
	}
	var wg sync.WaitGroup
	statuses := make(chan int, 2)
	for range 2 {
		wg.Add(1)
		go func() { defer wg.Done(); statuses <- f.request("GET", path, nil, c).Code }()
	}
	wg.Wait()
	close(statuses)
	counts := map[int]int{}
	for s := range statuses {
		counts[s]++
	}
	if counts[303] != 1 || counts[400] != 1 || f.exchanges.Load() != 1 {
		t.Fatalf("callback replay: %v", counts)
	}
	state, c = f.start(t)
	f.now = f.now.Add(6 * time.Minute)
	if w := f.request("GET", "/auth/callback?code=valid&state="+state, nil, c); w.Code != 400 || f.exchanges.Load() != 1 {
		t.Fatal("expired flow accepted")
	}
}

func TestCSRFLogoutRecoveryAndFailClosed(t *testing.T) {
	f := newFixture(t)
	s := f.login(t)
	token := csrf(t, f.request("GET", "/", nil, s))
	if w := f.request("POST", "/access/remove", url.Values{"id": {"10"}, "csrf": {token}}, s); w.Code != 400 {
		t.Fatal("owner removable")
	}
	if w := f.request("POST", "/access/add", url.Values{"username": {"alice"}, "id": {"20"}}, s); w.Code != 403 {
		t.Fatal("missing CSRF allowed")
	}
	r := httptest.NewRequest("POST", f.config.Origin+"/auth/login", nil)
	r.Header.Set("Origin", "https://attacker.example")
	w := httptest.NewRecorder()
	f.h.ServeHTTP(w, r)
	if w.Code != 403 {
		t.Fatal("cross-origin login allowed")
	}
	f.store.fail = true
	if w = f.request("GET", "/", nil, s); w.Code != 503 {
		t.Fatal("storage outage admitted user")
	}
	f.store.fail = false
	if w = f.request("POST", "/auth/logout", url.Values{"csrf": {token}}, s); w.Code != 303 {
		t.Fatal("logout failed")
	}
	if w = f.request("GET", "/", nil, s); strings.Contains(w.Body.String(), "Signed in as") {
		t.Fatal("logout session survived")
	}
	s = f.login(t)
	f.config.Generation = secret()
	if w = f.request("GET", "/", nil, s); strings.Contains(w.Body.String(), "Signed in as") {
		t.Fatal("recovery did not invalidate session")
	}
	s = f.login(t)
	f.now = f.now.Add(8 * time.Hour)
	if w = f.request("GET", "/", nil, s); strings.Contains(w.Body.String(), "Signed in as") {
		t.Fatal("expired session survived TTL delay")
	}
}

func TestLockedAndInvalidInputs(t *testing.T) {
	f := newFixture(t)
	f.h.Config = func(context.Context) (Config, error) { return Config{}, ErrMissing }
	if w := f.request("POST", "/auth/login", nil); w.Code != 503 || !strings.Contains(w.Body.String(), "installation is locked") {
		t.Fatal("unconfigured install was claimable")
	}
	for _, name := range []string{"", "@alice", "a@b.com", "../alice", "https://github.com/alice", "a--b", "-alice"} {
		if _, err := f.h.GitHub.Lookup(context.Background(), name); err == nil {
			t.Fatalf("accepted %q", name)
		}
	}
	if _, err := f.h.GitHub.Lookup(context.Background(), "org"); err == nil {
		t.Fatal("organization accepted as user")
	}
}

func TestRecoveryRevokesGrantsAndPendingFlows(t *testing.T) {
	f := newFixture(t)
	owner := f.login(t)
	form := url.Values{"csrf": {csrf(t, f.request("GET", "/", nil, owner))}, "username": {"alice"}, "id": {"20"}}
	if w := f.request("POST", "/access/add", form, owner); w.Code != 303 {
		t.Fatal("grant failed")
	}
	state, c := f.start(t)
	f.config.Generation = secret()
	if w := f.request("GET", "/auth/callback?code=valid&state="+state, nil, c); w.Code != 400 {
		t.Fatal("pre-recovery login flow survived")
	}
	f.user = User{ID: 20, Login: "alice", Type: "User"}
	state, c = f.start(t)
	if w := f.request("GET", "/auth/callback?code=valid&state="+state, nil, c); w.Code != 403 {
		t.Fatal("old grant allowed new login after recovery")
	}
}

func TestDeniedCancelledAndMalformedOAuth(t *testing.T) {
	for _, suffix := range []string{"&error=access_denied", "&code=" + strings.Repeat("x", 513), ""} {
		f := newFixture(t)
		state, c := f.start(t)
		w := f.request("GET", "/auth/callback?state="+state+suffix, nil, c)
		if w.Code != 400 || f.exchanges.Load() != 0 {
			t.Fatal("invalid callback exchanged token")
		}
		if w.Header().Get("Referrer-Policy") != "no-referrer" {
			t.Fatal("callback may expose query referrer")
		}
	}
}

func TestGitHubRateLimitsAndMalformedResponsesFailClosed(t *testing.T) {
	for _, status := range []int{403, 429, 500} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(status)
			fmt.Fprint(w, "sensitive upstream response")
		}))
		g := NewGitHub()
		g.APIURL = srv.URL
		_, err := g.Lookup(context.Background(), "alice")
		srv.Close()
		if err == nil || strings.Contains(err.Error(), "sensitive") {
			t.Fatal("lookup failed open or exposed body")
		}
	}
	for _, body := range []string{`not-json`, `{"id":0,"login":"alice","type":"User"}`, strings.Repeat("a", 65537)} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, body) }))
		g := NewGitHub()
		g.APIURL = srv.URL
		_, err := g.Lookup(context.Background(), "alice")
		srv.Close()
		if err == nil {
			t.Fatal("malformed response accepted")
		}
	}
}

func TestOAuthClientDoesNotForwardSecretsAcrossRedirects(t *testing.T) {
	var calls atomic.Int64
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1) }))
	defer target.Close()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer upstream.Close()
	g := NewGitHub()
	g.OAuthURL = upstream.URL
	_, err := g.Authenticate(context.Background(), Config{ClientID: "client", ClientSecret: "local-test-secret", Origin: "https://workspace.example"}, "code", "verifier")
	if err == nil || calls.Load() != 0 {
		t.Fatal("OAuth credentials followed upstream redirect")
	}
}

func TestFunctionURLAdapterPreservesCookiesAndRejectsBadBodies(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("state") != "abc" {
			t.Error("lost query")
		}
		if c, _ := r.Cookie("test"); c == nil || c.Value != "yes" {
			t.Error("lost cookie")
		}
		cookie(w, sessionCookie, strings.Repeat("a", 43), 3600)
		cookie(w, flowCookie, "", -1)
		w.WriteHeader(303)
	})
	adapter := FunctionURL(h)
	e := events.LambdaFunctionURLRequest{RawPath: "/auth/callback", RawQueryString: "state=abc", Cookies: []string{"test=yes"}}
	e.RequestContext.HTTP.Method = "GET"
	out, err := adapter(context.Background(), e)
	if err != nil || out.StatusCode != 303 || len(out.Cookies) != 2 {
		t.Fatalf("bad adapter: %+v %v", out, err)
	}
	e.IsBase64Encoded = true
	e.Body = "%%%"
	if out, _ = adapter(context.Background(), e); out.StatusCode != 400 {
		t.Fatal("malformed body accepted")
	}
}
