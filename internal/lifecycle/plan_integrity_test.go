package lifecycle

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	st "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/conn-castle/multi-agent-reviewer/internal/install"
)

// Model the build role's raw write authority, including matching body metadata.
func rawPlanOverwrite(t *testing.T, cache Cache, key string, raw []byte) {
	t.Helper()
	sum := sha256.Sum256(raw)
	_, err := cache.API.PutObject(context.Background(), &s3.PutObjectInput{Bucket: aws.String(cache.Bucket), ExpectedBucketOwner: aws.String(cache.Account), Key: aws.String(key), Body: bytes.NewReader(raw), Metadata: map[string]string{"sha256": hex.EncodeToString(sum[:])}, ServerSideEncryption: st.ServerSideEncryptionAwsKms, SSEKMSKeyId: aws.String(cache.KeyARN)})
	if err != nil {
		t.Fatal(err)
	}
}

func checkPlanAuthority(t *testing.T, catalog Catalog, target Candidate, binding Binding) {
	ctx := context.Background()
	api, observed := resumeCloudAPI(t, target.Bundle)
	assets, err := install.InspectIdentity(ctx, api, "assets")
	if err != nil {
		t.Fatal(err)
	}
	app, err := install.InspectIdentity(ctx, api, "app")
	if err != nil {
		t.Fatal(err)
	}
	o := &Operation{ID: strings.Repeat("e", 64), Attempt: 1, Source: binding, Target: target.Pinned(), Native: map[string]string{}}
	o.Source.Region = "us-east-1"
	cache := catalog.Cache
	if _, err := cache.Write(ctx, sourceKey(o), SourceInventory{Assets: assets, App: app}); err != nil {
		t.Fatal(err)
	}
	native := &AWS{CFN: api, Catalog: catalog, Cache: cache}
	if done, err := native.Plan(ctx, o); err != nil || done {
		t.Fatalf("produce plan: %v %v", done, err)
	}
	raw, err := cache.Read(ctx, o.Native["plan-prepared"], 2<<20)
	if err != nil {
		t.Fatal(err)
	}
	var prepared install.GuardedPlan
	if err := json.Unmarshal(raw, &prepared); err != nil {
		t.Fatal(err)
	}
	other, err := install.PrepareGuarded(ctx, api, target.Bundle, strings.Repeat("d", 64), assets, app, prepared.AssetsTemplate, prepared.AppTemplate)
	if err != nil {
		t.Fatal(err)
	}
	rawPlanOverwrite(t, cache, o.Native["plan-prepared"], mustJSON(other))
	before, calls := string(mustJSON(o)), observed.calls.Load()
	if done, err := native.Plan(ctx, o); done || err == nil || !strings.Contains(err.Error(), "retry-plan") {
		t.Fatalf("self-consistent substituted plan accepted: done=%v err=%v", done, err)
	}
	if observed.calls.Load() != calls || string(mustJSON(o)) != before {
		t.Fatal("substituted plan reached CFN or changed controller state")
	}
	if o.Native["plan-prepared-hash"] != prepared.Hash || prepared.Hash == "" {
		t.Fatal("producer did not anchor its prepared plan")
	}
	rawPlanOverwrite(t, cache, o.Native["plan-prepared"], raw)
	delete(o.Native, "plan-prepared-hash")
	if _, err := native.Plan(ctx, o); err == nil || !strings.Contains(err.Error(), "retry-plan") {
		t.Fatalf("missing anchor: %v", err)
	}
	if observed.calls.Load() != calls {
		t.Fatal("missing anchor reached CFN")
	}
	o.Native["plan-prepared-hash"] = prepared.Hash
	if done, err := native.Plan(ctx, o); err != nil || !done {
		t.Fatalf("original plan: %v %v", done, err)
	}
	checkPinnedTemplates(t, cache, observed.urls, target.Bundle)
}

func checkPinnedTemplates(t *testing.T, cache Cache, urls []string, bundle install.Bundle) {
	t.Helper()
	for i, location := range urls[:2] {
		u, err := url.Parse(location)
		if err != nil {
			t.Fatal(err)
		}
		version := u.Query().Get("versionId")
		if version == "" || version == "null" {
			t.Fatalf("unversioned CFN template: %s", location)
		}
		key := strings.TrimPrefix(u.Path, "/")
		rawPlanOverwrite(t, cache, key, []byte("replacement current template"))
		out, err := cache.API.GetObject(context.Background(), &s3.GetObjectInput{Bucket: aws.String(cache.Bucket), Key: aws.String(key), VersionId: aws.String(version)})
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(out.Body)
		out.Body.Close()
		want := bundle.AssetsTemplate
		if i == 1 {
			want = bundle.ApplicationTemplate
		}
		if err != nil || !bytes.Equal(body, want) {
			t.Fatal("version-pinned CFN URL did not retain verified bundle bytes after raw overwrite")
		}
	}
}

