// Package githubapp mints one tightly scoped GitHub App installation token.
package githubapp

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubcli"
	"github.com/conn-castle/multi-agent-reviewer/internal/retry"
)

// The mint sentinels are MAR-authored failures, so a stage reports the fixed
// class sentence instead of an opaque failure. Mint errors match ErrMintFailed
// and exactly one class through errors.Is.
var (
	// ErrMintFailed is the stable, secret-safe failure returned by Mint.
	ErrMintFailed        = failure.New("GitHub installation token minting failed")
	ErrMintConfiguration = failure.New("GitHub installation token configuration is invalid")
	ErrMintPrivateKey    = failure.New("GitHub installation token private key is invalid")
	ErrMintTransport     = failure.New("GitHub installation token transport failed")
	ErrMintStatus        = failure.New("GitHub installation token request was rejected")
	ErrMintResponse      = failure.New("GitHub installation token response scope is invalid")
)

const (
	apiVersion       = "2022-11-28"
	apiAccept        = "application/vnd.github+json"
	userAgent        = "multi-agent-reviewer"
	jwtClockSkew     = 30 * time.Second
	jwtLifetime      = 540 * time.Second
	minTokenLifetime = 10 * time.Minute
	maxTokenLifetime = time.Hour
	maxResponseBytes = 256 << 10
	maxTokenBytes    = 4096
)

