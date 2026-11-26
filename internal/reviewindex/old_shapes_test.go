package reviewindex_test

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/sfn/types"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/deployment"
	"github.com/conn-castle/multi-agent-reviewer/internal/hosted"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
)

type wire = map[string]any

func historicalSettings(shape string) wire {
	selection := wire{"model": "invented-selection", "reasoning": "low"}
	config := wire{"synthesis": selection}
	if shape == "provider-map" || shape == "nullable-instances" {
		providers := wire{}
		for _, provider := range []string{"codex", "claude", "antigravity", "grok"} {
			providers[provider] = wire{"enabled": provider == "codex", "model": "invented-reviewer", "reasoning": "low"}
		}
		config["reviewers"] = providers
		if shape == "nullable-instances" {
			config["reviewer_instances"] = nil
		}
	} else {
		config["reviewer_instances"] = []wire{{"id": "codex", "provider": "codex", "label": "Sample reviewer",
			"enabled": true, "model": "invented-reviewer", "reasoning": "low"}}
		if shape == "stage-settings" {
			agent := wire{"agent": "codex", "model": "invented-stage", "reasoning": "low"}
			config["normalization"], config["combination"] = agent, agent
			config["automatic_followups"] = 2
		}
	}
	return wire{"repository_id": 42, "revision": 3, "settings": config}
}

const historicalProviderID = "provider00000001"
const historicalNormID = "normalize0000001"

func syntheticID(label string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(label)))[:16]
}

func historicalInput(run string) hosted.ExecutionInput {
	return hosted.ExecutionInput{RunID: syntheticID(run), Bucket: testBucket, Repository: "test-owner/sample", PullNumber: 17,
		ConsolidationAttemptID: historicalNormID, Providers: []cloudstage.ProviderWork{{Provider: "codex", ProviderAttemptID: historicalProviderID}}}
}

func historicalPut(t *testing.T, s fixtureStore, run, rel string, body any) manifests.ObjectIdentity {
	t.Helper()
	ref := put(t, s, runKey(run, rel), encode(t, body))
	ref.Path = rel
	return ref
}

// withMember encodes body and appends one more member, so a decoder sees it
// after every original member.
func withMember(t *testing.T, body any, name string, value any) []byte {
	t.Helper()
	encoded := encode(t, body)
	member := append(encode(t, name), ':')
	return append(append(append(encoded[:len(encoded)-1:len(encoded)-1], ','), member...), append(encode(t, value), '}')...)
}

func historicalRun(t *testing.T, s fixtureStore, i hosted.ExecutionInput, version int, shape string, explicit bool) (wire, manifests.ObjectIdentity) {
	t.Helper()
	diff := put(t, s, runKey(i.RunID, "diff.patch"), []byte("synthetic diff\n"))
	diff.Path = "diff.patch"
	manifest := wire{
		"schema_version": fmt.Sprintf("run-manifest.v%d", version), "run_id": i.RunID,
		"repository": prepare.RepositoryIdentity{ID: 42, Owner: "test-owner", Name: "sample"}, "pull_request": i.PullNumber,
		"base_commit": strings.Repeat("a", 40), "head_commit": strings.Repeat("b", 40),
		"merge_base_commit": strings.Repeat("c", 40), "prepared_at": origin.Format(time.RFC3339),
	}
	artifacts := []manifests.ObjectIdentity{diff, {Path: "checkout.tar.gz", SizeBytes: 10, SHA256: strings.Repeat("d", 64)}}
	if version == 1 {
		manifest["selected_providers"] = []string{"codex"}
		artifacts = append(artifacts, manifests.ObjectIdentity{Path: "context/README.md", SizeBytes: 10, SHA256: strings.Repeat("e", 64)})
	}
	if version == 2 || explicit {
		manifest["selected_reviewers"] = []string{"codex"}
	}
	if shape != "" {
		manifest["settings"] = historicalSettings(shape)
	}
	manifest["artifacts"] = artifacts
	return manifest, diff
}

func historicalInputWire(i hosted.ExecutionInput, shape string) wire {
	raw := wire{"run_id": i.RunID, "bucket": i.Bucket, "repository": i.Repository, "pull_number": i.PullNumber,
		"normalization_attempt_id": i.ConsolidationAttemptID, "providers": i.Providers, "automatic": i.Automatic}
	if shape != "" {
		raw["settings"] = historicalSettings(shape)
	}
	if i.Deployment != nil {
		raw["deployment"] = i.Deployment
	}
	if i.Recovery != nil {
		raw["recovery"], raw["stored_input_path"] = i.Recovery, i.StoredInputPath
	}
	return raw
}