func TestResumePreparedAuthority(t *testing.T) {
	ctx := context.Background()
	target := fixtureCandidate()
	api, observed := resumeCloudAPI(t, target.Bundle)
	cache := memoryRecovery()
	ref, err := cache.PutBytes(ctx, "release", target.ReleaseBytes)
	if err != nil {
		t.Fatal(err)
	}
	target.Release = ref
	assets, err := install.InspectIdentity(ctx, api, "assets")
	if err != nil {
		t.Fatal(err)
	}
	app, err := install.InspectIdentity(ctx, api, "app")
	if err != nil {
		t.Fatal(err)
	}
	old, err := install.PrepareGuarded(ctx, api, target.Bundle, strings.Repeat("a", 64), assets, app, "https://legacy.test/assets", "https://legacy.test/app", "trusted-role")
	if err != nil {
		t.Fatal(err)
	}
	if ready, err := install.InspectGuarded(ctx, api, &old); err != nil || !ready {
		t.Fatal(err)
	}
	o := &Operation{ID: strings.Repeat("e", 64), Attempt: 2, ApplyStarted: true, PlanHash: old.Hash, Target: target.Pinned(), Source: Binding{Region: "us-east-1"}, Native: map[string]string{"image-index": strconv.Itoa(len(install.Targets)), "plan-inspected": "old", "resume-replan": "true", "resume-plan-attempt": "1", "resume-plan-hash": "prior-attempt"}}
	if _, err := cache.Write(ctx, "old", old); err != nil {
		t.Fatal(err)
	}
	native := &AWS{CFN: api, Cache: cache, Catalog: Catalog{Cache: cache}}
	changed := old
	changed.Role = "substituted-role"
	rawPlanOverwrite(t, cache, "old", mustJSON(changed))
	callsBefore := observed.calls.Load()
	if _, err := native.Apply(ctx, o); err == nil || !strings.Contains(err.Error(), "fingerprint mismatch") {
		t.Fatalf("accepted body changed under original hash: %v", err)
	}
	if observed.calls.Load() != callsBefore || o.Native["resume-plan-attempt"] != "1" {
		t.Fatal("altered accepted body reached CFN or advanced resume")
	}
	rawPlanOverwrite(t, cache, "old", mustJSON(old))
	observed.urls = nil
	if done, err := native.Apply(ctx, o); err != nil || done {
		t.Fatalf("produce resume: %v %v", done, err)
	}
	key := "operations/" + o.ID + "/resume-plan-2-prepared.json"
	raw, err := cache.Read(ctx, key, 2<<20)
	if err != nil {
		t.Fatal(err)
	}
	var prepared install.GuardedPlan
	if err := json.Unmarshal(raw, &prepared); err != nil {
		t.Fatal(err)
	}
	for index, mode := range []string{"ambiguous", "put-empty", "put-null", "put-nil", "ambiguous-empty", "ambiguous-null", "ambiguous-mismatch"} {
		t.Run(mode, func(t *testing.T) {
			var trial Operation
			if err := json.Unmarshal(mustJSON(o), &trial); err != nil {
				t.Fatal(err)
			}
			trial.Attempt = index + 3
			fault := &templateWriteFault{RecoveryObjects: cache.API, mode: mode}
			copy := *native
			copy.Cache.API = fault
			calls := observed.calls.Load()
			done, err := copy.Apply(ctx, &trial)
			if mode == "ambiguous" {
				if done || err != nil || fault.reads != 2 {
					t.Fatalf("ambiguous exact write: %v %v reads=%d", done, err, fault.reads)
				}
				checkPinnedTemplates(t, cache, observed.urls[len(observed.urls)-2:], target.Bundle)
			} else {
				if done || err == nil || observed.calls.Load() != calls {
					t.Fatalf("invalid version/content reached CFN: %v %v", done, err)
				}
				wantReads := 0
				if strings.HasPrefix(mode, "ambiguous") {
					wantReads = 1
				}
				if fault.reads != wantReads {
					t.Fatalf("template confirmation GETs=%d want=%d", fault.reads, wantReads)
				}
			}
		})
	}
	if prepared.Role != old.Role {
		t.Fatal("resume discarded accepted role")
	}
	other, err := install.PrepareGuarded(ctx, api, target.Bundle, strings.Repeat("d", 64), assets, app, prepared.AssetsTemplate, prepared.AppTemplate)
	if err != nil {
		t.Fatal(err)
	}
	rawPlanOverwrite(t, cache, key, mustJSON(other))
	before, calls := string(mustJSON(o)), observed.calls.Load()
	if done, err := native.Apply(ctx, o); done || err == nil || !strings.Contains(err.Error(), "resume") {
		t.Fatalf("self-consistent resume substitution accepted: %v %v", done, err)
	}
	if observed.calls.Load() != calls || string(mustJSON(o)) != before {
		t.Fatal("substitution reached CFN or advanced resume")
	}
	if o.Native["resume-plan-hash"] != prepared.Hash || prepared.Hash == "" || o.Native["resume-plan-attempt"] != "2" {
		t.Fatal("resume producer failed to anchor new attempt")
	}
	rawPlanOverwrite(t, cache, key, raw)
	delete(o.Native, "resume-plan-hash")
	if _, err := native.Apply(ctx, o); err == nil || !strings.Contains(err.Error(), "resume") {
		t.Fatalf("missing resume anchor: %v", err)
	}
	if observed.calls.Load() != calls {
		t.Fatal("missing resume anchor reached CFN")
	}
	o.Native["resume-plan-hash"] = prepared.Hash
	if done, err := native.Apply(ctx, o); err != nil || done || o.Native["resume-replan"] != "" {
		t.Fatalf("valid resume: %v %v", done, err)
	}
	checkPinnedTemplates(t, cache, observed.urls, target.Bundle)
}

