package ecscompletion

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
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
