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

func TestArtifactsMatchReleaseScript(t *testing.T) {
	_, filename, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("locate installer target test source")
	}
	script := filepath.Join(filepath.Dir(filename), "..", "..", "scripts", "package-release.mjs")
	source, err := os.ReadFile(script)
	if err != nil {
		t.Fatal(err)
	}
	for constant, want := range map[string][]string{"targets": install.Targets, "lambdaPackages": install.LambdaPackages} {
		// Test-only extraction of the current flat, JSON-compatible literal;
		// this pattern is not a general JavaScript or production parser.
		declared := regexp.MustCompile(`(?s)export const ` + constant + ` = (\[[^\]]*?),?\s*\];`).FindSubmatch(source)
		if declared == nil {
			t.Fatalf("%s declaration not found in scripts/package-release.mjs", constant)
		}
		var names []string
		if err := json.Unmarshal(append(declared[1], ']'), &names); err != nil {
			t.Fatalf("decode release %s: %v", constant, err)
		}
		if !slices.Equal(want, names) {
			t.Fatalf("installer %s %v differ from the release's %v", constant, want, names)
		}
	}
}
