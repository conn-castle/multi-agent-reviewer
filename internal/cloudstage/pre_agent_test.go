package cloudstage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	ddbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
)

type preAgentStore struct {
	*memStore
}

func (s *preAgentStore) PutObject(_ context.Context, _ string, key string, body []byte, _ string) error {
	s.objects[key] = append([]byte(nil), body...)
	return nil
}

func setupPreAgentRun(t *testing.T, diffBody []byte, author *prepare.PullAuthor) (*preAgentStore, []byte, string) {
	t.Helper()
	store := &preAgentStore{memStore: &memStore{objects: map[string][]byte{}}}
	raw := storeAdmission(t, store.objects, nil)
	req, err := DecodeExecutionInput(raw)
	if err != nil {
		t.Fatal(err)
	}
	admKey, err := artifacts.RunKey(req.RunID, AdmissionPath)
	if err != nil {
		t.Fatal(err)
	}
	handoff, err := DecodeAdmissionRecord(store.objects[admKey], req.RunID)
	if err != nil {
		t.Fatal(err)
	}
	handoff.RepositoryID = 42
	handoff.Author = author
	handoffRaw, err := json.Marshal(handoff)
	if err != nil {
		t.Fatal(err)
	}
	store.objects[admKey] = handoffRaw
	hSz, hSum := artifacts.HashBytes(handoffRaw)
	req.Admission.SizeBytes = hSz
	req.Admission.SHA256 = hSum
	raw, err = json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}

	uploadPreAgentSnapshot(t, store, req, handoff, diffBody)
	return store, raw, req.RunID
}

func uploadPreAgentSnapshot(t *testing.T, store artifacts.Store, req PrepareRequest, handoff AdmissionHandoff, diffBody []byte) {
	t.Helper()
	owner, name, err := prepare.ParseRepository(req.Repository)
	if err != nil {
		t.Fatal(err)
	}
	manifest := prepare.Manifest{
		SchemaVersion:     manifests.RunManifestSchema,
		RunID:             req.RunID,
		Repository:        prepare.RepositoryIdentity{Owner: owner, Name: name, ID: handoff.RepositoryID},
		PullRequest:       req.PullNumber,
		BaseCommit:        handoff.Admission.Base,
		HeadCommit:        handoff.Admission.Head,
		MergeBaseCommit:   handoff.Admission.Base,
		PreparedAt:        "2026-11-28T00:00:00Z",
		SelectedReviewers: SelectedReviewers(req.Providers),
		Admission:         &handoff.Admission,
		ReviewRange:       &prepare.ReviewRange{Scope: "full", BaseCommit: handoff.Admission.Base, Reason: "first review"},
		Settings:          req.Settings,
	}
	workDir := t.TempDir()
	for rel, body := range map[string][]byte{
		"checkout.tar.gz": []byte("pinned checkout"),
		"diff.patch":      diffBody,
	} {
		if err := os.WriteFile(filepath.Join(workDir, rel), body, 0o600); err != nil {
			t.Fatal(err)
		}
		sz, sum := artifacts.HashBytes(body)
		manifest.Artifacts = append(manifest.Artifacts, prepare.Artifact{Path: rel, SizeBytes: sz, SHA256: sum})
	}
	manifestBytes, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	mSz, mSum := artifacts.HashBytes(manifestBytes)
	res := prepare.Result{Manifest: manifest, ManifestBytes: manifestBytes, ManifestSize: mSz, ManifestSHA256: mSum}
	if err := stage.UploadRun(context.Background(), store, req.Bucket, res, workDir); err != nil {
		t.Fatal(err)
	}
}

func TestAdmitPreAgentEmptyDiffSkipsLicensing(t *testing.T) {
	store, raw, runID := setupPreAgentRun(t, []byte("   \n\t\n"), &prepare.PullAuthor{ID: 101, Login: "alice", Type: "User"})
	called := false
	out, err := AdmitPreAgent(context.Background(), raw, Host{
		Store: store,
		EvaluateLicense: func(context.Context, LicenseCheckRequest) (LicenseCheckResult, error) {
			called = true
			return LicenseCheckResult{}, errors.New("should not be called")
		},
	})
	if err != nil || out.Decision != "no_changes" || called {
		t.Fatalf("out=%+v err=%v called=%v", out, err, called)
	}
	if _, ok := store.objects["runs/"+runID+"/"+LicenseStatusPath]; ok {
		t.Fatal("empty diff unexpectedly wrote license-status.json")
	}
	if _, ok := store.objects["runs/"+runID+"/"+LicenseBlockPath(0)]; ok {
		t.Fatal("empty diff unexpectedly wrote license-block/0.json")
	}
}

