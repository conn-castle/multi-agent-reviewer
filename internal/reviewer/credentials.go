package reviewer

import (
	"regexp"
)

// High-confidence credential forms. Matches are never included in errors or
// manifests; a detection discards the body.
const pemNewline = `(?:\r?\n|\\r\\n|\\n)`
const privateKeyLabel = `(?:(?:RSA |EC |OPENSSH |DSA |ENCRYPTED )?PRIVATE KEY|PGP PRIVATE KEY BLOCK)`

// Traditional encrypted PEM and armored keys can have Key: Value headers
// before their payload. Require payload, not merely a quoted BEGIN marker.
// Single-line PEMs (env/JSON) may use spaces or omit the newline after BEGIN.
const privateKeyPayload = `-----BEGIN ` + privateKeyLabel + `-----[ \t]*(?:` + pemNewline + `)?(?:(?:[A-Za-z0-9-]+:[^\r\n\\]*|[ \t]*)(?:` + pemNewline + `|[ \t]+))*[ \t]*[A-Za-z0-9+/]{16,}`

var credentialPatterns = []*regexp.Regexp{
	// A header is syntax, not key material: security reviews quote it. Require
	// a following base64 payload, including truncated or JSON-escaped PEM.
	// Keep this distinct from the conservative diagnostic-stream redactor.
	regexp.MustCompile(privateKeyPayload),
	regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`),
	regexp.MustCompile(`\b(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{36,}\b`),
	regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{20,}\b`),
	regexp.MustCompile(`\bsk-ant-[A-Za-z0-9_-]{20,}\b`),
	regexp.MustCompile(`\bsk-(?:proj-|svcacct-)?[A-Za-z0-9]{20,}\b`),
	regexp.MustCompile(`\bxai-[A-Za-z0-9]{20,}\b`),
	regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{20,}\b`),
	regexp.MustCompile(`\bya29\.[0-9A-Za-z_-]{20,}`),
	regexp.MustCompile(`\b1//[0-9A-Za-z_-]{20,}`),
	regexp.MustCompile(`(?i)\b(?:postgres|mysql|mongodb|redis)://[^\s:]+:[^\s@]+@`),
	regexp.MustCompile(`(?i)\baws[_-]?secret[_-]?access[_-]?key\s*[=:]\s*\S+`),
}

// ContainsCredential reports whether body matches a high-confidence credential
// form. Matches are never included in errors or manifests.
func ContainsCredential(body []byte) bool {
	return containsCredential(body)
}

func containsCredential(body []byte) bool {
	for _, pattern := range credentialPatterns {
		if pattern.Find(body) != nil {
			return true
		}
	}
	return false
}

func zero(buf []byte) {
	for i := range buf {
		buf[i] = 0
	}
}