var (
	ownerPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}$`)
	repoPattern  = regexp.MustCompile(`^[A-Za-z0-9_.][A-Za-z0-9._-]{0,99}$`)
)

// ValidOwner reports whether owner is a valid GitHub user or organization name.
func ValidOwner(owner string) bool {
	return ownerPattern.MatchString(owner)
}

// ValidRepository reports whether name is a valid GitHub repository name
// (excluding "." and ".." path traversal segments and leading "-").
func ValidRepository(name string) bool {
	return name != "." && name != ".." && repoPattern.MatchString(name)
}

// Config binds this mint to one GitHub App installation.
type Config struct {
	Owner          string
	AppID          int64
	InstallationID int64
}

// Client has one bounded HTTP dependency. All token mints retry transient
// failures; repeating one can leave an unused token, which expires within an hour.
type Client struct {
	Config Config
	HTTP   *http.Client
	Now    func() time.Time
	APIURL string
}

// mintFailure is authored with the class sentence, while errors.Is still
// matches both ErrMintFailed and the class.
func mintFailure(class error) error {
	return &failure.Error{Message: class.Error(), Cause: errors.Join(ErrMintFailed, class)}
}

// Mint returns a selected-repository read-only installation token.
func (c Client) Mint(ctx context.Context, repository, privateKey string) (string, error) {
	return c.mintWithRetry(ctx, "github_preparation_token", repository, privateKey, map[string]string{"contents": "read", "pull_requests": "read"})
}

// MintPublication returns a selected-repository token with pull-request write.
func (c Client) MintPublication(ctx context.Context, repository, privateKey string) (string, error) {
	return c.mintWithRetry(ctx, "github_publication_token", repository, privateKey, map[string]string{"contents": "read", "pull_requests": "write"})
}

// MintReporting scopes the reporting token to one repository. GitHub applies
// pull-request write permission to reactions on a PR, even though its reaction
// endpoint and accepted-permissions header call the resource an issue.
func (c Client) MintReporting(ctx context.Context, repository, privateKey string) (string, error) {
	return c.mintWithRetry(ctx, "github_reporting_token", repository, privateKey, map[string]string{"checks": "write", "pull_requests": "write"})
}

func (c Client) mintWithRetry(ctx context.Context, operation, repository, privateKey string, permissions map[string]string) (string, error) {
	var token string
	var last error
	err := retry.Do(ctx, operation, func() error {
		token, last = c.mint(ctx, repository, privateKey, permissions)
		return last
	}, githubcli.TransientHTTPFailure)
	if err != nil && err == ctx.Err() {
		// Cancellation before the first attempt or during backoff.
		if last == nil {
			last = mintFailure(ErrMintTransport)
		}
		err = errors.Join(last, err)
	}
	if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
		// Stages attribute their deadlines by the context's cause.
		err = errors.Join(err, context.Cause(ctx))
	}
	return token, err
}

func (c Client) mint(ctx context.Context, repository, privateKey string, permissions map[string]string) (string, error) {
	if err := c.Config.Validate(repository); err != nil || len(privateKey) == 0 || len(privateKey) > maxResponseBytes {
		return "", mintFailure(ErrMintConfiguration)
	}
	key, err := parsePrivateKey([]byte(privateKey))
	if err != nil {
		return "", mintFailure(ErrMintPrivateKey)
	}
	now := time.Now().UTC()
	if c.Now != nil {
		now = c.Now().UTC()
	}
	jwt, err := signJWT(c.Config.AppID, key, now)
	if err != nil {
		return "", mintFailure(ErrMintPrivateKey)
	}
	body, err := json.Marshal(map[string]any{"repositories": []string{repository}, "permissions": permissions})
	if err != nil {
		return "", mintFailure(ErrMintConfiguration)
	}
	apiURL := c.APIURL
	if apiURL == "" {
		apiURL = "https://api.github.com"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(apiURL, "/")+fmt.Sprintf("/app/installations/%d/access_tokens", c.Config.InstallationID), bytes.NewReader(body))
	if err != nil {
		return "", mintFailure(ErrMintConfiguration)
	}
	req.Header.Set("Accept", apiAccept)
	req.Header.Set("Authorization", "Bearer "+jwt)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("X-GitHub-Api-Version", apiVersion)
	client := c.HTTP
	if client == nil {
		client = &http.Client{}
	}
	configuredClient := *client
	if configuredClient.Timeout <= 0 {
		configuredClient.Timeout = 15 * time.Second
	}
	if configuredClient.CheckRedirect == nil {
		configuredClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}
	response, err := configuredClient.Do(req)
	if err != nil || response == nil {
		return "", errors.Join(mintFailure(ErrMintTransport), githubcli.HTTPFailure("POST", req.URL.Path, 0, nil, nil, err))
	}
	defer response.Body.Close()
	limited := io.LimitReader(response.Body, maxResponseBytes+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		return "", errors.Join(mintFailure(ErrMintTransport), githubcli.HTTPFailure("POST", req.URL.Path, response.StatusCode, response.Header, nil, err))
	}
	if response.StatusCode != http.StatusCreated {
		return "", errors.Join(mintFailure(ErrMintStatus), githubcli.HTTPFailure("POST", req.URL.Path, response.StatusCode, response.Header, data, nil))
	}
	if len(data) > maxResponseBytes {
		return "", mintFailure(ErrMintTransport)
	}
	var tokenResponse installationTokenResponse
	if json.Unmarshal(data, &tokenResponse) != nil || !validResponse(tokenResponse, c.Config.Owner, repository, now, permissions) {
		return "", mintFailure(ErrMintResponse)
	}
	return tokenResponse.Token, nil
}

// Validate establishes the immutable connection boundary before HTTP work.
func (c Config) Validate(repository string) error {
	if !ValidOwner(c.Owner) || !ValidRepository(repository) || c.AppID <= 0 || c.AppID > 1_000_000_000 || c.InstallationID <= 0 || c.InstallationID > 9_000_000_000_000_000_000 {
		return ErrMintConfiguration
	}
	return nil
}

type installationTokenResponse struct {
	Token               string            `json:"token"`
	ExpiresAt           string            `json:"expires_at"`
	RepositorySelection string            `json:"repository_selection"`
	Repositories        []repository      `json:"repositories"`
	Permissions         map[string]string `json:"permissions"`
}

type repository struct {
	FullName string `json:"full_name"`
}

func validResponse(response installationTokenResponse, owner, name string, now time.Time, permissions map[string]string) bool {
	if len(response.Token) == 0 || len(response.Token) > maxTokenBytes || response.RepositorySelection != "selected" || len(response.Repositories) != 1 || !strings.EqualFold(response.Repositories[0].FullName, owner+"/"+name) {
		return false
	}
	expires, err := time.Parse(time.RFC3339, response.ExpiresAt)
	if err != nil || expires.Before(now.Add(minTokenLifetime)) || expires.After(now.Add(maxTokenLifetime+jwtClockSkew)) {
		return false
	}
	for name, value := range permissions {
		if response.Permissions[name] != value {
			return false
		}
	}
	for name, value := range response.Permissions {
		if name == "metadata" && value == "read" {
			continue
		}
		if expected, ok := permissions[name]; !ok || value != expected {
			return false
		}
	}
	return true
}

func parsePrivateKey(data []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(data)
	if block == nil || len(block.Bytes) == 0 {
		return nil, errors.New("private key is not PEM")
	}
	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return key, nil
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	rsaKey, ok := key.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("private key is not RSA")
	}
	return rsaKey, nil
}

func signJWT(appID int64, key *rsa.PrivateKey, now time.Time) (string, error) {
	encode := func(value any) (string, error) {
		data, err := json.Marshal(value)
		return base64.RawURLEncoding.EncodeToString(data), err
	}
	header, err := encode(map[string]string{"alg": "RS256", "typ": "JWT"})
	if err != nil {
		return "", err
	}
	claims, err := encode(map[string]any{"iat": now.Add(-jwtClockSkew).Unix(), "exp": now.Add(jwtLifetime).Unix(), "iss": strconv.FormatInt(appID, 10)})
	if err != nil {
		return "", err
	}
	unsigned := header + "." + claims
	digest := crypto.SHA256.New()
	digest.Write([]byte(unsigned))
	signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest.Sum(nil))
	if err != nil {
		return "", err
	}
	return unsigned + "." + base64.RawURLEncoding.EncodeToString(signature), nil
}

// AppJWT creates a short-lived App authentication token for installation
// discovery and configuration verification. It never persists the key.
func AppJWT(appID int64, privateKey string, now time.Time) (string, error) {
	if appID <= 0 || len(privateKey) == 0 || len(privateKey) > maxResponseBytes {
		return "", mintFailure(ErrMintConfiguration)
	}
	key, err := parsePrivateKey([]byte(privateKey))
	if err != nil {
		return "", mintFailure(ErrMintPrivateKey)
	}
	jwt, err := signJWT(appID, key, now.UTC())
	if err != nil {
		return "", mintFailure(ErrMintPrivateKey)
	}
	return jwt, nil
}
