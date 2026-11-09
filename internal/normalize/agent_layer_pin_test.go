package normalize

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestAgentLayerPinMatchesInstallers(t *testing.T) {
	root := repoRoot(t)
	dockerfile := readRepoFile(t, filepath.Join(root, "docker", "Dockerfile"))
	// The developer's Agent Layer pin is independent of the bundled runtime.
	// Verify the shipped installers against the runtime's canonical version.
	url := "https://github.com/conn-castle/agent-layer/releases/download/v" + agentLayerVersion + "/al-linux-amd64"
	imageSum := matchOne(t, dockerfile, "--checksum=sha256:([0-9a-f]{64}) \\\\\n\\s+--chmod=0555 \\\\\n\\s+"+regexp.QuoteMeta(url), "Dockerfile")
	workflowDownload := `gh release download v([0-9]+\.[0-9]+\.[0-9]+) --repo conn-castle/agent-layer --pattern al-linux-amd64 --output "\$RUNNER_TEMP/al"`
	workflowPin := `echo "([0-9a-f]{64})  \$RUNNER_TEMP/al" \| sha256sum --check`
	for _, name := range []string{"test.yml", "release.yml"} {
		workflow := readRepoFile(t, filepath.Join(root, ".github", "workflows", name))
		workflowVersion := matchOne(t, workflow, workflowDownload, name+" download")
		if workflowVersion != agentLayerVersion {
			t.Fatalf("Agent Layer version drift: runtime %s, %s %s", agentLayerVersion, name, workflowVersion)
		}
		workflowSum := matchOne(t, workflow, workflowPin, name)
		if imageSum != workflowSum {
			t.Fatalf("Agent Layer checksum drift: dockerfile %s, %s %s", imageSum, name, workflowSum)
		}
	}
	codex := readRepoFile(t, filepath.Join(root, "internal", "normalize", "codex.go"))
	dispatch := readRepoFile(t, filepath.Join(root, "internal", "normalize", "dispatch.go"))
	if !strings.Contains(codex, "Value: agentLayerVersion") || strings.Contains(codex, `AL_VERSION", Value: "`) {
		t.Fatal("codex normalizer must set AL_VERSION from agentLayerVersion")
	}
	if !strings.Contains(dispatch, `agentLayerVersion + "\n"`) {
		t.Fatal("dispatch workspace version must be agentLayerVersion")
	}
}

func readRepoFile(t *testing.T, path string) string {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func matchOne(t *testing.T, text, pattern, label string) string {
	t.Helper()
	re := regexp.MustCompile(pattern)
	found := re.FindAllStringSubmatch(text, -1)
	if len(found) != 1 {
		t.Fatalf("%s Agent Layer pin matched %d times", label, len(found))
	}
	return found[0][1]
}
