package reviewer

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var claudeSetupTokenForm = regexp.MustCompile(`^sk-ant-oat01-[A-Za-z0-9_-]{20,512}$`)

// ValidClaudeSetupToken reports whether token has the long-lived setup-token
// form that hosted and local Claude reviews accept. Every writer of the hosted
// setup-token parameter must check it so a malformed value never replaces a
// working credential.
func ValidClaudeSetupToken(token string) bool {
	return claudeSetupTokenForm.MatchString(token)
}

// LoadClaudeSetupToken reads an explicitly selected local copy of the hosted
// setup token. It never imports refresh-token/session state or logs the value.
func LoadClaudeSetupToken(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", classified(Claude, "auth-source", InvalidRequest, "setup-token file must be absolute")
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || strings.ContainsAny(path, ":\n\r") {
		return "", classified(Claude, "auth-source", AuthenticationRequired, "Claude setup-token file must be a private regular file")
	}
	body, err := readConfinedCredential(filepath.Dir(path), filepath.Base(path))
	if err != nil {
		return "", classified(Claude, "auth-source", AuthenticationRequired, "Claude setup-token file is missing or invalid")
	}
	defer zero(body)
	token := strings.TrimSpace(string(body))
	if !ValidClaudeSetupToken(token) {
		return "", classified(Claude, "auth-source", AuthenticationRequired, "Claude setup-token file is invalid")
	}
	return token, nil
}
