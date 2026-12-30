package cloudstage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifactstest"
	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
)

func TestStagesLogRecoveryGenerationFromVerifiedStoredInput(t *testing.T) {
	t.Setenv("ECS_CONTAINER_METADATA_URI_V4", "")
	for _, tc := range []struct {
		name string
		run  func(context.Context, []byte, Host) (Outcome, error)
	}{
		{"prepare", Prepare}, {"normalize", Consolidate}, {"finalize", Publish},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// -9: the request carries Recovery generation 9 inline and no
			// stored input. The stages do not use an inline Recovery, so it is
			// never logged.
			for _, generation := range []int64{0, 4, -9} {
				path := StoredInputPath
				stored := PrepareRequest{
					RunID: fixtureRunID, Repository: "acme/widget", PullNumber: 1,
					Bucket: "mar-dev-bucket", ConsolidationAttemptID: fixtureNorm,
					Providers: []ProviderWork{{Provider: "codex", ProviderAttemptID: "codexattempt0001"}},
				}
				if generation > 0 {
					path = RecoveryInputPath(generation)
					stored.Recovery = &RecoveryReference{Generation: generation, OriginalInput: manifests.FixedObjectIdentity{SHA256: strings.Repeat("a", 64)}}
				}
				body, err := json.Marshal(stored)
				if err != nil {
					t.Fatal(err)
				}
				key := artifacts.RunPrefix(stored.RunID) + "/" + path
				host := Host{
					Mint: func(context.Context, string, string, bool) (string, error) { return "fixture-token", nil },
					Schemas: func() (findings.OperationSchemas, error) {
						return findings.OperationSchemas{}, errors.New("test schema unavailable")
					},
				}
				size, sum := artifacts.HashBytes(body)
				stored.Providers = nil
				// Hosted stages get the compact stored-input reference.
				stored.StoredInputPath = path
				stored.StoredInput = &manifests.FixedObjectIdentity{SizeBytes: size, SHA256: sum}
				// The request's own Recovery is not verified: only the stored
				// input's generation may reach the logs.
				stored.Recovery = &RecoveryReference{Generation: 9, OriginalInput: manifests.FixedObjectIdentity{SHA256: strings.Repeat("b", 64)}}
				var providers []ProviderWork
				if generation < 0 {
					path = "inline"
					providers = []ProviderWork{{Provider: "codex", ProviderAttemptID: "codexattempt0001"}}
					stored.Providers, stored.StoredInputPath, stored.StoredInput = providers, "", nil
				}
				var request any = stored
				switch tc.name {
				case "normalize":
					request = ConsolidateRequest{RunID: stored.RunID, Repository: stored.Repository, PullNumber: stored.PullNumber,
						Bucket: stored.Bucket, ConsolidationAttemptID: stored.ConsolidationAttemptID, StoredInputPath: stored.StoredInputPath, StoredInput: stored.StoredInput, Recovery: stored.Recovery, Providers: providers}
				case "finalize":
					request = PublishRequest{RunID: stored.RunID, Repository: stored.Repository, PullNumber: stored.PullNumber,
						Bucket: stored.Bucket, ConsolidationAttemptID: stored.ConsolidationAttemptID, StoredInputPath: stored.StoredInputPath, StoredInput: stored.StoredInput, Recovery: stored.Recovery, Providers: providers}
				}
				raw, err := json.Marshal(request)
				if err != nil {
					t.Fatal(err)
				}
				t.Run(path, func(t *testing.T) {
					checkGeneration := func(record map[string]any) {
						got, present := record["generation"]
						if present != (generation > 0) || present && got != float64(generation) {
							t.Fatalf("generation=%v present=%v, want %d in %v", got, present, generation, record)
						}
					}
					modes := []string{"stored"}
					if tc.name == "finalize" {
						modes = append(modes, "fallback")
					}
					for _, mode := range modes {
						t.Run(mode, func(t *testing.T) {
							fallback := mode == "fallback"
							store := &memStore{Store: artifactstest.Store{Objects: map[string][]byte{key: body}}}
							host := host
							host.Store = store
							var publishStore *publishResultStore
							if tc.name == "finalize" {
								publishStore = &publishResultStore{memStore: store, refuse: fallback}
								host.Store = publishStore
							}
							records := logctxtest.Capture(t, "cloudstage")
							out, stageErr := tc.run(context.Background(), raw, host)
							if stageErr == nil || out.Message == "cloud request is invalid" || out.Phase == "decode_request" || out.Phase == "hydrate_input" || out.Phase == "load_execution_input" {
								t.Fatalf("stage did not reach work after hydration: %+v, %v", out, stageErr)
							}
							lines := logctxtest.Lines(t, records.Bytes())
							checkGeneration(logctxtest.OnlyRecord(t, records.Bytes(), "stage_failure"))
							for _, line := range lines {
								if line["msg"] == "stage_timing" {
									t.Fatalf("unexpected timing log: %v", line)
								}
							}
							if tc.name == "prepare" {
								if len(store.Objects) != 1 {
									t.Fatal("failed Prepare retained artifacts")
								}
								return
							}
							if publishStore != nil {
								wantGeneration := max(int64(0), generation)
								key := fmt.Sprintf("runs/%s/publish/%d-0/result.json", fixtureRunID, wantGeneration)
								if !slices.Equal(publishStore.writes, []string{key}) {
									t.Fatalf("publish writes=%v", publishStore.writes)
								}
								if fallback {
									lost := logctxtest.OnlyRecord(t, records.Bytes(), "publish_result_storage_failed")
									if lost["generation"] != float64(wantGeneration) || lost["key"] != key || !out.DiagnosticsIncomplete {
										t.Fatalf("result storage failure=%v outcome=%+v", lost, out)
									}
								} else {
									requirePublishResult(t, store, fixtureRunID, wantGeneration, 0)
								}
							}
						})
					}
				})
			}
		})
	}
}