func TestHistoricalRunAndInputShapes(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	cases := []struct {
		run, settings string
		version       int
		explicit      bool
		input         string
		deployment    bool
	}{
		{"v1plain", "", 1, false, "", false},
		{"v1map", "provider-map", 1, false, "", false},
		{"v1instances", "instances", 1, true, "instances", false},
		{"v2map", "nullable-instances", 2, true, "nullable-instances", true},
		{"v2instances", "instances", 2, true, "instances", true},
		{"v2stages", "stage-settings", 2, true, "stage-settings", true},
		{"v2fixture", "", 2, true, "fixture", false}, // Live-reader baseline.
	}
	for _, tc := range cases {
		i := historicalInput(tc.run)
		m, _ := historicalRun(t, s, i, tc.version, tc.settings, tc.explicit)
		historicalPut(t, s, i.RunID, "run-manifest.json", m)
		if tc.input != "" {
			shape := tc.input
			if shape == "fixture" {
				i.Providers[0].ProductOutcome = "success"
				shape = ""
			}
			if tc.deployment {
				i.Deployment = retainDeployment(t, s)
			}
			historicalPut(t, s, i.RunID, cloudstage.StoredInputPath, historicalInputWire(i, shape))
		}
	}
	historicalPut(t, s, syntheticID("v1plain"), "status/timing/trace/0001.json", "inventory only")
	historicalPut(t, s, syntheticID("v1plain"), "context/README.md", "inventory only")
	historicalPut(t, s, syntheticID("v1plain"), "context/notes/data.json", "inventory only")
	report := runLoad(t, url, s, false)
	if len(report.Unrecognized) != 0 {
		t.Fatalf("inventory reported unknown: %v", report.Unrecognized)
	}
	for _, tc := range cases {
		t.Run(tc.run, func(t *testing.T) {
			run := syntheticID(tc.run)
			get(t, c, true, `SELECT repository_id=42 AND pull_number=17 AND repository_name='test-owner/sample'
				AND base_commit=repeat('a',40) AND head_commit=repeat('b',40) AND merge_base_commit=repeat('c',40)
				AND prepared_at=$2 FROM mar_index.reviews WHERE run_id=$1`, run, origin)
			if tc.explicit {
				get(t, c, true, `SELECT selected_reviewers='["codex"]'::jsonb FROM mar_index.reviews WHERE run_id=$1`, run)
			} else {
				get(t, c, true, `SELECT selected_reviewers IS NULL AND unavailable->>'selected_reviewers'='not_recorded_in_layout'
					FROM mar_index.reviews WHERE run_id=$1`, run)
			}
			if tc.input == "fixture" {
				get(t, c, true, `SELECT fixture FROM mar_index.reviews WHERE run_id=$1`, run)
			}
			if tc.input == "" {
				get(t, c, int64(1), `SELECT count(*) FROM mar_index.executions WHERE run_id=$1`, run)
				get(t, c, "not_recorded_in_layout", `SELECT unavailable->>'automatic' FROM mar_index.reviews WHERE run_id=$1`, run)
				return
			}
			get(t, c, false, `SELECT automatic FROM mar_index.reviews WHERE run_id=$1`, run)
			get(t, c, true, `SELECT requested_by IS NULL AND unavailable->>'requested_by'='not_recorded_in_layout'
				AND ran IS NULL AND unavailable->>'ran'='missing_object' FROM mar_index.executions WHERE run_id=$1`, run)
			if tc.deployment {
				get(t, c, true, `SELECT deployment_sha256 IS NOT NULL FROM mar_index.executions WHERE run_id=$1`, run)
			} else {
				get(t, c, true, `SELECT deployment_sha256 IS NULL AND unavailable->>'deployment_sha256'='not_recorded_in_layout'
					FROM mar_index.executions WHERE run_id=$1`, run)
			}
		})
	}
	get(t, c, int64(11), "SELECT min(projection_version) FROM mar_index.load_state")
	get(t, c, int64(5), "SELECT version FROM mar_index.schema_version")
}

func historicalResume(i hosted.ExecutionInput, root manifests.ObjectIdentity) hosted.ExecutionInput {
	i.Recovery = &cloudstage.RecoveryReference{RequestedBy: 27, Generation: 1,
		OriginalInput: manifests.FixedObjectIdentity{SizeBytes: root.SizeBytes, SHA256: root.SHA256}, PreviousInput: root}
	i.StoredInputPath = cloudstage.RecoveryInputPath(1)
	i.ConsolidationAttemptID = syntheticID(i.RunID + "/1/normalization")
	return i
}

func TestHistoricalResumeBindsOriginalInputAndRequester(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	for _, shape := range []string{"nullable-instances", "instances", "stage-settings"} {
		i := historicalInput("resume-" + shape)
		i.Deployment = retainDeployment(t, s)
		root := historicalPut(t, s, i.RunID, cloudstage.StoredInputPath, historicalInputWire(i, shape))
		i = historicalResume(i, root)
		i.Providers[0].ReuseNative = true
		historicalPut(t, s, i.RunID, i.StoredInputPath, historicalInputWire(i, shape))
	}
	runLoad(t, url, s, false)
	get(t, c, int64(3), `SELECT count(*) FROM mar_index.executions WHERE generation=1 AND requested_by=27
		AND deployment_sha256 IS NOT NULL AND execution_arn IS NULL AND unavailable->>'execution_arn'='missing_object'
		AND sources @> jsonb_build_array(jsonb_build_object('key','runs/' || run_id || '/execution-input.json'))`)
	get(t, c, int64(3), `SELECT count(*) FROM mar_index.executions WHERE generation=0 AND requested_by IS NULL
		AND unavailable->>'requested_by'='not_recorded_in_layout'`)
}

