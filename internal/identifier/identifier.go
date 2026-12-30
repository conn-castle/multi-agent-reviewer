// Package identifier validates the public identifiers MAR accepts from GitHub,
// AWS records and the MAR account service.
package identifier

import (
	"regexp"
	"strings"
)

var (
	lowerHex    = regexp.MustCompile(`^[0-9a-f]*$`)
	safeID      = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
	githubOwner = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}$`)
	uuidV4      = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
)

// ValidGitHubOwner reports whether owner is safe to use as the owner of an
// existing repository. It admits legacy account names with a trailing or
// doubled hyphen, which GitHub no longer lets anyone register.
func ValidGitHubOwner(owner string) bool { return githubOwner.MatchString(owner) }

// ValidGitHubLogin reports whether login follows GitHub's current rules for a
// user or organization name.
func ValidGitHubLogin(login string) bool {
	return ValidGitHubOwner(login) && !strings.HasSuffix(login, "-") && !strings.Contains(login, "--")
}

// ValidUUIDv4 reports whether id is a lowercase, hyphenated version 4 UUID.
func ValidUUIDv4(id string) bool { return uuidV4.MatchString(id) }

// ValidLowerHex reports whether value has exactly length lowercase hex digits.
func ValidLowerHex(value string, length int) bool {
	return len(value) == length && lowerHex.MatchString(value)
}

// ValidCommit reports whether value is a full lowercase SHA-1 commit ID.
func ValidCommit(value string) bool { return ValidLowerHex(value, 40) }

// Safe permits bounded ASCII identifiers in logs and timing records.
func Safe(value string) bool { return safeID.MatchString(value) }
