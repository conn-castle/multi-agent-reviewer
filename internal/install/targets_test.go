package install_test

import (
	"encoding/json"
	"os"
	"regexp"
	"slices"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/install"
)

func TestTargetsMatchReleaseImages(t *testing.T) {
	source, err := os.ReadFile("../../scripts/package-release.mjs")
	if err != nil {
		t.Fatal(err)
	}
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
