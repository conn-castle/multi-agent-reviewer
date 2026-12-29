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

const PrepareResultPath = "prepare/result.json.gz"

// PrepareDescriptionPath holds the pull request facts observed by the
// preparation that committed the result. It is optional evidence.
const PrepareDescriptionPath = "prepare/description.json"

// LicenseStatusPath is the only run artifact that may be overwritten.
const LicenseStatusPath = "license-status.json"

func SnapshotKey(runID, sha256 string) (string, error) {
	if !ValidID(runID) {
		return "", failure.New("snapshot run identity is invalid")
	}
	if !ValidSHA256(sha256) {
		return "", failure.New("snapshot digest is invalid")
	}
	return "snapshots/" + runID + "/" + sha256 + ".tar.gz", nil
}