func TestAdmitPreAgentPaymentRecoveryWarningAndClear(t *testing.T) {
	store, raw, runID := setupPreAgentRun(t, []byte("diff --git a/a b/a\n+x\n"), &prepare.PullAuthor{ID: 101, Login: "alice", Type: "User"})
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	var evalReq LicenseCheckRequest
	out, err := AdmitPreAgent(context.Background(), raw, Host{
		Store: store,
		Now:   func() time.Time { return now },
		EvaluateLicense: func(_ context.Context, r LicenseCheckRequest) (LicenseCheckResult, error) {
			evalReq = r
			return LicenseCheckResult{
				Allowed:        true,
				Status:         "payment_recovery",
				PaymentWarning: true,
				RecoveryEndsAt: "2026-12-05T00:00:00Z",
			}, nil
		},
	})
	if err != nil || out.Decision != "allowed" {
		t.Fatalf("out=%+v err=%v", out, err)
	}
	if !evalReq.AllowTrialStart || evalReq.AuthorID != 101 || evalReq.AuthorLogin != "alice" || evalReq.AuthorType != "User" {
		t.Fatalf("unexpected evalReq=%+v", evalReq)
	}
	statusKey := "runs/" + runID + "/" + LicenseStatusPath
	st, err := DecodeLicenseStatus(store.objects[statusKey], runID)
	if err != nil || st.Status != "payment_recovery" || st.RecoveryEndsAt != "2026-12-05T00:00:00Z" || st.Generation != 0 {
		t.Fatalf("status=%+v err=%v", st, err)
	}

	// Subsequent recovery generation with paid status clears payment_recovery warning.
	req, err := DecodeExecutionInput(raw)
	if err != nil {
		t.Fatal(err)
	}
	req.Recovery = &RecoveryReference{Generation: 1}
	gen1Raw, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	out, err = AdmitPreAgent(context.Background(), gen1Raw, Host{
		Store: store,
		Now:   func() time.Time { return now.Add(time.Minute) },
		EvaluateLicense: func(context.Context, LicenseCheckRequest) (LicenseCheckResult, error) {
			return LicenseCheckResult{Allowed: true, Status: "paid"}, nil
		},
	})
	if err != nil || out.Decision != "allowed" {
		t.Fatalf("gen1 out=%+v err=%v", out, err)
	}
	st, err = DecodeLicenseStatus(store.objects[statusKey], runID)
	if err != nil || st.Status != "paid" || st.RecoveryEndsAt != "" || st.Generation != 1 {
		t.Fatalf("cleared status=%+v err=%v", st, err)
	}
}

func TestAdmitPreAgentBlockedWritesSafeArtifactAndIsRetryIdempotent(t *testing.T) {
	store, raw, runID := setupPreAgentRun(t, []byte("diff --git a/a b/a\n+x\n"), &prepare.PullAuthor{ID: 101, Login: "alice", Type: "User"})
	host := Host{
		Store: store,
		Now:   func() time.Time { return time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC) },
		EvaluateLicense: func(context.Context, LicenseCheckRequest) (LicenseCheckResult, error) {
			return LicenseCheckResult{
				Allowed:     false,
				Reason:      "trial_expired",
				ErrorCode:   "trial_expired",
				Use:         "commercial",
				Status:      "trial_expired",
				TrialEndsAt: "2026-11-01T00:00:00Z",
			}, nil
		},
	}
	for attempt := range 2 {
		out, err := AdmitPreAgent(context.Background(), raw, host)
		if err != nil || out.Decision != "license_blocked" {
			t.Fatalf("attempt=%d out=%+v err=%v", attempt, out, err)
		}
	}
	blockKey := "runs/" + runID + "/" + LicenseBlockPath(0)
	blockRaw := store.objects[blockKey]
	block, err := DecodeLicenseBlock(blockRaw, runID, 0)
	if err != nil || block.Reason != "trial_expired" || block.AuthorID != 101 || block.AuthorLogin != "alice" || block.Use != "commercial" || block.TrialEndsAt != "2026-11-01T00:00:00Z" {
		t.Fatalf("block=%+v err=%v", block, err)
	}
	for _, secret := range []string{"installation_key", "license_key", "licensed_github_ids"} {
		if strings.Contains(string(blockRaw), secret) {
			t.Fatalf("license block leaked field %q: %s", secret, blockRaw)
		}
	}
}

