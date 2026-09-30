package demo

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/containerrun"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

// Real images and native tools against a local git fixture. No AWS or GitHub
// requests are needed. This gate covers reviewers, not normalization/publication.
func TestNativeContainerQualification(t *testing.T) {
	if os.Getenv("MAR_NATIVE_CONTAINERS") != "1" {
		t.Skip("explicit native container qualification required")
	}
	if _, err := reviewer.LoadClaudeSetupToken(os.Getenv("MAR_CLAUDE_SETUP_TOKEN_FILE")); err != nil {
		t.Fatal("qualification requires the same Claude setup-token authentication as hosted MAR")
	}
	raw, err := os.ReadFile(os.Getenv("MAR_QUALIFICATION_SETTINGS"))
	if err != nil {
		t.Fatal("qualification settings snapshot required")
	}
	var snapshot reviewsettings.Snapshot
	if json.Unmarshal(raw, &snapshot) != nil || snapshot.Validate() != nil {
		t.Fatal("invalid settings snapshot")
	}
	previous := containerrun.Defaults
	containerrun.Defaults = map[string]containerrun.Selection{}
	defer func() { containerrun.Defaults = previous }()
	// The demo runs one native invocation per provider. Reject a roster it
	// cannot represent instead of silently qualifying different settings.
	for _, instance := range snapshot.Settings.ReviewerInstances() {
		if !instance.Enabled {
			continue
		}
		if _, exists := containerrun.Defaults[instance.Provider]; exists {
			t.Fatal("native container qualification requires one enabled instance per provider")
		}
		containerrun.Defaults[instance.Provider] = instance.Selection
	}
	for _, provider := range reviewsettings.Providers {
		if _, ok := containerrun.Defaults[provider]; !ok {
			t.Fatalf("native container qualification requires an enabled %s instance", provider)
		}
	}
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Minute)
	defer cancel()
	result, err := Run(ctx, Options{RepoRoot: root, Providers: reviewsettings.Providers, Timeout: 30 * time.Minute})
	t.Logf("retained native container evidence: %s", result.RunDir)
	if err != nil {
		t.Fatalf("native container qualification failed: %v", err)
	}
	if result.Failed || len(result.Results) != 4 {
		t.Fatal("incomplete native qualification")
	}
	for _, p := range result.Results {
		if p.Err != nil || p.Manifest.Outcome != "success" || p.Manifest.ArtifactSizeBytes == 0 {
			t.Errorf("%s did not retain a successful native review", p.Provider)
		}
		want := containerrun.Defaults[p.Provider]
		if p.Manifest.Model != want.Model || p.Manifest.Reasoning != want.Reasoning {
			t.Errorf("%s used incorrect settings", p.Provider)
		}
		if p.Manifest.CheckoutIntegrity != "clean" {
			t.Errorf("%s changed its checkout", p.Provider)
		}
	}
}
