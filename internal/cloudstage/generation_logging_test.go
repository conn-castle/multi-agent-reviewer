package cloudstage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
)

type loseStageCompletionTiming struct{ *memStore }

func (s loseStageCompletionTiming) PutImmutable(ctx context.Context, bucket, key string, body io.Reader, size int64, sum, contentType string) error {
	if strings.Contains(key, "/timing/") {
		data, err := io.ReadAll(body)
		if err != nil {
			return err
		}
		if bytes.Contains(data, []byte(`"name":"stage","phase":"completed"`)) {
			return errors.New("stage completion timing unavailable")
		}
		body = bytes.NewReader(data)
	}
	return s.memStore.PutImmutable(ctx, bucket, key, body, size, sum, contentType)
}

func TestStagesLogRecoveryGenerationFromVerifiedStoredInput(t *testing.T) {
	t.Setenv("ECS_CONTAINER_METADATA_URI_V4", "")
	for _, tc := range []struct {
		name string
		run  func(context.Context, []byte, Host) (Outcome, error)
	}{
		{"prepare", Prepare}, {"normalize", Normalize}, {"finalize", Finalize},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// -9: the request carries Recovery generation 9 inline and no
			// stored input. The stages do not use an inline Recovery, so it is
			// never logged.
			for _, generation := range []int64{0, 4, -9} {
				path := StoredInputPath
				stored := PrepareRequest{
					RunID: fixtureRunID, Repository: "acme/widget", PullNumber: 1,
					Bucket: "mar-dev-bucket", NormalizationAttemptID: fixtureNorm,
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
					Mint:        func(context.Context, string, string, bool) (string, error) { return "fixture-token", nil },
					TokenRunner: func(string) prepare.Runner { return nil },
					Schemas: func() (normalize.OperationSchemas, error) {
						return normalize.OperationSchemas{}, errors.New("test schema unavailable")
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
					request = NormalizeRequest{RunID: stored.RunID, Repository: stored.Repository, PullNumber: stored.PullNumber,
						Bucket: stored.Bucket, NormalizationAttemptID: stored.NormalizationAttemptID, StoredInputPath: stored.StoredInputPath, StoredInput: stored.StoredInput, Recovery: stored.Recovery, Providers: providers}
				case "finalize":
					request = FinalizeRequest{RunID: stored.RunID, Repository: stored.Repository, PullNumber: stored.PullNumber,
						Bucket: stored.Bucket, NormalizationAttemptID: stored.NormalizationAttemptID, StoredInputPath: stored.StoredInputPath, StoredInput: stored.StoredInput, Recovery: stored.Recovery, Providers: providers}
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
					for _, mode := range []string{"stored", "fallback"} {
						t.Run(mode, func(t *testing.T) {
							fallback := mode == "fallback"
							store := &memStore{objects: map[string][]byte{key: body}}
							host := host
							host.Store = store
							if fallback {
								host.Store = loseStageCompletionTiming{store}
							}
							records := captureStageLogs(t)
							out, stageErr := tc.run(context.Background(), raw, host)
							if stageErr == nil || out.Message == "cloud request is invalid" || out.Phase == "decode_request" || out.Phase == "hydrate_input" || out.Phase == "load_execution_input" {
								t.Fatalf("stage did not reach work after hydration: %+v, %v", out, stageErr)
							}
							lines := records()
							checkGeneration(onlyRecord(t, lines, "stage_failure"))
							logged := 0
							for _, line := range lines {
								event, _ := line["event"].(map[string]any)
								if line["msg"] == "stage_timing" && event["name"] == "stage" && event["phase"] == "completed" {
									checkGeneration(line)
									logged++
								}
							}
							stored := 0
							for timingKey, data := range store.objects {
								if !strings.Contains(timingKey, "/timing/") || !strings.HasSuffix(timingKey, ".json") || strings.HasSuffix(timingKey, "/task.json") {
									continue
								}
								var event map[string]any
								if err := json.Unmarshal(data, &event); err != nil {
									t.Fatal(err)
								}
								if event["name"] == "stage" && event["phase"] == "completed" {
									if _, ok := event["generation"]; ok || event["run_id"] != fixtureRunID || event["stage"] != tc.name {
										t.Fatalf("unexpected stored completion: %v", event)
									}
									stored++
								}
							}
							if fallback {
								if logged != 1 || stored != 0 {
									t.Fatalf("completion logs=%d objects=%d", logged, stored)
								}
								checkGeneration(onlyRecord(t, lines, "stage_timing_storage_failed"))
							} else if logged != 0 || stored != 1 {
								t.Fatalf("completion logs=%d objects=%d", logged, stored)
							}
						})
					}
				})
			}
		})
	}
}