func TestAdmitPreAgentLegacyRecoveryAuthorFallbackAndFailClosed(t *testing.T) {
	store, raw, runID := setupPreAgentRun(t, []byte("diff --git a/a b/a\n+x\n"), nil)
	req, err := DecodeExecutionInput(raw)
	if err != nil {
		t.Fatal(err)
	}
	req.Recovery = &RecoveryReference{Generation: 1}
	gen1Raw, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}

	var gotAuthor int64
	out, err := AdmitPreAgent(context.Background(), gen1Raw, Host{
		Store: store,
		Mint:  func(context.Context, string, string, bool) (string, error) { return "tok", nil },
		ResolveIdentity: func(context.Context, string, string, int) (prepare.PullIdentity, error) {
			return prepare.PullIdentity{
				RepositoryID: 42,
				Author:       &prepare.PullAuthor{ID: 777, Login: "bob", Type: "User"},
			}, nil
		},
		EvaluateLicense: func(_ context.Context, r LicenseCheckRequest) (LicenseCheckResult, error) {
			gotAuthor = r.AuthorID
			return LicenseCheckResult{Allowed: true, Status: "paid"}, nil
		},
	})
	if err != nil || out.Decision != "allowed" || gotAuthor != 777 {
		t.Fatalf("fallback out=%+v err=%v gotAuthor=%d", out, err, gotAuthor)
	}

	// Nil/invalid author fails closed to license_blocked without calling EvaluateLicense.
	req.Recovery = &RecoveryReference{Generation: 2}
	gen2Raw, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	evalCalled := false
	out, err = AdmitPreAgent(context.Background(), gen2Raw, Host{
		Store: store,
		Mint:  func(context.Context, string, string, bool) (string, error) { return "tok", nil },
		ResolveIdentity: func(context.Context, string, string, int) (prepare.PullIdentity, error) {
			return prepare.PullIdentity{RepositoryID: 42, Author: nil}, nil
		},
		EvaluateLicense: func(context.Context, LicenseCheckRequest) (LicenseCheckResult, error) {
			evalCalled = true
			return LicenseCheckResult{Allowed: true}, nil
		},
	})
	if err != nil || out.Decision != "license_blocked" || evalCalled {
		t.Fatalf("fail-closed out=%+v err=%v evalCalled=%v", out, err, evalCalled)
	}
	block, err := DecodeLicenseBlock(store.objects["runs/"+runID+"/"+LicenseBlockPath(2)], runID, 2)
	if err != nil || block.Reason != "author_unavailable" {
		t.Fatalf("block=%+v err=%v", block, err)
	}

	// Legacy automatic recovery snapshots have no Manifest.Admission and no
	// reviewprogress run record; pre-agent skips allowance bookkeeping.
	legacyStore := &preAgentStore{memStore: &memStore{objects: map[string][]byte{}}}
	legacyRaw := storeAdmission(t, legacyStore.objects, nil)
	legacyReq, err := DecodeExecutionInput(legacyRaw)
	if err != nil {
		t.Fatal(err)
	}
	legacyAdmKey, _ := artifacts.RunKey(legacyReq.RunID, AdmissionPath)
	legacyHandoff, err := DecodeAdmissionRecord(legacyStore.objects[legacyAdmKey], legacyReq.RunID)
	if err != nil {
		t.Fatal(err)
	}
	legacyHandoff.RepositoryID = 42
	delete(legacyStore.objects, legacyAdmKey)
	legacyReq.Automatic = true
	legacyReq.Admission = nil
	legacyReq.Recovery = &RecoveryReference{Generation: 1}
	uploadLegacySnapshot := func(diff []byte) {
		owner, name, _ := prepare.ParseRepository(legacyReq.Repository)
		m := prepare.Manifest{
			SchemaVersion:     manifests.RunManifestSchema,
			RunID:             legacyReq.RunID,
			Repository:        prepare.RepositoryIdentity{Owner: owner, Name: name, ID: 42},
			PullRequest:       legacyReq.PullNumber,
			BaseCommit:        legacyHandoff.Admission.Base,
			HeadCommit:        legacyHandoff.Admission.Head,
			MergeBaseCommit:   legacyHandoff.Admission.Base,
			PreparedAt:        "2026-11-28T00:00:00Z",
			SelectedReviewers: SelectedReviewers(legacyReq.Providers),
		}
		dir := t.TempDir()
		for rel, body := range map[string][]byte{"checkout.tar.gz": []byte("pinned checkout"), "diff.patch": diff} {
			if err := os.WriteFile(filepath.Join(dir, rel), body, 0o600); err != nil {
				t.Fatal(err)
			}
			sz, sum := artifacts.HashBytes(body)
			m.Artifacts = append(m.Artifacts, prepare.Artifact{Path: rel, SizeBytes: sz, SHA256: sum})
		}
		mBytes, _ := json.Marshal(m)
		mSz, mSum := artifacts.HashBytes(mBytes)
		if err := stage.UploadRun(context.Background(), legacyStore, legacyReq.Bucket, prepare.Result{Manifest: m, ManifestBytes: mBytes, ManifestSize: mSz, ManifestSHA256: mSum}, dir); err != nil {
			t.Fatal(err)
		}
	}
	uploadLegacySnapshot([]byte("diff --git a/a b/a\n+x\n"))
	legacyGen1Raw, _ := json.Marshal(legacyReq)
	emptyDB := &memProgressDynamo{items: map[string]map[string]ddbtypes.AttributeValue{}}
	out, err = AdmitPreAgent(context.Background(), legacyGen1Raw, Host{
		Store:    legacyStore,
		Progress: reviewprogress.DynamoStore{API: emptyDB, Table: "mar-progress", LifecycleTable: "mar-lifecycle"},
		Mint:     func(context.Context, string, string, bool) (string, error) { return "tok", nil },
		ResolveIdentity: func(context.Context, string, string, int) (prepare.PullIdentity, error) {
			return prepare.PullIdentity{RepositoryID: 42, Author: &prepare.PullAuthor{ID: 777, Login: "bob", Type: "User"}}, nil
		},
		EvaluateLicense: func(context.Context, LicenseCheckRequest) (LicenseCheckResult, error) {
			return LicenseCheckResult{Allowed: true, Status: "paid"}, nil
		},
	})
	if err != nil || out.Decision != "allowed" {
		t.Fatalf("legacy automatic recovery out=%+v err=%v", out, err)
	}
}