func TestHistoricalAdmissionAndDeployment(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	invalidAdmissions := []string{"other-run", "different-automatic", "different-repository", "malformed-digest", "uppercase-commit",
		"admission-case-variant-member"}
	for _, kind := range []string{"accepted", "duplicate_head", "other-run", "different-automatic", "different-repository",
		"malformed-digest", "uppercase-commit", "manifest-repository-conflict", "manifest-head-conflict", "manifest-base-conflict",
		"manifest-agrees", "wrong-deployment",
		"legacy-input", "no-input", "automatic-unrecorded", "deployment-repeated-member", "admission-case-variant-member"} {
		i := historicalInput("admit-" + kind)
		admission := cloudstage.AdmissionHandoff{Schema: "admission.v1", RepositoryID: 42,
			InputSHA256: strings.Repeat("f", 64), // Digest of a different request representation.
			Admission: reviewprogress.Admission{RunID: i.RunID, Ordinal: 1,
				Head: strings.Repeat("b", 40), Base: strings.Repeat("a", 40)}}
		switch kind {
		case "duplicate_head":
			admission.Admission.Ordinal, admission.Admission.Rejection = 0, kind
		case "other-run":
			admission.Admission.RunID = syntheticID("a-different-run")
		case "different-automatic", "automatic-unrecorded":
			admission.Admission.Automatic = true
		case "different-repository":
			admission.RepositoryID++
		case "malformed-digest":
			admission.InputSHA256 = "not-a-digest"
		case "uppercase-commit":
			admission.Admission.Head = strings.Repeat("B", 40)
		case "manifest-repository-conflict", "manifest-head-conflict", "manifest-base-conflict", "manifest-agrees":
			switch kind {
			case "manifest-repository-conflict":
				admission.RepositoryID++
			case "manifest-head-conflict":
				admission.Admission.Head = strings.Repeat("c", 40)
			case "manifest-base-conflict":
				admission.Admission.Base = strings.Repeat("c", 40)
			}
			m, _ := historicalRun(t, s, i, 2, "", true)
			historicalPut(t, s, i.RunID, "run-manifest.json", m)
		}
		if kind != "no-input" {
			current := retainDeployment(t, s)
			deployKey, err := deployment.Key(*current)
			if err != nil {
				t.Fatal(err)
			}
			doc := stored[deployment.Snapshot](t, s, deployKey)
			doc.Workflow.ProviderConcurrency = 2
			doc.ImageRepository += "-" + kind
			if kind == "wrong-deployment" {
				doc.Images["trusted"] = "invalid"
			}
			encoded := encode(t, doc)
			if kind == "deployment-repeated-member" {
				encoded = withMember(t, doc, "image_repository", doc.ImageRepository)
			}
			size, sum := artifacts.HashBytes(encoded)
			i.Deployment = &manifests.FixedObjectIdentity{SizeBytes: size, SHA256: sum}
			put(t, s, "deployments/"+sum+".json", encoded)
			shape := ""
			if kind == "legacy-input" || kind == "different-repository" {
				shape = "instances"
			}
			input := historicalInputWire(i, shape)
			if kind == "automatic-unrecorded" || kind == "manifest-agrees" {
				delete(input, "automatic")
			}
			historicalPut(t, s, i.RunID, cloudstage.StoredInputPath, input)
		}
		if kind == "admission-case-variant-member" {
			// The decoder binds this to schema_version with the same value.
			put(t, s, runKey(i.RunID, "admission.json"), withMember(t, admission, "SCHEMA_VERSION", admission.Schema))
		} else {
			historicalPut(t, s, i.RunID, "admission.json", admission)
		}
	}
	r := runLoad(t, url, s, false)
	for _, kind := range []string{"accepted", "duplicate_head", "wrong-deployment", "legacy-input", "no-input", "automatic-unrecorded"} {
		run := syntheticID("admit-" + kind)
		outcome := "accepted"
		if kind == "duplicate_head" {
			outcome = kind
		}
		get(t, c, true, `SELECT repository_id=42 AND title IS NULL AND unavailable->>'title'='missing_object'
			AND sources @> jsonb_build_array(jsonb_build_object('key', $2::text))
			FROM mar_index.reviews WHERE run_id=$1`, run, runKey(run, "admission.json"))
		get(t, c, true, `SELECT admission_outcome=$2 AND ran IS NULL AND status IS NULL
			AND unavailable->>'status'='missing_object'
			FROM mar_index.executions WHERE run_id=$1 AND generation=0`, run, outcome)
	}
	for _, kind := range invalidAdmissions {
		run := syntheticID("admit-" + kind)
		// The missing run manifest is the first dependency that failed.
		get(t, c, true, `SELECT repository_id IS NULL AND unavailable->>'repository_id'='missing_object'
			FROM mar_index.reviews WHERE run_id=$1`, run)
		get(t, c, true, `SELECT admission_outcome IS NULL AND unavailable->>'admission_outcome'='invalid_record'
			FROM mar_index.executions WHERE run_id=$1`, run)
		hasIssue(t, r, runKey(run, "admission.json"), "invalid_record")
	}
	for _, kind := range []string{"manifest-repository-conflict", "manifest-head-conflict", "manifest-base-conflict"} {
		t.Run(kind, func(t *testing.T) {
			run := syntheticID("admit-" + kind)
			hasIssue(t, r, runKey(run, "admission.json"), "invalid_record")
			get(t, c, true, `SELECT repository_id=42 AND NOT sources @> jsonb_build_array(jsonb_build_object('key', $2::text))
			FROM mar_index.reviews WHERE run_id=$1`, run, runKey(run, "admission.json"))
			get(t, c, true, `SELECT admission_outcome IS NULL AND unavailable->>'admission_outcome'='invalid_record'
			FROM mar_index.executions WHERE run_id=$1`, run)
		})
	}
	t.Run("manifest-agrees", func(t *testing.T) {
		run := syntheticID("admit-manifest-agrees")
		get(t, c, true, `SELECT repository_id=42 AND sources @> jsonb_build_array(jsonb_build_object('key', $2::text))
			AND NOT sources @> jsonb_build_array(jsonb_build_object('key', $3::text))
			FROM mar_index.reviews WHERE run_id=$1`, run, runKey(run, "admission.json"), runKey(run, cloudstage.StoredInputPath))
	})
	get(t, c, int64(14), `SELECT count(*) FROM mar_index.executions WHERE deployment_sha256 IS NOT NULL`)
	for _, kind := range []string{"wrong-deployment", "deployment-repeated-member"} {
		get(t, c, "invalid_record", `SELECT unavailable->>'deployment_sha256'
			FROM mar_index.executions WHERE run_id=$1`, syntheticID("admit-"+kind))
	}
}

func historicalAttemptFacts(version, run string) wire {
	return wire{"schema_version": version, "run_id": run, "model": "invented-observed-model", "reasoning": "high",
		"outcome": "success", "classification": "success", "started_at": origin.Format(time.RFC3339),
		"completed_at": origin.Add(time.Second).Format(time.RFC3339), "elapsed_ms": 1000}
}

func historicalProvider(t *testing.T, s fixtureStore, i hosted.ExecutionInput, root manifests.ObjectIdentity, version int, capture bool) (wire, manifests.ObjectIdentity) {
	t.Helper()
	p := i.Providers[0]
	m := historicalAttemptFacts(fmt.Sprintf("provider-attempt-manifest.v%d", version), i.RunID)
	m["provider"], m["provider_attempt_id"] = p.Provider, p.ProviderAttemptID
	m["input"] = manifests.InputIdentity{RunManifestPath: root.Path, RunManifestSizeBytes: root.SizeBytes, RunManifestSHA256: root.SHA256}
	native := put(t, s, runKey(i.RunID, manifests.ProviderOutputPath(p.Provider, p.ProviderAttemptID)), []byte("Finding here. Context here."))
	native.Path = manifests.ProviderOutputPath(p.Provider, p.ProviderAttemptID)
	m["native_output"] = wire{"path": "native-output", "size_bytes": native.SizeBytes, "sha256": native.SHA256}
	m["native_exit_code"], m["checkout_integrity"] = 0, "clean"
	if capture {
		capturePath := strings.TrimSuffix(manifests.ProviderAttemptPath(p.Provider, p.ProviderAttemptID), "manifest.json") + "evidence/native/index.json"
		e := historicalPut(t, s, i.RunID, capturePath, wire{"version": "execution-evidence.v1", "provider": p.Provider, "operation": "review",
			"complete": true, "native_version": "1.2.3", "chunks": []wire{}})
		m["execution_evidence"] = reviewer.EvidenceReference{Path: e.Path, SizeBytes: e.SizeBytes, SHA256: e.SHA256, Complete: true}
	}
	return m, native
}

