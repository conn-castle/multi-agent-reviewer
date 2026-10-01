package cloudstage

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/conn-castle/multi-agent-reviewer/internal/authhandoff"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// savedAccount reads only the provider's saved sign-in credential. A missing
// claim means the identity is unknown; it must never be inferred from the
// management user's GitHub account or from a local developer login.
func savedAccount(provider, root string) (*authhandoff.Account, error) {
	var name string
	switch provider {
	case reviewer.Codex, reviewer.Grok, reviewer.Muse:
		name = "auth.json"
	case reviewer.Antigravity:
		name = filepath.Join("antigravity-cli", "antigravity-oauth-token")
	default:
		return nil, nil
	}
	credentialRoot, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer credentialRoot.Close()
	f, err := credentialRoot.Open(name)
	if err != nil && provider == reviewer.Antigravity && errors.Is(err, os.ErrNotExist) {
		f, err = credentialRoot.Open("antigravity-oauth-token")
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("saved credential is not a regular file")
	}
	data, err := io.ReadAll(io.LimitReader(f, 1<<20+1))
	if err != nil || len(data) > 1<<20 {
		return nil, errors.New("saved credential could not be read")
	}
	var raw map[string]json.RawMessage
	if json.Unmarshal(data, &raw) != nil {
		return nil, errors.New("saved credential is not JSON")
	}
	account := &authhandoff.Account{}
	switch provider {
	case reviewer.Codex:
		var tokens struct {
			IDToken   string `json:"id_token"`
			AccountID string `json:"account_id"`
		}
		if json.Unmarshal(raw["tokens"], &tokens) != nil {
			return nil, errors.New("Codex credential tokens are invalid")
		}
		claims, err := identityClaims(tokens.IDToken)
		if err != nil {
			return nil, err
		}
		if claims["email_verified"] == true {
			account.Email, _ = claims["email"].(string)
		}
		account.ID = tokens.AccountID
		if namespace, ok := claims["https://api.openai.com/auth"].(map[string]any); ok {
			account.Plan, _ = namespace["chatgpt_plan_type"].(string)
			if account.ID == "" {
				account.ID, _ = namespace["chatgpt_account_id"].(string)
			}
		}
	case reviewer.Grok:
		if len(raw) != 1 {
			return nil, errors.New("Grok credential has ambiguous profiles")
		}
		for _, profile := range raw {
			var value struct {
				Email string `json:"email"`
				ID    string `json:"user_id"`
			}
			if json.Unmarshal(profile, &value) != nil {
				return nil, errors.New("Grok credential profile is invalid")
			}
			account.Email, account.ID = value.Email, value.ID
		}
	case reviewer.Muse:
		var providers struct {
			Meta struct {
				Email string `json:"user_email"`
			} `json:"meta"`
		}
		if json.Unmarshal(raw["providers"], &providers) != nil {
			return nil, errors.New("Muse credential profile is invalid")
		}
		account.Email = providers.Meta.Email
	case reviewer.Antigravity:
		var value struct {
			IDToken string `json:"id_token"`
		}
		if json.Unmarshal(data, &value) != nil {
			return nil, errors.New("Antigravity credential is invalid")
		}
		// Some native Antigravity logins persist only the OAuth access and
		// refresh tokens. Those do not identify an email without making a
		// separate Google API call, so leave identity unknown in that case.
		if value.IDToken == "" {
			return nil, nil
		}
		claims, err := identityClaims(value.IDToken)
		if err != nil {
			return nil, err
		}
		if claims["email_verified"] == true {
			account.Email, _ = claims["email"].(string)
		}
		account.ID, _ = claims["sub"].(string)
	}
	for _, value := range []string{account.Email, account.ID, account.Plan} {
		if len(value) > 254 || strings.TrimSpace(value) != value || strings.ContainsAny(value, "\r\n\x00") {
			return nil, errors.New("saved credential identity is invalid")
		}
	}
	if account.Email == "" && account.ID == "" && account.Plan == "" {
		return nil, nil
	}
	return account, nil
}

// JWT payloads are decoded for display only. Native authentication already
// succeeded; this does not independently verify current access or entitlement.
func identityClaims(token string) (map[string]any, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, errors.New("saved identity token is missing")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || len(payload) > 16<<10 {
		return nil, errors.New("saved identity token is invalid")
	}
	var claims map[string]any
	if json.Unmarshal(payload, &claims) != nil {
		return nil, errors.New("saved identity claims are invalid")
	}
	return claims, nil
}