// Store the actual progress writes across pushes while checking the DynamoDB
// Put conditions used by reviewprogress transactions.
type memProgressDynamo struct {
	items    map[string]map[string]ddbtypes.AttributeValue
	writeErr error
}

func (m *memProgressDynamo) GetItem(_ context.Context, in *dynamodb.GetItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	sk := in.Key["sk"].(*ddbtypes.AttributeValueMemberS).Value
	if sk == maintenance.Control {
		return &dynamodb.GetItemOutput{Item: map[string]ddbtypes.AttributeValue{
			"admission_open":  &ddbtypes.AttributeValueMemberBOOL{Value: true},
			"admission_epoch": maintenance.N(0),
		}}, nil
	}
	return &dynamodb.GetItemOutput{Item: m.items[sk]}, nil
}

func (m *memProgressDynamo) TransactWriteItems(_ context.Context, in *dynamodb.TransactWriteItemsInput, _ ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	if m.writeErr != nil {
		return nil, m.writeErr
	}
	for _, it := range in.TransactItems {
		if it.Put == nil {
			continue
		}
		sk := it.Put.Item["sk"].(*ddbtypes.AttributeValueMemberS).Value
		if !memPutConditionMet(aws.ToString(it.Put.ConditionExpression), m.items[sk], it.Put.ExpressionAttributeValues) {
			return nil, &ddbtypes.TransactionCanceledException{CancellationReasons: []ddbtypes.CancellationReason{{Code: aws.String("ConditionalCheckFailed")}}}
		}
	}
	for _, it := range in.TransactItems {
		if it.Put != nil {
			item := it.Put.Item
			m.items[item["sk"].(*ddbtypes.AttributeValueMemberS).Value] = item
		}
	}
	return &dynamodb.TransactWriteItemsOutput{}, nil
}

