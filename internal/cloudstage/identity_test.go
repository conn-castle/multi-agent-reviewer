package cloudstage

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

func testJWT(payload string) string {
	return "header." + base64.RawURLEncoding.EncodeToString([]byte(payload)) + ".signature"
}

func TestSavedAccountUsesNativeSignInIdentity(t *testing.T) {
	tests := []struct {
		provider, path, body, email, id, plan string
	}{
		{reviewer.Muse, "auth.json", `{"providers":{"meta":{"mechanism":"oauth","user_email":"muse@example.test","access_token":"private"}}}`, "muse@example.test", "", ""},
		{reviewer.Codex, "auth.json", `{"tokens":{"id_token":"` + testJWT(`{"email":"codex@example.test","email_verified":true,"https://api.openai.com/auth":{"chatgpt_plan_type":"pro","chatgpt_account_id":"claim-account"}}`) + `","account_id":"selected-account","access_token":"private"}}`, "codex@example.test", "selected-account", "pro"},
		{reviewer.Grok, "auth.json", `{"https://auth.x.ai::user":{"email":"grok@example.test","user_id":"grok-user","refresh_token":"private"}}`, "grok@example.test", "grok-user", ""},
		{reviewer.Antigravity, filepath.Join("antigravity-cli", "antigravity-oauth-token"), `{"id_token":"` + testJWT(`{"email":"google@example.test","email_verified":true,"sub":"google-user"}`) + `","token":{"access_token":"private"}}`, "google@example.test", "google-user", ""},
	}
	for _, tt := range tests {
		t.Run(tt.provider, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, tt.path)
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(tt.body), 0600); err != nil {
				t.Fatal(err)
			}
			account, err := savedAccount(tt.provider, root)
			if err != nil || account == nil || account.Email != tt.email || account.ID != tt.id || account.Plan != tt.plan {
				t.Fatalf("identity not captured from %s sign-in: %+v %v", tt.provider, account, err)
			}
		})
	}
}

func TestSavedAccountOmitsUnverifiedCodexEmail(t *testing.T) {
	for _, payload := range []string{
		`{"email":"unverified@example.test","email_verified":false,"https://api.openai.com/auth":{"chatgpt_plan_type":"pro"}}`,
		`{"email":"unverified@example.test","https://api.openai.com/auth":{"chatgpt_plan_type":"pro"}}`,
	} {
		t.Run(payload, func(t *testing.T) {
			root := t.TempDir()
			body := `{"tokens":{"id_token":"` + testJWT(payload) + `","account_id":"selected-account","access_token":"private"}}`
			if err := os.WriteFile(filepath.Join(root, "auth.json"), []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
			account, err := savedAccount(reviewer.Codex, root)
			if err != nil || account == nil || account.Email != "" || account.ID != "selected-account" || account.Plan != "pro" {
				t.Fatalf("unverified email was displayed: %+v %v", account, err)
			}
		})
	}
}

func TestSavedAccountDoesNotInventMissingIdentity(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "auth.json"), []byte(`{"tokens":{"id_token":"`+testJWT(`{"sub":"someone"}`)+`"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	account, err := savedAccount(reviewer.Codex, root)
	if err != nil || account != nil {
		t.Fatalf("missing claim became account: %+v %v", account, err)
	}
	account, err = savedAccount(reviewer.Claude, root)
	if err != nil || account != nil {
		t.Fatalf("opaque Claude setup token became account: %+v %v", account, err)
	}
	path := filepath.Join(root, "antigravity-cli", "antigravity-oauth-token")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"auth_method":"consumer","token":{"access_token":"private","refresh_token":"private","expiry":"2026-09-25T00:00:00Z"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	account, err = savedAccount(reviewer.Antigravity, root)
	if err != nil || account != nil {
		t.Fatalf("Antigravity OAuth-only credential became account: %+v %v", account, err)
	}
}

func TestSavedAccountAntigravityAuthoritativeLayout(t *testing.T) {
	flatBody := `{"id_token":"` + testJWT(`{"email":"flat@example.test","email_verified":true,"sub":"flat-user"}`) + `"}`
	nestedBody := `{"id_token":"` + testJWT(`{"email":"nested@example.test","email_verified":true,"sub":"nested-user"}`) + `"}`
	nestedRel := filepath.Join("antigravity-cli", "antigravity-oauth-token")
	for _, tc := range []struct {
		name, wantEmail      string
		files                map[string]string
		mkdirNested, wantErr bool
	}{
		{"flat-only", "flat@example.test", map[string]string{"antigravity-oauth-token": flatBody}, false, false},
		{"both-uses-nested", "nested@example.test", map[string]string{"antigravity-oauth-token": flatBody, nestedRel: nestedBody}, true, false},
		{"deleted-nested-ignores-flat", "", map[string]string{"antigravity-oauth-token": flatBody}, true, true},
		{"truncated-nested-ignores-flat", "", map[string]string{"antigravity-oauth-token": flatBody, nestedRel: ""}, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if tc.mkdirNested {
				if err := os.MkdirAll(filepath.Join(root, "antigravity-cli"), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			for rel, body := range tc.files {
				if err := os.WriteFile(filepath.Join(root, rel), []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			account, err := savedAccount(reviewer.Antigravity, root)
			if tc.wantErr {
				if err == nil || account != nil {
					t.Fatalf("got account=%+v err=%v, want error", account, err)
				}
				return
			}
			if err != nil || account == nil || account.Email != tc.wantEmail {
				t.Fatalf("got account=%+v err=%v, want email %q", account, err, tc.wantEmail)
			}
		})
	}
}
