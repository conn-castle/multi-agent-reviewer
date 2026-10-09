package artifacts

import (
	"path"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
)

const (
	maxKeyLength      = 1024
	maxRelativeLength = 512
)

// ValidRelativePath accepts a clean, slash-separated relative artifact path.
func ValidRelativePath(value string) error {
	if value == "" || len(value) > maxRelativeLength || !utf8.ValidString(value) {
		return failure.New("artifact path is invalid")
	}
	if strings.Contains(value, "\\") || strings.HasPrefix(value, "/") {
		return failure.New("artifact path is invalid")
	}
	if path.Clean(value) != value || value == "." || value == ".." || strings.HasPrefix(value, "../") {
		return failure.New("artifact path is invalid")
	}
	for _, segment := range strings.Split(value, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return failure.New("artifact path is invalid")
		}
		for _, r := range segment {
			if r < 32 || r == 127 || unicode.Is(unicode.Cc, r) {
				return failure.New("artifact path is invalid")
			}
		}
	}
	return nil
}

// RunPrefix is the S3 key prefix for one run.
func RunPrefix(runID string) string {
	return "runs/" + runID
}

// RunKey joins a run prefix with a validated relative artifact path.
func RunKey(runID, relative string) (string, error) {
	if !ValidID(runID) {
		return "", failure.New("run id is invalid")
	}
	return joinArtifactKey(RunPrefix(runID), relative)
}

func attemptSectionPrefix(runID, provider, attemptID, section string) (string, error) {
	if !ValidID(runID) || !ValidID(attemptID) {
		return "", failure.New("attempt identity is invalid")
	}
	// Must match reviewsettings.Providers; importing reviewsettings would create an import cycle.
	switch provider {
	case "codex", "claude", "antigravity", "grok", "muse":
	default:
		return "", failure.New("provider is invalid")
	}
	return RunPrefix(runID) + "/providers/" + provider + "/" + section + "/" + attemptID, nil
}

func normalizationPrefix(runID, attemptID string) (string, error) {
	if !ValidID(runID) || !ValidID(attemptID) {
		return "", failure.New("attempt identity is invalid")
	}
	return RunPrefix(runID) + "/normalization/" + attemptID, nil
}

func joinArtifactKey(prefix, relative string) (string, error) {
	if err := ValidRelativePath(relative); err != nil {
		return "", err
	}
	key := prefix + "/" + relative
	if len(key) > maxKeyLength {
		return "", failure.New("artifact path is invalid")
	}
	return key, nil
}

// AttemptPrefix is the S3 key prefix for one provider attempt.
func AttemptPrefix(runID, provider, attemptID string) (string, error) {
	return attemptSectionPrefix(runID, provider, attemptID, "review")
}

// AttemptKey joins an attempt prefix with a validated relative path.
func AttemptKey(runID, provider, attemptID, relative string) (string, error) {
	prefix, err := AttemptPrefix(runID, provider, attemptID)
	if err != nil {
		return "", err
	}
	return joinArtifactKey(prefix, relative)
}

// NormalizationPrefix is the S3 key prefix for the run-scoped normalization attempt.
func NormalizationPrefix(runID, attemptID string) (string, error) {
	return normalizationPrefix(runID, attemptID)
}

// NormalizationKey joins a run-scoped normalization prefix with a relative path.
func NormalizationKey(runID, attemptID, relative string) (string, error) {
	prefix, err := NormalizationPrefix(runID, attemptID)
	if err != nil {
		return "", err
	}
	return joinArtifactKey(prefix, relative)
}

// ExtractionPrefix is the S3 key prefix for one reviewer's per-source
// extraction within a run-scoped normalization attempt. It is distinct from
// the provider-writable review prefix and the grouping normalization prefix.
func ExtractionPrefix(runID, reviewerKey, normalizationAttemptID string) (string, error) {
	if !ValidID(runID) || !ValidID(normalizationAttemptID) || !validSegment(reviewerKey) {
		return "", failure.New("extraction identity is invalid")
	}
	return RunPrefix(runID) + "/extraction/" + reviewerKey + "/" + normalizationAttemptID, nil
}

// ExtractionKey joins an extraction prefix with a validated relative path.
func ExtractionKey(runID, reviewerKey, normalizationAttemptID, relative string) (string, error) {
	prefix, err := ExtractionPrefix(runID, reviewerKey, normalizationAttemptID)
	if err != nil {
		return "", err
	}
	return joinArtifactKey(prefix, relative)
}

func validSegment(value string) bool {
	return !strings.Contains(value, "/") && ValidRelativePath(value) == nil
}

// ManifestKey is the run completion marker.
func ManifestKey(runID string) (string, error) {
	return RunKey(runID, "run-manifest.json")
}