func memPutConditionMet(expr string, existing, vals map[string]ddbtypes.AttributeValue) bool {
	switch expr {
	case "":
		return true
	case "attribute_not_exists(pk)":
		return existing == nil
	case "#r = :r":
		got, ok := existing["revision"].(*ddbtypes.AttributeValueMemberN)
		want, wok := vals[":r"].(*ddbtypes.AttributeValueMemberN)
		return existing != nil && ok && wok && got.Value == want.Value
	case "#data = :data AND attribute_not_exists(#rel)", "#data = :data AND #rel = :prev":
		gotData, ok := existing["data"].(*ddbtypes.AttributeValueMemberS)
		wantData, wok := vals[":data"].(*ddbtypes.AttributeValueMemberS)
		if existing == nil || !ok || !wok || gotData.Value != wantData.Value {
			return false
		}
		rel, hasRel := existing["allowance_released"]
		if expr == "#data = :data AND attribute_not_exists(#rel)" {
			return !hasRel
		}
		gotRel, ok := rel.(*ddbtypes.AttributeValueMemberBOOL)
		wantRel, wok := vals[":prev"].(*ddbtypes.AttributeValueMemberBOOL)
		return hasRel && ok && wok && gotRel.Value == wantRel.Value
	default:
		return false
	}
}

