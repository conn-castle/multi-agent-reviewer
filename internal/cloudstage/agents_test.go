package cloudstage

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
)

func TestNormalizeEarlyManifestFailuresKeepScheduledAgentAndDiagnostics(t *testing.T) {
	for _, agent := range []string{reviewer.Claude, reviewer.Grok, ""} {
		for _, tc := range []struct {
			name, path, phase, diagnostic string
		}{
			{"provider", "providers/codex/review/codex00000000001/manifest.json", "download_provider_results", "provider completion manifest could not be verified"},
			{"run", "run-manifest.json", "download_run_manifest", "run manifest could not be verified"},
		} {
			t.Run(agent+"/"+tc.name, func(t *testing.T) {
				store, providers := fixtureRun(t, reviewer.Codex)
				reviewBranch(t, store, providers[0], "success")
				delete(store.objects, "runs/"+fixtureRunID+"/"+tc.path)
				records := captureStageLogs(t)
				out, err := runStage(t, Normalize, store, NormalizeRequest{RunID: fixtureRunID, Bucket: "mar-dev-bucket", Agent: agent, NormalizationAttemptID: fixtureNorm, Providers: providers, Fixture: true})
				wantAgent := agent
				if wantAgent == "" {
					wantAgent = reviewer.Codex
				}
				var failure *reviewer.Error
				if !errors.As(err, &failure) || failure.Provider != wantAgent || failure.Classification != stage.ClassificationArtifactTransfer {
					t.Fatalf("early failure lost scheduled stage identity: outcome=%+v err=%v", out, err)
				}
				if out.Status != "normalize_failed" || out.RunID != fixtureRunID || out.Message == "" || out.Message != failure.Message {
					t.Fatalf("failure outcome lost diagnosis: %+v", out)
				}
				completion := onlyRecord(t, records(), "normalization_completion")
				if completion["committed"] != false || completion["diagnostic"] != tc.diagnostic || completion["normalization_attempt_id"] != fixtureNorm {
					t.Fatalf("uncommitted diagnosis not logged: %v", completion)
				}
				failed := onlyRecord(t, records(), "stage_failure")
				if failed["message"] != out.Message || failed["run_id"] != fixtureRunID {
					t.Fatalf("returned diagnosis differs from failure log: %v", failed)
				}
				retained := false
				for key, body := range store.objects {
					if !strings.Contains(key, "/normalization/"+fixtureNorm+"/timing/") {
						continue
					}
					var event struct{ Name, Phase, Outcome string }
					if json.Unmarshal(body, &event) == nil && event.Name == tc.phase && event.Phase == "completed" && event.Outcome == "failed" {
						retained = true
					}
				}
				if !retained {
					t.Fatal("early manifest failure has no retained timing diagnostic")
				}
				if _, written := store.objects["runs/"+fixtureRunID+"/normalization/"+fixtureNorm+"/manifest.json"]; written {
					t.Fatal("unverified selection produced a normalization manifest")
				}
			})
		}
	}
}

type normalizationManifestFailureStore struct{ *memStore }

func (s normalizationManifestFailureStore) PutImmutable(ctx context.Context, bucket, key string, body io.Reader, size int64, sum, contentType string) error {
	if strings.Contains(key, "/normalization/") && strings.HasSuffix(key, "/manifest.json") {
		return errors.New("normalization manifest upload unavailable")
	}
	return s.memStore.PutImmutable(ctx, bucket, key, body, size, sum, contentType)
}

func TestNormalizeUncommittedFailurePrefersVerifiedAgent(t *testing.T) {
	store, providers := fixtureRun(t, reviewer.Codex)
	reviewBranch(t, store, providers[0], "success")
	req := NormalizeRequest{RunID: fixtureRunID, Bucket: "mar-dev-bucket", Agent: reviewer.Claude, NormalizationAttemptID: fixtureNorm, Providers: providers, Fixture: true}
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	out, err := Normalize(context.Background(), raw, Host{Store: normalizationManifestFailureStore{store}, Schemas: repoSchemas})
	var failure *reviewer.Error
	if !errors.As(err, &failure) || failure.Provider != reviewer.Codex || out.Status != "normalize_failed" || !strings.Contains(err.Error(), "scheduled combination agent differs from frozen run settings") {
		t.Fatalf("scheduled hint overrode verified frozen selection: outcome=%+v err=%v", out, err)
	}
}

func TestStageSetupFailuresNameSelectedAgent(t *testing.T) {
	config := filepath.Join(t.TempDir(), "invalid-aws-config")
	if err := os.WriteFile(config, []byte("[unclosed\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AWS_CONFIG_FILE", config)
	for _, agent := range []string{reviewer.Claude, reviewer.Grok} {
		for _, operation := range []string{"extract", "normalize"} {
			t.Run(operation+"/"+agent, func(t *testing.T) {
				var request any = ExtractRequest{RunID: fixtureRunID, Bucket: "test-artifacts", Agent: agent, Provider: reviewer.Codex, ProviderAttemptID: "codexattempt0001", NormalizationAttemptID: fixtureNorm}
				run := Extract
				if operation == "normalize" {
					request = NormalizeRequest{RunID: fixtureRunID, Bucket: "test-artifacts", Agent: agent, NormalizationAttemptID: fixtureNorm, Providers: []ProviderWork{{Provider: reviewer.Codex, ProviderAttemptID: "codexattempt0001"}}}
					run = Normalize
				}
				raw, err := json.Marshal(request)
				if err != nil {
					t.Fatal(err)
				}
				_, err = run(context.Background(), raw, Host{})
				var failure *reviewer.Error
				if !errors.As(err, &failure) || failure.Provider != agent {
					t.Fatalf("selected stage agent lost: %v", err)
				}
			})
		}
	}
}

func TestWrongStageImageFailsBeforeCredentialOrNativeSetup(t *testing.T) {
	t.Setenv("MAR_STAGE_AGENT", reviewer.Codex)
	n := &hostedNormalizer{}
	// Neither credentials nor model input exists: the frozen-agent mismatch
	// must be diagnosed before those can start or fail native work.
	err := n.Normalize(context.Background(), normalize.Request{Agent: reviewer.Claude, Model: "haiku", Reasoning: "medium"})
	var failure *reviewer.Error
	if !errors.As(err, &failure) || failure.Classification != reviewer.InvalidRequest || failure.Message != "stage runtime agent differs from frozen run settings" {
		t.Fatalf("wrong image was not rejected at selection: %v", err)
	}
}
