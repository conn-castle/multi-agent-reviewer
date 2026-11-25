package ecscompletion

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
)

func TestBrokerCompletesAnAttemptWithAnIncompleteOutputLaunch(t *testing.T) {
	b, request, api, store, raw := brokerFixture(t)
	const path = "providers/codex/review/codexattempt0001/"
	key := "runs/abcdefghijklmnop/" + path + "manifest.json"
	newKey := "runs/abcdefghijklmnop/review/codex/codex/codexattempt0001/result.json.gz"
	result, err := manifests.DecodeReviewResult(store.objects[newKey])
	if err != nil {
		t.Fatal(err)
	}
	delete(store.objects, newKey)
	manifest := result.Manifest
	task := base64.RawURLEncoding.EncodeToString([]byte(request.TaskARN))
	manifest.ExecutionEvidence = &reviewer.EvidenceReference{
		Path: path + "evidence/agent-output/0/" + task + "/",
		Gap:  "terminal part unavailable",
	}
	body, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	store.objects[key] = body
	// Derive the callback's digest from the exact updated manifest, using the
	// same independently verified result contract as the native task.
	request.ResultSHA256, err = cloudstage.CompletionResult(context.Background(), "review", raw, store)
	if err != nil {
		t.Fatal(err)
	}
	got, err := b.Handle(context.Background(), request)
	if err != nil || got.TaskARN != request.TaskARN || api.calls != 1 {
		t.Fatalf("callback = %+v, err = %v, task successes = %d", got, err, api.calls)
	}
}