func TestAdmitAndPreAgentLicenseBoundary(t *testing.T) {
	ctx := context.Background()
	store := &preAgentStore{memStore: &memStore{objects: map[string][]byte{}}}
	db := &memProgressDynamo{items: map[string]map[string]ddbtypes.AttributeValue{}}
	progress := reviewprogress.DynamoStore{API: db, Table: "mar-progress", LifecycleTable: "mar-lifecycle"}
	host := admissionHost(store, progress)
	doc := reviewsettings.Empty()
	doc.Defaults.AutomaticFollowups = new(int)
	settings, err := doc.Resolve(42)
	if err != nil {
		t.Fatal(err)
	}
	identity := prepare.PullIdentity{RepositoryID: 42, Base: strings.Repeat("0", 40)}
	host.ResolveIdentity = func(context.Context, string, string, int) (prepare.PullIdentity, error) {
		return identity, nil
	}
	host.CompareChanges = func(context.Context, string, string, string, string) (bool, error) { return false, nil }
	license := LicenseCheckResult{Reason: "trial_expired"}
	host.EvaluateLicense = func(context.Context, LicenseCheckRequest) (LicenseCheckResult, error) {
		return license, nil
	}

	push := func(n int, head, diff, want string) (PrepareRequest, reviewprogress.Admission) {
		t.Helper()
		req := admissionRequest()
		req.RunID, req.Automatic, req.Settings = fmt.Sprintf("run%013d", n), true, &settings
		identity.Head = strings.Repeat(head, 40)
		raw, _ := json.Marshal(req)
		res, err := Admit(ctx, raw, host)
		if err != nil || res.Decision != want {
			t.Fatalf("push %d: admit=%s err=%v, want %s", n, res.Decision, err, want)
		}
		if want != "accepted" {
			return req, reviewprogress.Admission{}
		}
		req.Admission = &res.Handoff
		handoff, err := loadAdmission(ctx, store, req)
		if err != nil {
			t.Fatal(err)
		}
		uploadPreAgentSnapshot(t, store, req, handoff, []byte(diff))
		return req, handoff.Admission
	}
	preAgent := func(req PrepareRequest, want string) {
		t.Helper()
		raw, _ := json.Marshal(req)
		out, err := AdmitPreAgent(ctx, raw, host)
		if db.writeErr != nil {
			var af *AdmissionFailure
			if !errors.As(err, &af) || af.Reason != want || !errors.Is(err, reviewprogress.ErrStorage) {
				t.Fatalf("%s: err=%v, want %s", req.RunID, err, want)
			}
			return
		}
		if err != nil || out.Decision != want {
			t.Fatalf("%s: pre-agent=%s err=%v, want %s", req.RunID, out.Decision, err, want)
		}
	}

	const diff = "diff --git a/a b/a\n+x\n"
	author := &prepare.PullAuthor{ID: 101, Login: "alice", Type: "User"}
	identity.Author = author
	first, paused := push(1, "a", diff, "accepted")
	db.writeErr = errors.New("storage unavailable")
	preAgent(first, "release_allowance_failed")
	if _, ok := store.objects["runs/"+first.RunID+"/"+LicenseBlockPath(0)]; ok {
		t.Fatal("published a license block before returning the allowance")
	}
	db.writeErr = nil
	preAgent(first, "license_blocked")
	// A late competing gen-0 allow retry cannot reclaim a slot already released on gen 0.
	license = LicenseCheckResult{Allowed: true, Status: "payment_recovery", PaymentWarning: true}
	rawFirst, _ := json.Marshal(first)
	if _, err := AdmitPreAgent(ctx, rawFirst, host); !errors.Is(err, reviewprogress.ErrAllowanceReleased) {
		t.Fatalf("late gen-0 allow after release err=%v, want ErrAllowanceReleased", err)
	}
	if _, ok := store.objects["runs/"+first.RunID+"/"+LicenseStatusPath]; ok {
		t.Fatal("late gen-0 allow wrote license-status.json after lock failure")
	}
	license = LicenseCheckResult{Reason: "trial_expired"}
	second, _ := push(2, "b", diff, "accepted")
	preAgent(second, "license_blocked")
	push(3, "b", diff, "duplicate_head")

	license = LicenseCheckResult{Allowed: true, Status: "paid"}
	empty, _ := push(4, "c", " \n", "accepted")
	preAgent(empty, "no_changes")
	identity.Author = nil
	unknown, _ := push(5, "d", diff, "accepted")
	preAgent(unknown, "license_blocked")
	identity.Author = author
	latest, reviewed := push(6, "e", diff, "accepted")
	preAgent(latest, "allowed")
	// A late competing gen-0 denial cannot release a slot after a winning retry returned allowed.
	license = LicenseCheckResult{Reason: "trial_expired"}
	rawLatest, _ := json.Marshal(latest)
	if _, err := AdmitPreAgent(ctx, rawLatest, host); !errors.Is(err, reviewprogress.ErrAllowanceLocked) {
		t.Fatalf("late gen-0 denial after allow err=%v, want ErrAllowanceLocked", err)
	}
	if _, ok := store.objects["runs/"+latest.RunID+"/"+LicenseBlockPath(0)]; ok {
		t.Fatal("late gen-0 denial wrote license-block/0.json after allowed lock")
	}
	if err := progress.Complete(ctx, 42, latest.PullNumber, reviewed); err != nil {
		t.Fatal(err)
	}

	// A later licensing pause on a started run cannot free its slot.
	license = LicenseCheckResult{Reason: "trial_expired"}
	latest.Recovery = &RecoveryReference{Generation: 1}
	preAgent(latest, "license_blocked")
	push(7, "f", diff, "review_limit_reached")

	// Resume the older pause despite the cap, keeping the newer checkpoint.
	// A failed reclaim must abort before writing license-status.json.
	first.Recovery = &RecoveryReference{Generation: 1}
	license = LicenseCheckResult{Allowed: true, Status: "payment_recovery", PaymentWarning: true}
	db.writeErr = errors.New("storage unavailable")
	preAgent(first, "reclaim_allowance_failed")
	if _, ok := store.objects["runs/"+first.RunID+"/"+LicenseStatusPath]; ok {
		t.Fatal("wrote license-status.json before reclaim succeeded")
	}
	db.writeErr = nil
	preAgent(first, "allowed")
	if err := progress.Complete(ctx, 42, first.PullNumber, paused); err != nil {
		t.Fatal(err)
	}
	check, err := progress.Admit(ctx, reviewprogress.Request{RepositoryID: 42, PullNumber: first.PullNumber, RunID: "run0000000000008", Head: identity.Head, Base: identity.Base})
	if err != nil || check.Checkpoint == nil || check.Checkpoint.Head != reviewed.Head || check.Followups != 1 {
		t.Fatalf("post-resume progress=%+v err=%v", check, err)
	}
}
