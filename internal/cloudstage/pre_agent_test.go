package cloudstage

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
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

	owner, name, err := prepare.ParseRepository(req.Repository)
	if err != nil {
		t.Fatal(err)
	}
	manifest := prepare.Manifest{
		SchemaVersion:     manifests.RunManifestSchema,
		RunID:             req.RunID,
		Repository:        prepare.RepositoryIdentity{Owner: owner, Name: name, ID: 42},
		PullRequest:       req.PullNumber,
		BaseCommit:        handoff.Admission.Base,
		HeadCommit:        handoff.Admission.Head,
		MergeBaseCommit:   handoff.Admission.Base,
		PreparedAt:        "2026-11-28T00:00:00Z",
		SelectedReviewers: SelectedReviewers(req.Providers),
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
	return store, raw, req.RunID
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
}
