package management

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

type User struct {
	ID    int64  `json:"id"`
	Login string `json:"login"`
	Type  string `json:"type"`
}

var usernamePattern = regexp.MustCompile(`^[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,37}[a-zA-Z0-9])?$`)

func ValidUsername(name string) bool {
	return usernamePattern.MatchString(name) && !strings.Contains(name, "--")
}

func secret() string {
	var b [32]byte
	_, _ = rand.Read(b[:]) // crypto/rand.Read terminates the process if entropy fails.
	return base64.RawURLEncoding.EncodeToString(b[:])
}

func digest(value string) string {
	sum := sha256.Sum256([]byte(value))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

type GitHub struct {
	HTTP             *http.Client
	APIURL, OAuthURL string
}

func NewGitHub() GitHub {
	return GitHub{HTTP: &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, APIURL: "https://api.github.com", OAuthURL: "https://github.com"}
}

func (g GitHub) request(ctx context.Context, method, endpoint, token string, form url.Values, result any) error {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return errors.New("GitHub request could not be prepared")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "multi-agent-reviewer")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	resp, err := g.HTTP.Do(req)
	if err != nil {
		return errors.New("GitHub is unavailable; retry shortly")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GitHub request rejected (HTTP %d)", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024+1))
	if err != nil || len(raw) > 64*1024 || json.Unmarshal(raw, result) != nil {
		return errors.New("GitHub returned an invalid response")
	}
	return nil
}

func (g GitHub) Lookup(ctx context.Context, name string) (User, error) {
	var user User
	if !ValidUsername(name) {
		return user, errors.New("enter a GitHub username, not an email or URL")
	}
	if err := g.request(ctx, "GET", g.APIURL+"/users/"+name, "", nil, &user); err != nil {
		return user, err
	}
	if !user.valid() || !strings.EqualFold(name, user.Login) {
		return User{}, errors.New("GitHub account is not a matching user")
	}
	return user, nil
}

func (u User) valid() bool { return u.ID > 0 && u.Type == "User" && ValidUsername(u.Login) }

func (g GitHub) Authorize(c Config, state, verifier string) string {
	v := url.Values{"client_id": {c.ClientID}, "redirect_uri": {c.Origin + "/auth/callback"}, "state": {state}, "code_challenge": {digest(verifier)}, "code_challenge_method": {"S256"}, "allow_signup": {"false"}}
	return g.OAuthURL + "/login/oauth/authorize?" + v.Encode()
}

func (g GitHub) Authenticate(ctx context.Context, c Config, code, verifier string) (User, error) {
	var token struct {
		AccessToken string `json:"access_token"`
		Error       string `json:"error"`
	}
	err := g.request(ctx, "POST", g.OAuthURL+"/login/oauth/access_token", "", url.Values{"client_id": {c.ClientID}, "client_secret": {c.ClientSecret}, "redirect_uri": {c.Origin + "/auth/callback"}, "code": {code}, "code_verifier": {verifier}}, &token)
	if err != nil {
		return User{}, err
	}
	if token.Error != "" || token.AccessToken == "" {
		return User{}, errors.New("GitHub authorization failed; start sign-in again")
	}
	var user User
	if err = g.request(ctx, "GET", g.APIURL+"/user", token.AccessToken, nil, &user); err != nil {
		return User{}, err
	}
	if !user.valid() {
		return User{}, errors.New("GitHub did not identify a user account")
	}
	return user, nil // No user access or refresh token is retained.
}