// Inject only S3 response loss/version failures; ordinary storage and integrity
// checks still run through the existing cache and its per-object version history.
type templateWriteFault struct {
	RecoveryObjects
	mode  string
	reads int
}

func (f *templateWriteFault) PutObject(ctx context.Context, in *s3.PutObjectInput, opts ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	if !strings.Contains(aws.ToString(in.Key), "/templates/") {
		return f.RecoveryObjects.PutObject(ctx, in, opts...)
	}
	if f.mode == "ambiguous-mismatch" {
		in.Body = strings.NewReader("different body with valid metadata")
		sum := sha256.Sum256([]byte("different body with valid metadata"))
		in.Metadata = map[string]string{"sha256": hex.EncodeToString(sum[:])}
	}
	out, err := f.RecoveryObjects.PutObject(ctx, in, opts...)
	if err != nil {
		return out, err
	}
	if strings.HasPrefix(f.mode, "ambiguous") {
		return nil, errors.New("lost PUT response")
	}
	switch f.mode {
	case "put-empty":
		out.VersionId = aws.String("")
	case "put-null":
		out.VersionId = aws.String("null")
	case "put-nil":
		out.VersionId = nil
	}
	return out, nil
}

func (f *templateWriteFault) GetObject(ctx context.Context, in *s3.GetObjectInput, opts ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	out, err := f.RecoveryObjects.GetObject(ctx, in, opts...)
	if strings.Contains(aws.ToString(in.Key), "/templates/") {
		f.reads++
		if err == nil {
			switch f.mode {
			case "ambiguous-empty":
				out.VersionId = aws.String("")
			case "ambiguous-null":
				out.VersionId = aws.String("null")
			}
		}
	}
	return out, err
}

func TestRetryPlanClearsPreparedAuthorization(t *testing.T) {
	store, _ := localStore(t)
	ctx := context.Background()
	before, err := store.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	native := &nativeExecutions{executions: map[string]*sfn.DescribeExecutionOutput{}}
	controller := Controller{Store: store, SFN: native, Machine: "arn:aws:states:us-east-1:111122223333:stateMachine:Lifecycle"}
	target := fixtureCandidate()
	if err := controller.Start(ctx, 1, Readiness(before, target), target, strings.Repeat("e", 64)); err != nil {
		t.Fatal(err)
	}
	before, err = store.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	after := before
	after.Operation.Phase = "plan_failed"
	after.Operation.Native["plan-prepared"] = "prepared"
	after.Operation.Native["plan-prepared-hash"] = "prepared-authorization"
	after.Operation.Native["plan-inspected"] = "inspected"
	after.Operation.PlanHash = "accepted"
	if err := store.Save(ctx, before, after); err != nil {
		t.Fatal(err)
	}
	native.executions[after.Operation.Execution].Status = "SUCCEEDED"
	before, err = store.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := controller.Action(ctx, 1, before.Revision, "retry-plan"); err != nil {
		t.Fatal(err)
	}
	saved, err := store.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Operation.Attempt != before.Operation.Attempt+1 || saved.Operation.Phase != "plan" || saved.Operation.Native["plan-prepared"] != "" || saved.Operation.Native["plan-prepared-hash"] != "" || saved.Operation.Native["plan-inspected"] != "" || saved.Operation.PlanHash != "" {
		t.Fatal("owner retry retained prior prepared authorization or failed to advance attempt")
	}
}
