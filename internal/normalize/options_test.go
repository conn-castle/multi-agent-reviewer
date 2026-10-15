package normalize

import (
	"context"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestDiscoverOptionsUsesIsolatedMetadataCommandOnly(t *testing.T) {
	for _, body := range []string{
		`{"agents":[{"agent":"codex","available":true,"model":{"source":"harness","supported":true,"suggestions":["gpt-6.1-sol"]},"reasoning_effort":{"suggestions":["low","xhigh"]}}]}`,
		`{"agents":[{"agent":"codex","available":true,"model":{"source":"catalog","supported":true,"suggestions":["invented-model"]},"reasoning_effort":{"suggestions":["low"]}}]}`,
		`{"agents":[{"agent":"codex","available":false}]}`,
		`{"agents":[]}`, `invalid json`,
	} {
		t.Run(body, func(t *testing.T) {
			calls := 0
			cfg, _ := correctionFixture(t, normalizeRunnerFunc(func(_ context.Context, spec reviewer.ProcessSpec) (reviewer.ProcessResult, error) {
				calls++
				if !reflect.DeepEqual(spec.Args, []string{"dispatch", "options"}) || len(spec.Stdin) != 0 {
					t.Fatalf("discovery invoked inference: %v", spec.Args)
				}
				data, err := os.ReadFile(filepath.Join(spec.Dir, ".agent-layer", "config.toml"))
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(string(data), "enabled = false") {
					t.Fatal("other agents were not disabled")
				}
				for _, env := range spec.ExtraEnv {
					if env.Name == "AL_NO_NETWORK" {
						t.Fatal("discovery disabled")
					}
				}
				return reviewer.ProcessResult{Stdout: []byte(body)}, nil
			}))
			result, err := (DispatchNormalizer{Config: cfg}).DiscoverOptions(context.Background(), "codex")
			want := strings.Contains(body, `"source":"harness"`)
			if (err == nil) != want || calls != 1 {
				t.Fatalf("result %+v error %v calls %d", result, err, calls)
			}
			if want && result.Models[0] != "gpt-6.1-sol" {
				t.Fatal("native catalog not preserved")
			}
		})
	}
}

func TestDiscoverOptionsPreservesEachProvidersModelsAndNativeEfforts(t *testing.T) {
	for _, agent := range reviewsettings.Providers {
		t.Run(agent, func(t *testing.T) {
			body := `{"agents":[{"agent":"` + agent + `","available":true,"model":{"source":"harness","supported":true,"suggestions":["provider-new-model"]},"reasoning_effort":{"suggestions":["native-new-effort"]}}]}`
			cfg, _ := correctionFixture(t, normalizeRunnerFunc(func(_ context.Context, spec reviewer.ProcessSpec) (reviewer.ProcessResult, error) {
				if !reflect.DeepEqual(spec.Args, []string{"dispatch", "options"}) {
					t.Fatal(spec.Args)
				}
				return reviewer.ProcessResult{Stdout: []byte(body)}, nil
			}))
			switch agent {
			case reviewer.Claude:
				writeFile(t, cfg.AuthSource, ".credentials.json", `{"claudeAiOauth":{}}`)
			case reviewer.Antigravity:
				writeFile(t, cfg.AuthSource, "antigravity-oauth-token", `{"token":{}}`)
			case reviewer.Muse:
				writeFile(t, cfg.AuthSource, "auth.json", `{"providers":{"meta":{"mechanism":"oauth","access_token":"synthetic-browser-token"}}}`)
			}
			choices, err := (DispatchNormalizer{Config: cfg}).DiscoverOptions(context.Background(), agent)
			if err != nil {
				t.Fatal(err)
			}
			if len(choices.Models) != 1 || choices.Models[0] != "provider-new-model" {
				t.Fatal(choices)
			}
			expected := []string{"native-new-effort"}
			if agent == reviewer.Antigravity {
				expected = []string{"low", "medium", "high"}
			}
			if !reflect.DeepEqual(choices.Efforts, expected) {
				t.Fatal(choices)
			}
		})
	}
}