func TestBrokerRejectsCorruptReviewBeforeCallback(t *testing.T) {
	const run, attempt = "abcdefghijklmnop", "codexattempt0001"
	for _, defect := range []string{"gzip trailer", "inline native digest", "missing historical native output"} {
		t.Run(defect, func(t *testing.T) {
			broker, request, api, store, _ := brokerFixture(t)
			key := "runs/" + run + "/" + manifests.ReviewResultPath("codex", "codex", attempt)
			result, err := manifests.DecodeReviewResult(store.objects[key])
			if err != nil {
				t.Fatal(err)
			}
			result.Manifest.Outcome, result.Manifest.Classification, result.Manifest.Failure = "success", "success", ""
			result.NativeOutput = []byte("A completed native review.\n")
			size, sum := artifacts.HashBytes(result.NativeOutput)
			result.Manifest.NativeOutput = &manifests.RetainedObject{SizeBytes: size, SHA256: sum}
			raw, err := manifests.EncodeReviewResult(result)
			if err != nil {
				t.Fatal(err)
			}
			store.objects[key] = raw
			switch defect {
			case "gzip trailer":
				raw[len(raw)-8] ^= 0xff
			case "inline native digest":
				reader, err := gzip.NewReader(bytes.NewReader(raw))
				if err != nil {
					t.Fatal(err)
				}
				jsonBody, err := io.ReadAll(reader)
				reader.Close()
				if err != nil {
					t.Fatal(err)
				}
				var fields map[string]json.RawMessage
				if err := json.Unmarshal(jsonBody, &fields); err != nil {
					t.Fatal(err)
				}
				altered := bytes.Clone(result.NativeOutput)
				altered[0] = 'B'
				fields["native_output"], _ = json.Marshal(altered)
				var modified bytes.Buffer
				writer := gzip.NewWriter(&modified)
				// Keep the committed header first so status still accepts it.
				if _, err := fmt.Fprintf(writer, `{"schema_version":"review-result.v1","manifest":%s,"measurements":%s,"native_output":%s,"capture":%s}`,
					fields["manifest"], fields["measurements"], fields["native_output"], fields["capture"]); err != nil {
					t.Fatal(err)
				}
				if err := writer.Close(); err != nil {
					t.Fatal(err)
				}
				store.objects[key] = modified.Bytes()
			case "missing historical native output":
				delete(store.objects, key)
				result.Manifest.NativeOutput.Path = "native-output"
				body, err := stage.EncodeAttempt(result.Manifest)
				if err != nil {
					t.Fatal(err)
				}
				store.objects["runs/"+run+"/"+manifests.ProviderAttemptPath("codex", attempt)] = body
			}
			ctx := t.Context()
			committed, err := stage.LoadProviderManifest(ctx, store, broker.Bucket, run, stage.ProviderAttemptIdentity{Provider: "codex", AttemptID: attempt})
			if err != nil {
				t.Fatalf("leading manifest should be readable: %v", err)
			}
			input, err := stage.LoadRunManifest(ctx, store, broker.Bucket, run)
			if err != nil {
				t.Fatal(err)
			}
			request.ResultSHA256, err = cloudstage.CompletionResultDigest([]manifests.ObjectIdentity{
				{Path: "run-manifest.json", SizeBytes: input.Size, SHA256: input.SHA256},
				{Path: committed.ManifestPath, SizeBytes: committed.ManifestSize, SHA256: committed.ManifestSHA256},
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := broker.Handle(ctx, request); err == nil || api.calls != 0 {
				t.Fatalf("broker accepted an invalid review: send calls=%d, error=%v", api.calls, err)
			}
		})
	}
}

func TestBrokerRejectsCorruptFindingsBeforeCallback(t *testing.T) {
	for _, mode := range []string{"extract", "normalize"} {
		t.Run(mode, func(t *testing.T) {
			broker, request, api, store, reviewRequest := brokerFixture(t)
			ctx := t.Context()
			var input cloudstage.PrepareRequest
			if err := json.Unmarshal([]byte(*api.ex.Input), &input); err != nil {
				t.Fatal(err)
			}
			provider := &input.Providers[0]
			provider.ProductOutcome = "success"
			*api.ex.Input = string(mustFindingsJSON(t, input))
			runKey := "runs/" + input.RunID + "/"
			// Replace only synthetic fixture state. Both workers bind the
			// successful native attempt to the same prepared run.
			diff := []byte("diff --git a/README b/README\nindex 1111111..2222222 100644\n--- a/README\n+++ b/README\n@@ -1 +1 @@\n-before\n+after\n")
			var run prepare.Manifest
			if err := json.Unmarshal(store.objects[runKey+"run-manifest.json"], &run); err != nil {
				t.Fatal(err)
			}
			for i := range run.Artifacts {
				if run.Artifacts[i].Path == "diff.patch" {
					run.Artifacts[i].SizeBytes, run.Artifacts[i].SHA256 = artifacts.HashBytes(diff)
				}
			}
			store.objects[runKey+"run-manifest.json"] = mustFindingsJSON(t, run)
			store.objects[runKey+"diff.patch"] = diff
			delete(store.objects, runKey+manifests.ReviewResultPath(provider.Provider, provider.ReviewerKey(), provider.ProviderAttemptID))
			host := cloudstage.Host{Store: store, Schemas: func() (findings.OperationSchemas, error) {
				return findings.LoadOperationSchemas(filepath.Join("..", "..", "schemas"))
			}}
			if _, err := cloudstage.Review(ctx, bytes.Replace(reviewRequest, []byte("usage_limit"), []byte("success"), 1), host); err != nil {
				t.Fatal(err)
			}
			n := cloudstage.NormalizeRequest{RunID: input.RunID, Bucket: input.Bucket, Provider: provider.Provider, ProviderAttemptID: provider.ProviderAttemptID,
				ConsolidationAttemptID: input.ConsolidationAttemptID, ProductOutcome: "success", Fixture: true}
			encoded := mustFindingsJSON(t, n)
			if out, err := cloudstage.Normalize(ctx, encoded, host); err != nil || out.Classification != "success" {
				t.Fatalf("Normalize setup: %+v %v", out, err)
			}
			path := manifests.NormalizeResultPath(provider.ReviewerKey(), input.ConsolidationAttemptID)
			if mode == "normalize" {
				encoded = mustFindingsJSON(t, cloudstage.ConsolidateRequest{RunID: input.RunID, Bucket: input.Bucket, Repository: input.Repository, PullNumber: input.PullNumber,
					ConsolidationAttemptID: input.ConsolidationAttemptID, Providers: input.Providers, Fixture: true})
				if out, err := cloudstage.Consolidate(ctx, encoded, host); err != nil || out.Classification != "success" {
					t.Fatalf("Consolidate setup: %+v %v", out, err)
				}
				path = manifests.ConsolidateResultPath(input.ConsolidationAttemptID)
			}
			definition := broker.Definitions[*api.task.TaskDefinitionArn]
			definition.Stage = mode
			broker.Definitions[*api.task.TaskDefinitionArn] = definition
			for i := range api.task.Overrides.ContainerOverrides[0].Environment {
				e := &api.task.Overrides.ContainerOverrides[0].Environment[i]
				if *e.Name == cloudstage.RequestEnv {
					*e.Value = string(encoded)
				}
			}
			validDigest, err := cloudstage.CompletionResult(ctx, mode, encoded, store)
			if err != nil {
				t.Fatal(err)
			}
			request.ResultSHA256 = validDigest
			if _, err := broker.Handle(ctx, request); err != nil || api.calls != 1 {
				t.Fatalf("valid %s did not reach callback: calls=%d error=%v", mode, api.calls, err)
			}
			api.calls = 0

			// Change an embedded member without changing its manifest pin.
			// Recompute the callback digest for the corrupted object.
			original := store.objects[runKey+path]
			var encodedResult bytes.Buffer
			z := gzip.NewWriter(&encodedResult)
			if mode == "extract" {
				doc, err := manifests.DecodeNormalizeResult(original)
				if err != nil {
					t.Fatal(err)
				}
				doc.Findings[0] ^= 0xff
				if err := json.NewEncoder(z).Encode(doc); err != nil {
					t.Fatal(err)
				}
			} else {
				doc, err := manifests.DecodeConsolidateResult(original)
				if err != nil {
					t.Fatal(err)
				}
				doc.Output[0] ^= 0xff
				if err := json.NewEncoder(z).Encode(doc); err != nil {
					t.Fatal(err)
				}
			}
			if err := z.Close(); err != nil {
				t.Fatal(err)
			}
			raw := encodedResult.Bytes()
			store.objects[runKey+path] = raw
			if mode == "extract" {
				if _, err := manifests.ReadNormalizeManifest(bytes.NewReader(raw)); err != nil {
					t.Fatal(err)
				}
			} else if _, err := manifests.ReadConsolidateManifest(bytes.NewReader(raw)); err != nil {
				t.Fatal(err)
			}
			ref := func(path string) manifests.ObjectIdentity {
				size, sum := artifacts.HashBytes(store.objects[runKey+path])
				return manifests.ObjectIdentity{Path: path, SizeBytes: size, SHA256: sum}
			}
			request.ResultSHA256, _ = cloudstage.CompletionResultDigest([]manifests.ObjectIdentity{
				ref("run-manifest.json"), ref(manifests.ReviewResultPath(provider.Provider, provider.ReviewerKey(), provider.ProviderAttemptID)), ref(path),
			})
			if _, err := broker.Handle(ctx, request); err == nil || api.calls != 0 {
				t.Fatalf("corrupt %s commit reached callback: calls=%d error=%v", mode, api.calls, err)
			} else if !strings.Contains(err.Error(), "result") {
				t.Fatalf("broker failed before verifying the result: %v", err)
			}
		})
	}
}

func mustFindingsJSON(t *testing.T, value any) []byte {
	t.Helper()
	b, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
