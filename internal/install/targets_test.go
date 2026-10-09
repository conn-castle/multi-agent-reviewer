package install_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/install"
)

func TestTargetsMatchReleaseImages(t *testing.T) {
	_, filename, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("locate installer target test source")
	}
	script := filepath.Join(filepath.Dir(filename), "..", "..", "scripts", "package-release.mjs")
	source, err := os.ReadFile(script)
	if err != nil {
		t.Fatal(err)
	}
	// Test-only extraction of the current flat, JSON-compatible literal;
	// this pattern is not a general JavaScript or production parser.
	declared := regexp.MustCompile(`(?s)export const targets = (\[[^\]]*\]);`).FindSubmatch(source)
	if declared == nil {
		t.Fatal("targets declaration not found in scripts/package-release.mjs")
	}
	var targets []string
	if err := json.Unmarshal(declared[1], &targets); err != nil {
		t.Fatalf("decode release targets: %v", err)
	}
	if !slices.Equal(install.Targets, targets) {
		t.Fatalf("installer targets %v differ from release images %v", install.Targets, targets)
	}
}
