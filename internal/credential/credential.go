// Package credential detects high-confidence credential forms. It has no
// MAR dependencies, so evidence handling and log screening share one detector.
package credential

import (
	"bytes"
	"regexp"
	"strings"
)

// High-confidence credential forms.
const pemNewline = `(?:\r?\n|\\r\\n|\\n)`
const PrivateKeyLabel = `(?:(?:RSA |EC |OPENSSH |DSA |ENCRYPTED )?PRIVATE KEY|PGP PRIVATE KEY BLOCK)`

// Traditional encrypted PEM and armored keys can have Key: Value headers
// before their payload. Require payload, not merely a quoted BEGIN marker.
// Single-line PEMs (env/JSON) may use spaces or omit the newline after BEGIN.
const PrivateKeyPayload = `-----BEGIN ` + PrivateKeyLabel + `-----[ \t]*(?:` + pemNewline + `)?(?:(?:[A-Za-z0-9-]+:[^\r\n\\]*|[ \t]*)(?:` + pemNewline + `|[ \t]+))*[ \t]*[A-Za-z0-9+/]{16,}`

var patterns = []*regexp.Regexp{
	// A header is syntax, not key material: security reviews quote it. Require
	// a following base64 payload, including truncated or JSON-escaped PEM.
	// Keep this distinct from the conservative diagnostic-stream redactor.
	regexp.MustCompile(PrivateKeyPayload),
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

// Prefix metadata is derived solely from the canonical regexes.
var prefixes = func() [][]byte {
	prefixes := make([][]byte, len(patterns))
	for i, pattern := range patterns {
		analysis := pattern
		if expression := pattern.String(); strings.HasPrefix(expression, `\b`) {
			// Removing only this leading zero-width assertion broadens matches.
			analysis = regexp.MustCompile(strings.TrimPrefix(expression, `\b`))
		}
		prefix, _ := analysis.LiteralPrefix()
		prefixes[i] = []byte(prefix)
	}
	return prefixes
}()

// Contains reports whether body matches a high-confidence credential form.
func Contains(body []byte) bool {
	for i, pattern := range patterns {
		if len(prefixes[i]) > 0 && !bytes.Contains(body, prefixes[i]) {
			continue
		}
		if pattern.Find(body) != nil {
			return true
		}
	}
	return false
}

// Redact replaces every high-confidence credential form in body with
// "[REDACTED]".
func Redact(body []byte) []byte {
	for i, pattern := range patterns {
		if len(prefixes[i]) > 0 && !bytes.Contains(body, prefixes[i]) {
			continue
		}
		body = pattern.ReplaceAll(body, []byte("[REDACTED]"))
	}
	return body
}
