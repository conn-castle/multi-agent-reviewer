package reviewer

import "github.com/conn-castle/multi-agent-reviewer/internal/credential"

// ContainsCredential reports whether body matches a high-confidence credential
// form. Matches are never included in errors or manifests.
func ContainsCredential(body []byte) bool {
	return containsCredential(body)
}

func containsCredential(body []byte) bool {
	return credential.Contains(body)
}

func zero(buf []byte) {
	for i := range buf {
		buf[i] = 0
	}
}
