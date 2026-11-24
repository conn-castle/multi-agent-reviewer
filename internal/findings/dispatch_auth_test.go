package findings

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

func TestGrokDispatchReadsAndRefreshesSharedCredentialsAcrossContinuation(t *testing.T) {
	const refreshed = `{"auth_mode":"refreshed-subscription"}`
	runner := &correctingRunner{t: t}
	cfg, req := correctionFixture(t, runner)
	req.Agent = reviewer.Grok
	runner.respond = func(attempt int, spec reviewer.ProcessSpec, session string) (string, string) {
		path := envValue(spec.ExtraEnv, "GROK_AUTH_PATH")
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("Grok cannot read its selected credentials: %v", err)
		}
		if attempt == 1 {
			// Native Grok refreshes with an atomic replacement, so a private
			// snapshot or a symlink used as the writer path cannot suffice.
			candidate := filepath.Join(filepath.Dir(path), "refreshed-auth.json")
			if err := os.WriteFile(candidate, []byte(refreshed), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(candidate, path); err != nil {
				t.Fatal(err)
			}
			return "Still needs tool submissions.", session
		}
		if string(body) != refreshed {
			t.Fatal("continuation did not see the native credential refresh")
		}
		return submitConsolidationFixture(t, spec, validSelection), session
	}
	if err := NewDispatch(cfg).Run(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(filepath.Join(cfg.AuthSource, "auth.json"))
	if err != nil || string(body) != refreshed {
		t.Fatalf("native credential refresh was not persisted to shared storage: %v", err)
	}
	turns := readTurns(t, req.OutputPath)
	if len(turns) != 2 || turns[0].SessionID != turns[1].SessionID || turns[1].Classification != "success" {
		t.Fatalf("shared credentials did not support tool correction: %+v", turns)
	}
}

func TestMuseDispatchRequiresSubscriptionBeforeNativeLaunch(t *testing.T) {
	for _, operation := range []Operation{OpNormalize, OpConsolidate} {
		for _, mechanism := range []string{"api_key", "oauth"} {
			t.Run(string(operation)+"/"+mechanism, func(t *testing.T) {
				runner := &correctingRunner{t: t, respond: func(_ int, spec reviewer.ProcessSpec, session string) (string, string) {
					if operation == OpNormalize {
						agentTool(t, spec, findingEntry(t, "First issue.", "First issue.", "### First issue\n\nFirst issue."), "add")
						agentTool(t, spec, "", "finish")
						return "Saved through tools.", session
					}
					return submitConsolidationFixture(t, spec, validSelection), session
				}}
				cfg, req := correctionFixture(t, runner)
				req.Agent, req.Operation = reviewer.Muse, operation
				if operation == OpNormalize {
					req.InputPath = writeFile(t, filepath.Dir(req.OutputPath), "source.md", "First issue.")
					req.SchemaPath = writeFile(t, filepath.Dir(req.OutputPath), "extraction-schema.json", normalizationSchema)
				}
				writeFile(t, cfg.AuthSource, "auth.json", `{"providers":{"meta":{"mechanism":"`+mechanism+`","access_token":"synthetic-browser-token","api_key":"synthetic-minted-key"}}}`)
				err := NewDispatch(cfg).Run(context.Background(), req)
				if mechanism == "oauth" {
					if err != nil {
						t.Fatalf("browser OAuth with a minted key should be accepted: %v", err)
					}
					return
				}
				if reviewer.Classify(err) != reviewer.AuthenticationRequired {
					t.Fatalf("API-key account was not rejected: %v", err)
				}
				if len(runner.calls) != 0 {
					t.Fatal("native dispatch was invoked before subscription validation")
				}
				if _, err := os.Stat(req.OutputPath); !os.IsNotExist(err) {
					t.Fatal("rejected API-key account published stage output")
				}
			})
		}
	}
}
