package reviewer

import (
	"strings"
	"testing"
)

// Expected outcomes follow the accepted credential forms and their documented
// thresholds, rather than the detector's derived optimization metadata.
func TestContainsCredentialFormsAndBoundaries(t *testing.T) {
	tokens := map[string]string{
		"aws-id":         "AKIA" + strings.Repeat("A", 16),
		"github-pat":     "github_pat_" + strings.Repeat("A", 20),
		"anthropic":      "sk-ant-" + strings.Repeat("A", 20),
		"openai":         "sk-" + strings.Repeat("A", 20),
		"openai-project": "sk-proj-" + strings.Repeat("A", 20),
		"openai-service": "sk-svcacct-" + strings.Repeat("A", 20),
		"xai":            "xai-" + strings.Repeat("A", 20),
		"google":         "AIza" + strings.Repeat("A", 20),
		"google-oauth":   "ya29." + strings.Repeat("A", 20),
		"google-refresh": "1//" + strings.Repeat("A", 20),
	}
	for _, prefix := range []string{"ghp_", "gho_", "ghu_", "ghs_", "ghr_"} {
		tokens[prefix] = prefix + strings.Repeat("A", 36)
	}
	for name, token := range tokens {
		t.Run(name, func(t *testing.T) {
			for _, surrounding := range []struct{ before, after string }{{"", ""}, {"review ", " end"}, {"\x00", "\x00"}, {"\xff\xfe", "\xc0\xaf"}, {"漢é", "🙂"}} {
				if !ContainsCredential([]byte(surrounding.before + token + surrounding.after)) {
					t.Error("credential missed at a non-word boundary")
				}
			}
			if ContainsCredential([]byte("_" + token)) {
				t.Error("credential detected without its required leading word boundary")
			}
		})
	}
	for _, body := range []string{
		"postgres://user:password@host", "MYSQL://user:password@host", "mongodb://user:password@host", "redis://user:password@host",
		"poſtgreſ://user:password@host", "myſql://user:password@host", "rediſ://user:password@host",
		"aws_secret_access_key = opaque", "AWS-SECRET-ACCESS-KEY: opaque", "awsSecretAccessKey=opaque", "awſ_ſecret_acceſſ_Key=opaque",
	} {
		if !ContainsCredential([]byte("review " + body)) {
			t.Errorf("credential form missed: %q", body)
		}
	}
	for _, body := range []string{
		"", "\x00\xff\xfe", "AKIA", "AKIA" + strings.Repeat("A", 15), "AKIA" + strings.Repeat("A", 17), "AKIA" + strings.Repeat("A", 16) + "_",
		"ghp_" + strings.Repeat("A", 35), "ghp_" + strings.Repeat("A", 36) + "_", "ghz_" + strings.Repeat("A", 36),
		"github_pat_" + strings.Repeat("A", 19), "sk-ant-short", "sk-", "xai-short", "AIza-short", "ya29.short", "1//short",
		"postgres://user@host", "aws_secret_access_key = ",
		`{"nested":"{\"token\":\"ghp_\"}"}`,
	} {
		if ContainsCredential([]byte(body)) {
			t.Errorf("noncredential detected: %q", body)
		}
	}
	if ContainsCredential(nil) {
		t.Error("nil body contains a credential")
	}
	// JSON quoting can retain a visible token or escape a character in it. The
	// byte detector screens the supplied bytes; recursive decoding is a caller's
	// separate validation boundary.
	if !ContainsCredential([]byte(`{"nested":"{\"token\":\"` + tokens["ghp_"] + `\"}"}`)) {
		t.Error("visible token in nested quoted JSON missed")
	}
	if ContainsCredential([]byte(`{"token":"\u0067hp_` + strings.Repeat("A", 36) + `"}`)) {
		t.Error("escaped token unexpectedly matched raw bytes")
	}
}

func TestContainsCredentialPEMPayloadSemantics(t *testing.T) {
	for _, label := range []string{"PRIVATE KEY", "RSA PRIVATE KEY", "EC PRIVATE KEY", "OPENSSH PRIVATE KEY", "DSA PRIVATE KEY", "ENCRYPTED PRIVATE KEY", "PGP PRIVATE KEY BLOCK"} {
		t.Run(label, func(t *testing.T) {
			for _, newline := range []string{"", "\n", "\r\n", `\n`, `\r\n`} {
				for _, size := range []int{0, 15, 16, 17} {
					body := []byte("prefix -----BEGIN " + label + "-----" + newline + strings.Repeat("A", size))
					if got := ContainsCredential(body); got != (size >= 16) {
						t.Errorf("newline=%q payload=%d: got %v", newline, size, got)
					}
				}
			}
			for _, newline := range []string{"\r\n", `\n`, `\r\n`} {
				body := []byte("-----BEGIN " + label + "-----" + newline + "Proc-Type: 4,ENCRYPTED" + newline + "DEK-Info: AES-256-CBC,0123456789ABCDEF" + newline + newline + strings.Repeat("A", 16))
				if !ContainsCredential(body) {
					t.Errorf("header-bearing PEM missed: newline=%q", newline)
				}
			}
		})
	}
	for _, body := range []string{
		"-----BEGIN PUBLIC KEY-----" + strings.Repeat("A", 16),
		"-----BEGIN PRIVATE KEY-----\\\\n" + strings.Repeat("A", 16),
		"-----BEGIN PRIVATE KEY-----\nAAAAAAAA\nAAAAAAAA",
	} {
		if ContainsCredential([]byte(body)) {
			t.Errorf("noncredential PEM detected: %q", body)
		}
	}
}
