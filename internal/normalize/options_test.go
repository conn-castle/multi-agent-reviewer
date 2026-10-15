package normalize

import (
	"context"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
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