func historicalVersioned(t *testing.T, s fixtureStore, run, folder, name, version string) manifests.VersionedObject {
	t.Helper()
	r := put(t, s, runKey(run, folder+"/"+name), []byte("synthetic "+name))
	return manifests.VersionedObject{Path: name, SizeBytes: r.SizeBytes, SHA256: r.SHA256, Version: version}
}

func historicalObject(t *testing.T, s fixtureStore, run, folder, name string, body []byte) manifests.RetainedObject {
	t.Helper()
	r := put(t, s, runKey(run, folder+"/"+name), body)
	return manifests.RetainedObject{Path: name, SizeBytes: r.SizeBytes, SHA256: r.SHA256}
}

func historicalWorkflow(t *testing.T, s fixtureStore, i hosted.ExecutionInput, root, provider, normalized, consolidated manifests.ObjectIdentity) {
	t.Helper()
	w := workflow{machine: "ReviewMachine", run: i.RunID}
	first := w.event(types.HistoryEventTypeExecutionStarted, 0).Id
	prev := w.iteration(first, 0)
	digest := func(refs ...manifests.ObjectIdentity) string {
		d, err := cloudstage.CompletionResultDigest(refs)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	sum := sha256.Sum256([]byte(i.RunID))
	taskNumber := int(binary.BigEndian.Uint32(sum[:4]))
	add := func(name, mode, hash string) {
		taskNumber++
		task := taskARN(taskNumber)
		_, prev = w.task(name, prev, task, hash, mode, "")
		fullStop(t, s, task, w.arn())
	}
	add("CodexReview1", "review", digest(root, provider))
	if normalized.Path != "" {
		add("Extract", "extract", digest(root, provider, normalized))
	}
	if consolidated.Path != "" {
		add("Normalize", "normalize", digest(root, provider, consolidated))
	}
	w.end(t, s, i, types.ExecutionStatusSucceeded, prev)
}

func historicalAggregate(t *testing.T, s fixtureStore, i hosted.ExecutionInput, root, diff, pin, native manifests.ObjectIdentity, version int) wire {
	t.Helper()
	norm := historicalAttemptFacts(fmt.Sprintf("normalization-attempt-manifest.v%d", version), i.RunID)
	folder := "normalization/" + i.ConsolidationAttemptID
	modelInput := historicalObject(t, s, i.RunID, folder, "model-input", []byte("synthetic composed input"))
	norm["input"] = wire{"run_manifest": root, "diff": diff, "model_input": modelInput, "providers": []wire{
		{"provider": "codex", "provider_attempt_id": historicalProviderID, "attempt_manifest": pin, "native_output": native},
	}}
	norm["normalization_attempt_id"], norm["model_input"] = i.ConsolidationAttemptID, modelInput
	norm["raw_model_output_sha256"] = strings.Repeat("f", 64)
	norm["instruction"] = historicalVersioned(t, s, i.RunID, folder, "instruction", fmt.Sprintf("normalization-instruction.v%d", version))
	norm["output_schema"] = historicalVersioned(t, s, i.RunID, folder, "output-schema", "normalized-review.v3")
	norm["normalized_output"] = historicalObject(t, s, i.RunID, folder, "normalized-output", []byte("synthetic"))
	norm["call_log"] = historicalObject(t, s, i.RunID, folder, "call-log", []byte("synthetic"))
	if version == 5 {
		// Re-encoding let a stored draft exceed the raw model-output limit.
		norm["draft_output"] = historicalObject(t, s, i.RunID, folder, "draft-output", []byte(strings.Repeat("x", 1<<20+1)))
	}
	return norm
}

func TestHistoricalProviderAndAggregateNormalization(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	for _, version := range []int{5, 6} {
		i := historicalInput(fmt.Sprintf("aggregate-v%d", version))
		m, diff := historicalRun(t, s, i, 1, "", false)
		root := historicalPut(t, s, i.RunID, "run-manifest.json", m)
		historicalPut(t, s, i.RunID, cloudstage.StoredInputPath, historicalInputWire(i, ""))
		p, native := historicalProvider(t, s, i, root, version-4, version == 6)
		pin := historicalPut(t, s, i.RunID, manifests.ProviderAttemptPath("codex", historicalProviderID), p)
		norm := historicalAggregate(t, s, i, root, diff, pin, native, version)
		folder := "normalization/" + i.ConsolidationAttemptID
		n := historicalPut(t, s, i.RunID, folder+"/manifest.json", norm)
		historicalWorkflow(t, s, i, root, pin, manifests.ObjectIdentity{}, n)
	}
	runLoad(t, url, s, false)
	get(t, c, int64(2), `SELECT count(*) FROM mar_index.steps WHERE kind='review' AND outcome='success'
		AND agent='codex' AND requested_model='invented-observed-model' AND native_exit_code=0
		AND review_intensity IS NULL AND unavailable->>'review_intensity'='not_recorded_in_layout'`)
	get(t, c, true, `SELECT capture_complete IS NULL AND unavailable->>'capture_complete'='not_recorded_in_layout'
		FROM mar_index.steps WHERE run_id=$1 AND kind='review'`, syntheticID("aggregate-v5"))
	get(t, c, true, `SELECT capture_complete AND native_version='1.2.3'
		FROM mar_index.steps WHERE run_id=$1 AND kind='review'`, syntheticID("aggregate-v6"))
	get(t, c, int64(2), `SELECT count(*) FROM mar_index.steps WHERE kind='consolidate' AND outcome='success' AND reasoning='high'
		AND agent IS NULL AND unavailable->>'agent'='not_recorded_in_layout'
		AND sources @> jsonb_build_array(jsonb_build_object('key','runs/' || run_id || '/normalization/' || $1 || '/model-input'))`, historicalNormID)
	get(t, c, true, `SELECT sources @> jsonb_build_array(jsonb_build_object('key','runs/' || run_id || '/normalization/' || $2 || '/draft-output'))
		FROM mar_index.steps WHERE run_id=$1 AND kind='consolidate'`, syntheticID("aggregate-v5"), historicalNormID)
	get(t, c, int64(4), `SELECT count(*) FROM mar_index.timing WHERE kind='manifest' AND elapsed_ms=1000`)
	get(t, c, int64(0), `SELECT count(*) FROM mar_index.findings`)
	get(t, c, int64(0), `SELECT count(*) FROM mar_index.warnings`)
}

func historicalExtraction(t *testing.T, s fixtureStore, i hosted.ExecutionInput, root, provider, native manifests.ObjectIdentity,
	instructionVersion int, defect string) (wire, string) {
	t.Helper()
	p := i.Providers[0]
	rel := manifests.NormalizationAttemptPath(p.ReviewerKey(), i.ConsolidationAttemptID)
	folder := strings.TrimSuffix(rel, "/manifest.json")
	m := historicalAttemptFacts(manifests.NormalizationAttemptSchema, i.RunID)
	m["provider"], m["provider_attempt_id"] = p.Provider, p.ProviderAttemptID
	m["normalization_attempt_id"] = i.ConsolidationAttemptID
	m["input"] = wire{"run_manifest": root, "provider_attempt": provider, "source": native}
	if defect == "uninstructed" || defect == "uninstructed-agent" {
		m["outcome"], m["classification"] = "failed", "native_failed"
		if defect == "uninstructed-agent" {
			m["agent"] = ""
		}
		return m, rel
	}
	m["instruction"] = historicalVersioned(t, s, i.RunID, folder, "instruction", fmt.Sprintf("source-extraction.v%d", instructionVersion))
	m["call_log"] = historicalObject(t, s, i.RunID, folder, "call-log", []byte("synthetic"))
	schemaVersion := "source-extraction.v5"
	finding := wire{"id": "entry-1", "kind": "finding", "start_index": 0, "end_index": len("Finding here."),
		"path": "example.go", "line": 12, "side": "RIGHT", "quote": "Finding here."}
	if instructionVersion <= 6 {
		schemaVersion = "source-extraction.v4"
		finding["comment"] = "Old comment with <code>unlinked literal</code>."
	} else {
		finding["comment"] = "Check `Finding`."
		finding["code_sources"] = []wire{{"start_index": 0, "end_index": len("Finding")}}
	}
	context := wire{"id": "entry-2", "kind": "context", "start_index": len("Finding here. "),
		"end_index": len("Finding here. Context here."), "reason": "Remaining background."}
	switch defect {
	case "later-member":
		finding["code_sources"] = nil
	case "unlinked-code":
		delete(finding, "code_sources")
	case "range":
		context["start_index"] = 1
	case "selection-case-variant-member":
		// The decoder binds both to the selection's quote.
		finding["QUOTE"] = finding["quote"]
	}
	doc := wire{"version": schemaVersion, "source_sha256": native.SHA256, "next_id": 3, "complete": true,
		"selections": []wire{finding, context}}
	output := encode(t, doc)
	if defect == "document-case-variant-member" {
		// The decoder binds this to version with the same value.
		output = withMember(t, doc, "VERSION", schemaVersion)
	}
	m["extraction_output"] = historicalObject(t, s, i.RunID, folder, "extraction-output", output)
	capturePath := folder + "/evidence/index.json"
	if instructionVersion >= 8 {
		captureProvider := "claude"
		if defect == "capture-empty-provider" {
			captureProvider = ""
		}
		e := historicalPut(t, s, i.RunID, capturePath, wire{"version": "execution-evidence.v1", "provider": captureProvider,
			"operation": "extract", "complete": true, "native_version": "2.3.4", "chunks": []wire{}})
		ref := reviewer.EvidenceReference{Path: e.Path, SizeBytes: e.SizeBytes, SHA256: e.SHA256, Complete: true}
		switch defect {
		case "capture-hash":
			ref.SHA256 = strings.Repeat("f", 64)
		case "capture-completeness-conflict":
			// The index says complete; the manifest's pin says otherwise.
			ref.Complete, ref.Gap = false, "capture_incomplete"
		}
		m["execution_evidence"] = ref
		if instructionVersion == 9 && defect != "missing-agent" {
			m["agent"] = "claude"
		}
	} else {
		m["execution_evidence"] = reviewer.EvidenceReference{Path: capturePath, Gap: "capture_incomplete"}
	}
	switch defect {
	case "no-model", "unsafe-failure":
		m["outcome"], m["classification"] = "failed", "native_failed"
		delete(m, "extraction_output")
		if defect == "no-model" {
			delete(m, "model")
			delete(m, "reasoning")
			delete(m, "input")
		} else {
			m["failure"] = strings.Repeat("x", 2049)
		}
	}
	return m, rel
}

func TestHistoricalExtractionAndGrouping(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	cases := []struct {
		name, defect               string
		instruction, consolidation int
	}{
		{"instruction5", "", 5, 4},
		{"instruction6", "", 6, 4},
		{"instruction7", "", 7, 5},
		{"instruction8", "", 8, 5},
		{"instruction8recordedagent", "", 8, 7},
		{"instruction9", "", 9, 8},
		{"v4latermember", "later-member", 6, 4},
		{"v5unlinkedcode", "unlinked-code", 7, 5},
		{"overlap", "range", 5, 4},
		{"modernwithoutagent", "missing-agent", 9, 8},
		{"v4withlateragent", "later-agent", 5, 4},
		{"bad-capture-hash", "capture-hash", 8, 5},
		{"grouping-v4-with-agent", "grouping-agent", 8, 4},
		{"uninstructed-selection", "uninstructed", 8, 5},
		{"uninstructed-with-agent", "uninstructed-agent", 8, 5},
		{"capture-empty-provider", "capture-empty-provider", 8, 5},
		{"capture-completeness-conflict", "capture-completeness-conflict", 8, 5},
		{"grouping-v7-without-agent", "grouping-v7-no-agent", 8, 7},
		{"instructed-without-model", "no-model", 8, 5},
		{"extraction-unsafe-failure", "unsafe-failure", 8, 5},
		{"grouping-instruction-missing", "grouping-instruction-missing", 6, 4},
		{"grouping-instruction-altered", "grouping-instruction-altered", 6, 4},
		{"extraction-case-variant-member", "case-variant-member", 8, 5},
		{"document-case-variant-member", "document-case-variant-member", 6, 4},
		{"selection-case-variant-member", "selection-case-variant-member", 6, 4},
	}
	for _, tc := range cases {
		i := historicalInput(tc.name)
		m, diff := historicalRun(t, s, i, 2, "instances", true)
		root := historicalPut(t, s, i.RunID, "run-manifest.json", m)
		historicalPut(t, s, i.RunID, cloudstage.StoredInputPath, historicalInputWire(i, "instances"))
		p, native := historicalProvider(t, s, i, root, 3, false)
		provider := historicalPut(t, s, i.RunID, manifests.ProviderAttemptPath("codex", historicalProviderID), p)
		x, rel := historicalExtraction(t, s, i, root, provider, native, tc.instruction, tc.defect)
		if tc.consolidation == 7 || tc.defect == "later-agent" {
			x["agent"] = "claude"
		}
		var normalized manifests.ObjectIdentity
		if tc.defect == "case-variant-member" {
			// The decoder binds this to schema_version with the same value.
			normalized = put(t, s, runKey(i.RunID, rel), withMember(t, x, "SCHEMA_VERSION", x["schema_version"]))
			normalized.Path = rel
		} else {
			normalized = historicalPut(t, s, i.RunID, rel, x)
		}
		norm := historicalAttemptFacts(manifests.ConsolidationAttemptSchema, i.RunID)
		folder := "normalization/" + i.ConsolidationAttemptID
		norm["normalization_attempt_id"] = i.ConsolidationAttemptID
		work := wire{"provider": "codex", "provider_attempt_id": historicalProviderID, "attempt_manifest": provider, "native_output": native}
		norm["input"] = wire{"run_manifest": root, "diff": diff, "providers": []wire{work}}
		if tc.defect == "uninstructed" || tc.defect == "uninstructed-agent" {
			norm["outcome"], norm["classification"] = "failed", "native_failed"
			if tc.defect == "uninstructed-agent" {
				norm["agent"] = ""
			}
		} else {
			work["extraction"] = normalized
			norm["instruction"] = historicalVersioned(t, s, i.RunID, folder, "instruction", fmt.Sprintf("duplicate-selection.v%d", tc.consolidation))
			norm["output_schema"] = historicalVersioned(t, s, i.RunID, folder, "output-schema", "normalized-review.v3")
			norm["call_log"] = historicalObject(t, s, i.RunID, folder, "call-log", []byte("synthetic"))
			norm["normalized_output"] = historicalObject(t, s, i.RunID, folder, "normalized-output", []byte("synthetic"))
			if tc.consolidation >= 7 && tc.defect != "grouping-v7-no-agent" || tc.defect == "grouping-agent" {
				norm["agent"] = "codex"
			}
			warnings := wire{"schema_version": "fidelity-warnings.v1", "run_id": i.RunID, "normalization_attempt_id": i.ConsolidationAttemptID,
				"warnings": []wire{{"finding_id": "codex-entry-1", "provider": "codex", "provider_attempt_id": historicalProviderID,
					"extraction": normalized, "group_representative": "codex-entry-1", "selected": true, "reason": "Synthetic reason."}}}
			norm["warnings"] = historicalObject(t, s, i.RunID, folder, "warnings", encode(t, warnings))
		}
		n := historicalPut(t, s, i.RunID, folder+"/manifest.json", norm)
		historicalWorkflow(t, s, i, root, provider, normalized, n)
		switch tc.defect {
		case "grouping-instruction-missing":
			if err := os.Remove(s.path(runKey(i.RunID, folder+"/instruction"))); err != nil {
				t.Fatal(err)
			}
		case "grouping-instruction-altered":
			if err := os.WriteFile(s.path(runKey(i.RunID, folder+"/instruction")), []byte("altered"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	report := runLoad(t, url, s, false)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			run := syntheticID(tc.name)
			normalized := manifests.NormalizationAttemptPath("codex", historicalNormID)
			norm := manifests.ConsolidationAttemptPath(historicalNormID)
			switch tc.defect {
			case "grouping-agent", "grouping-v7-no-agent":
				hasIssue(t, report, runKey(run, norm), "invalid_record")
				get(t, c, int64(0), `SELECT count(*) FROM mar_index.warnings WHERE run_id=$1`, run)
				return
			case "no-model", "unsafe-failure", "case-variant-member":
				hasIssue(t, report, runKey(run, normalized), "invalid_record")
				return
			case "capture-completeness-conflict":
				capture := strings.TrimSuffix(normalized, "manifest.json") + "evidence/index.json"
				hasIssue(t, report, runKey(run, capture), "invalid_record")
				get(t, c, true, `SELECT agent IS NULL AND unavailable->>'agent'='invalid_record'
					AND capture_complete IS NULL AND unavailable->>'capture_complete'='invalid_record'
					FROM mar_index.steps WHERE run_id=$1 AND kind='normalize'`, run)
				return
			case "capture-empty-provider":
				capture := strings.TrimSuffix(normalized, "manifest.json") + "evidence/index.json"
				hasIssue(t, report, runKey(run, capture), "invalid_record")
				get(t, c, true, `SELECT agent IS NULL AND unavailable->>'agent'='invalid_record'
					FROM mar_index.steps WHERE run_id=$1 AND kind='normalize'`, run)
				return
			case "uninstructed-agent":
				hasIssue(t, report, runKey(run, normalized), "invalid_record")
				hasIssue(t, report, runKey(run, norm), "invalid_record")
				return
			case "grouping-instruction-missing", "grouping-instruction-altered":
				reason := map[string]string{"grouping-instruction-missing": "missing_object", "grouping-instruction-altered": "hash_mismatch"}[tc.defect]
				hasIssue(t, report, runKey(run, "normalization/"+historicalNormID+"/instruction"), reason)
				get(t, c, int64(1), `SELECT count(*) FROM mar_index.findings WHERE run_id=$1 AND selection_id='entry-1'`, run)
				get(t, c, int64(0), `SELECT count(*) FROM mar_index.warnings WHERE run_id=$1`, run)
				return
			case "uninstructed":
				get(t, c, int64(2), `SELECT count(*) FROM mar_index.steps WHERE run_id=$1 AND kind IN ('normalize','consolidate')
					AND outcome='failed' AND classification='native_failed' AND requested_model='invented-observed-model'
					AND agent IS NULL AND unavailable->>'agent'='not_recorded_in_layout'`, run)
				return
			}
			if tc.defect != "" && tc.defect != "capture-hash" {
				key := strings.TrimSuffix(normalized, "manifest.json") + "extraction-output"
				if tc.defect == "missing-agent" || tc.defect == "later-agent" {
					key = normalized
				}
				hasIssue(t, report, runKey(run, key), "invalid_record")
				get(t, c, int64(0), `SELECT count(*) FROM mar_index.findings WHERE run_id=$1`, run)
				get(t, c, int64(0), `SELECT count(*) FROM mar_index.warnings WHERE run_id=$1`, run)
				return
			}
			get(t, c, true, `SELECT outcome='success' AND requested_model='invented-observed-model'
				FROM mar_index.steps WHERE run_id=$1 AND kind='normalize'`, run)
			if tc.defect == "capture-hash" {
				capture := strings.TrimSuffix(normalized, "manifest.json") + "evidence/index.json"
				hasIssue(t, report, runKey(run, capture), "hash_mismatch")
				get(t, c, true, `SELECT agent IS NULL AND unavailable->>'agent'='hash_mismatch'
					FROM mar_index.steps WHERE run_id=$1 AND kind='normalize'`, run)
			} else if tc.instruction < 8 {
				// The unpinned capture this layout names is absent.
				get(t, c, true, `SELECT agent IS NULL AND unavailable->>'agent'='missing_object'
					FROM mar_index.steps WHERE run_id=$1 AND kind='normalize'`, run)
			} else {
				get(t, c, true, `SELECT agent='claude' AND capture_complete AND native_version='2.3.4'
					FROM mar_index.steps WHERE run_id=$1 AND kind='normalize'`, run)
			}
			get(t, c, true, `SELECT kind='finding' AND start_byte=0 AND end_byte=13 AND path='example.go' AND line=12 AND side='RIGHT'
				FROM mar_index.findings WHERE run_id=$1 AND selection_id='entry-1'`, run)
			get(t, c, true, `SELECT kind='context' AND start_byte=14 AND end_byte=27 AND path IS NULL AND line IS NULL
				AND unavailable->>'line'='not_recorded_in_layout' AND unavailable->>'side'='not_recorded_in_layout'
				FROM mar_index.findings WHERE run_id=$1 AND selection_id='entry-2'`, run)
			get(t, c, true, `SELECT warning_ordinal=0 AND finding_id='codex-entry-1' AND group_representative='codex-entry-1' AND selected
				FROM mar_index.warnings WHERE run_id=$1`, run)
			if tc.consolidation < 7 {
				get(t, c, true, `SELECT outcome='success' AND agent IS NULL AND unavailable->>'agent'='not_recorded_in_layout'
					FROM mar_index.steps WHERE run_id=$1 AND kind='consolidate'`, run)
				get(t, c, true, `SELECT sources @> jsonb_build_array(jsonb_build_object('key', $2::text)) FROM mar_index.warnings WHERE run_id=$1`,
					run, runKey(run, "normalization/"+historicalNormID+"/instruction"))
			}
		})
	}
}

func TestHistoricalReadersRejectUnidentifiedOrDamagedShapes(t *testing.T) {
	url, c := database(t)
	s := fixtureStore{t.TempDir()}
	providerPath := manifests.ProviderAttemptPath("codex", historicalProviderID)
	aggregatePath := manifests.ConsolidationAttemptPath(historicalNormID)
	cases := []struct {
		name, path, reason string
	}{
		{"current-settings", "run-manifest.json", "invalid_record"},
		{"later-manifest-member", "run-manifest.json", "invalid_record"},
		{"bad-clock", "run-manifest.json", "invalid_record"},
		{"later-attempt-member", providerPath, "invalid_record"},
		{"bad-run-pin", providerPath, "hash_mismatch"},
		{"legacy-input-with-lifecycle-epoch", cloudstage.StoredInputPath, "invalid_record"},
		{"bad-resume-attempt-id", cloudstage.RecoveryInputPath(1), "invalid_record"},
		{"aggregate-later-member", aggregatePath, "invalid_record"},
		{"aggregate-model-input-mismatch", aggregatePath, "hash_mismatch"},
		{"v1-missing-context", "run-manifest.json", "invalid_record"},
		{"v2-missing-synthesis", "run-manifest.json", "invalid_record"},
		{"v1-conflicting-schema-key", "run-manifest.json", "invalid_record"},
		{"v1-admission-other-run", "run-manifest.json", "invalid_record"},
		{"v1-admission-other-head", "run-manifest.json", "invalid_record"},
		{"v1-admission-bad-ordinal", "run-manifest.json", "invalid_record"},
		{"legacy-input-case-variant-member", cloudstage.StoredInputPath, "invalid_record"},
		{"v2-admission-other-run", "run-manifest.json", "invalid_record"},
		{"provider-unsafe-failure", providerPath, "invalid_record"},
		{"provider-case-variant-member", providerPath, "invalid_record"},
		{"aggregate-case-variant-input", aggregatePath, "invalid_record"},
		{"aggregate-repeated-input", aggregatePath, "invalid_record"},
		{"aggregate-unsafe-failure", aggregatePath, "invalid_record"},
		{"aggregate-draft-output-mismatch", aggregatePath, "hash_mismatch"},
	}
	for _, tc := range cases {
		i := historicalInput(tc.name)
		m, diff := historicalRun(t, s, i, 1, "instances", true)
		shape := ""
		switch tc.name {
		case "current-settings":
			m["schema_version"] = "run-manifest.v2"
			delete(m, "selected_providers")
			delete(m["settings"].(wire)["settings"].(wire), "synthesis")
		case "later-manifest-member":
			m["review_range"] = nil
		case "bad-clock":
			m["prepared_at"] = "bad date"
		case "v1-missing-context":
			m["artifacts"] = m["artifacts"].([]manifests.ObjectIdentity)[:2]
		case "v2-missing-synthesis":
			m["schema_version"] = "run-manifest.v2"
			delete(m, "selected_providers")
			snapshot := historicalSettings("stage-settings")
			delete(snapshot["settings"].(wire), "synthesis")
			delete(snapshot["settings"].(wire), "combination")
			m["settings"] = snapshot
		case "v2-admission-other-run":
			m["schema_version"] = "run-manifest.v2"
			delete(m, "selected_providers")
			m["admission"] = wire{"run_id": syntheticID("a-different-run"), "ordinal": 1, "automatic": false, "followups": 0,
				"head": strings.Repeat("b", 40), "base": strings.Repeat("a", 40)}
			m["review_range"] = wire{"scope": "full", "base_commit": strings.Repeat("a", 40), "reason": "Synthetic range."}
		case "v1-admission-other-run":
			m["admission"] = wire{"run_id": syntheticID("a-different-run"), "ordinal": 1, "automatic": false, "followups": 0,
				"head": strings.Repeat("b", 40), "base": strings.Repeat("a", 40), "coverage": wire{}}
		case "v1-admission-other-head":
			m["admission"] = wire{"run_id": i.RunID, "ordinal": 1, "automatic": false, "followups": 0,
				"head": strings.Repeat("c", 40), "base": m["base_commit"], "coverage": wire{}}
		case "v1-admission-bad-ordinal":
			m["admission"] = wire{"run_id": i.RunID, "ordinal": 0, "automatic": false, "followups": 0,
				"head": m["head_commit"], "base": m["base_commit"], "coverage": wire{}}
		case "legacy-input-with-lifecycle-epoch", "legacy-input-case-variant-member":
			shape = "instances"
		case "bad-resume-attempt-id":
			shape = "instances"
			i.Deployment = retainDeployment(t, s)
		}
		var root manifests.ObjectIdentity
		if tc.name == "v1-conflicting-schema-key" {
			root = put(t, s, runKey(i.RunID, "run-manifest.json"), withMember(t, m, "SCHEMA_VERSION", "run-manifest.v2"))
			root.Path = "run-manifest.json"
		} else {
			root = historicalPut(t, s, i.RunID, "run-manifest.json", m)
		}
		input := historicalInputWire(i, shape)
		switch tc.name {
		case "legacy-input-with-lifecycle-epoch":
			input["lifecycle_epoch"] = 1
		case "legacy-input-case-variant-member":
			// The decoder binds this to the field that older inputs never wrote.
			input["LIFECYCLE_EPOCH"] = 1
		}
		inputPin := historicalPut(t, s, i.RunID, cloudstage.StoredInputPath, input)
		switch tc.name {
		case "bad-resume-attempt-id":
			i = historicalResume(i, inputPin)
			i.Providers[0].ProviderAttemptID = syntheticID("not-the-derived-provider-attempt")
			historicalPut(t, s, i.RunID, i.StoredInputPath, historicalInputWire(i, shape))
		case "later-attempt-member", "bad-run-pin", "provider-unsafe-failure", "provider-case-variant-member":
			version := 1
			if tc.name == "provider-unsafe-failure" {
				version = 2
			}
			p, _ := historicalProvider(t, s, i, root, version, false)
			if tc.name == "later-attempt-member" {
				p["reviewer_id"] = nil
			} else if tc.name == "provider-unsafe-failure" {
				p["failure"] = strings.Repeat("x", 2049)
			} else {
				p["input"] = manifests.InputIdentity{RunManifestPath: root.Path, RunManifestSizeBytes: root.SizeBytes, RunManifestSHA256: strings.Repeat("f", 64)}
			}
			if tc.name == "provider-case-variant-member" {
				// The decoder binds this to schema_version with the same value.
				put(t, s, runKey(i.RunID, providerPath), withMember(t, p, "SCHEMA_VERSION", p["schema_version"]))
			} else {
				historicalPut(t, s, i.RunID, providerPath, p)
			}
		case "aggregate-later-member", "aggregate-model-input-mismatch", "aggregate-case-variant-input",
			"aggregate-repeated-input", "aggregate-unsafe-failure", "aggregate-draft-output-mismatch":
			p, native := historicalProvider(t, s, i, root, 1, false)
			pin := historicalPut(t, s, i.RunID, providerPath, p)
			version := 5
			if tc.name == "aggregate-case-variant-input" || tc.name == "aggregate-repeated-input" || tc.name == "aggregate-unsafe-failure" {
				version = 6
			}
			n := historicalAggregate(t, s, i, root, diff, pin, native, version)
			switch tc.name {
			case "aggregate-later-member":
				n["agent"] = "codex"
			case "aggregate-model-input-mismatch":
				consumed := n["model_input"].(manifests.RetainedObject)
				consumed.SHA256 = strings.Repeat("f", 64)
				n["input"].(wire)["model_input"] = consumed
			case "aggregate-unsafe-failure":
				n["failure"] = strings.Repeat("x", 2049)
			case "aggregate-draft-output-mismatch":
				draft := runKey(i.RunID, "normalization/"+historicalNormID+"/draft-output")
				if err := os.WriteFile(s.path(draft), []byte("replaced draft"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.name == "aggregate-case-variant-input" {
				// The decoder binds the later INPUT member, whose provider
				// carries a member this layout never wrote.
				variant := wire{}
				for k, v := range n["input"].(wire) {
					variant[k] = v
				}
				variant["providers"] = []wire{{"provider": "codex", "provider_attempt_id": historicalProviderID,
					"attempt_manifest": pin, "native_output": native, "extraction": nil}}
				put(t, s, runKey(i.RunID, aggregatePath), withMember(t, n, "INPUT", variant))
			} else if tc.name == "aggregate-repeated-input" {
				put(t, s, runKey(i.RunID, aggregatePath), withMember(t, n, "input", n["input"]))
			} else {
				historicalPut(t, s, i.RunID, aggregatePath, n)
			}
		}
	}
	report := runLoad(t, url, s, false)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			run := syntheticID(tc.name)
			hasIssue(t, report, runKey(run, tc.path), tc.reason)
			if tc.path == "run-manifest.json" {
				get(t, c, true, `SELECT prepared_at IS NULL AND unavailable->>'prepared_at'='invalid_record'
					FROM mar_index.reviews WHERE run_id=$1`, run)
			}
		})
	}
}
