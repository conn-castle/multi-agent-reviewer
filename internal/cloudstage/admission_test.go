package cloudstage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/aws/smithy-go"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
)

type admissionStore struct {
	memStore
	conflict error
}

func (s *admissionStore) PutImmutable(ctx context.Context, bucket, key string, body io.Reader, size int64, sum, kind string) error {
	if _, ok := s.objects[key]; ok {
		if s.conflict != nil {
			return s.conflict
		}
		return artifacts.ErrAlreadyExists
	}
	return s.memStore.PutImmutable(ctx, bucket, key, body, size, sum, kind)
}

type admissionProgress struct {
	reviewprogress.Store
	request reviewprogress.Request
	saved   reviewprogress.Admission
	err     error
	calls   int
}

func (p *admissionProgress) Admit(_ context.Context, r reviewprogress.Request) (reviewprogress.Admission, error) {
	p.calls++
	p.request = r
	if p.saved.RunID == "" {
		p.saved = reviewprogress.Admission{RunID: r.RunID, Head: r.Head, Base: r.Base, Automatic: r.Automatic, Ordinal: 1}
	}
	return p.saved, p.err
}
func admissionRequest() PrepareRequest {
	return PrepareRequest{RunID: "abcdefghijklmnop", Repository: "acme/widget", PullNumber: 3, Bucket: "mar-dev-bucket", NormalizationAttemptID: "aggregatenorm000", Providers: []ProviderWork{{Provider: "codex", ProviderAttemptID: "codexattempt0001"}}}
}

func TestAdmissionHandoffReusesSavedDecision(t *testing.T) {
	ctx := context.Background()
	store := &admissionStore{conflict: artifacts.ErrConditionalConflict}
	progress := &admissionProgress{}
	head := strings.Repeat("a", 40)
	host := Host{Store: store, Progress: progress, Mint: func(context.Context, string, string, bool) (string, error) { return "synthetic", nil }, ResolveIdentity: func(context.Context, string, string, int) (prepare.PullIdentity, error) {
		return prepare.PullIdentity{RepositoryID: 42, Head: head, Base: strings.Repeat("b", 40)}, nil
	}}
	req := admissionRequest()
	req.Automatic = true
	raw, _ := json.Marshal(req)
	first, err := Admit(ctx, raw, host)
	if err != nil || first.Decision != "accepted" {
		t.Fatal(first, err)
	}
	encoded, err := json.Marshal(first)
	if err != nil || strings.Contains(string(encoded), `"path"`) {
		t.Fatal("fixed-name admission reference repeats a path", err)
	}
	head = strings.Repeat("c", 40)
	retry, err := Admit(ctx, raw, host)
	if err != nil || retry != first {
		t.Fatalf("retry changed original handoff: %+v %v", retry, err)
	}
	req.Admission = &first.Handoff
	handoff, err := loadAdmission(ctx, store, req)
	if err != nil || handoff.Admission.Head != strings.Repeat("a", 40) {
		t.Fatal(handoff, err)
	}
	if progress.request.Limit != 2 || !progress.request.Automatic {
		t.Fatal(progress.request)
	}
	// A conditional conflict is only reusable when the retained bytes match.
	key := artifacts.RunPrefix(req.RunID) + "/admission.json"
	original := store.objects[key]
	store.objects[key] = []byte("conflicting-writer")
	if _, err := Admit(ctx, raw, host); err == nil {
		t.Fatal("conditional conflict accepted different handoff bytes")
	}
	store.objects[key] = original
	for _, mutate := range []func(*PrepareRequest){func(r *PrepareRequest) { r.PullNumber++ }, func(r *PrepareRequest) { r.Automatic = false }, func(r *PrepareRequest) { r.Repository = "acme/other" }, func(r *PrepareRequest) { r.Admission = nil }} {
		changed := req
		mutate(&changed)
		if _, err := loadAdmission(ctx, store, changed); err == nil {
			t.Fatal("accepted a missing or mismatched handoff")
		}
	}
	store.objects[artifacts.RunPrefix(req.RunID)+"/admission.json"] = []byte("tampered")
	if _, err := loadAdmission(ctx, store, req); err == nil {
		t.Fatal("accepted corrupt handoff")
	}
}

func TestAdmissionSkipsAreDurableAndCannotPrepare(t *testing.T) {
	for _, tc := range []struct {
		reason string
		err    error
	}{{"duplicate_head", reviewprogress.ErrDuplicate}, {"review_limit_reached", reviewprogress.ErrLimit}} {
		t.Run(tc.reason, func(t *testing.T) {
			req := admissionRequest()
			req.Automatic = true
			raw, _ := json.Marshal(req)
			p := &admissionProgress{err: tc.err, saved: reviewprogress.Admission{Rejection: tc.reason, RunID: req.RunID, Automatic: true, Head: strings.Repeat("a", 40), Base: strings.Repeat("b", 40)}}
			s := &admissionStore{conflict: artifacts.ErrConditionalConflict}
			h := Host{Store: s, Progress: p, Mint: func(context.Context, string, string, bool) (string, error) { return "synthetic", nil }, ResolveIdentity: func(context.Context, string, string, int) (prepare.PullIdentity, error) {
				return prepare.PullIdentity{RepositoryID: 42, Head: p.saved.Head, Base: p.saved.Base}, nil
			}}
			for i := 0; i < 2; i++ {
				result, err := Admit(context.Background(), raw, h)
				if err != nil || result.Decision != tc.reason {
					t.Fatal(result, err)
				}
				req.Admission = &result.Handoff
				if _, err := loadAdmission(context.Background(), s, req); err == nil || !strings.Contains(err.Error(), "admission handoff does not match preparation") {
					t.Fatalf("rejected admission must fail validation: %v", err)
				}
			}
			if !strings.Contains(string(s.objects[artifacts.RunPrefix(req.RunID)+"/preparation.json"]), "true") {
				t.Fatal("reporter policy artifact missing")
			}
		})
	}
}

func TestAdmissionFailureLogsSafeDiagnosis(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	req := admissionRequest()
	raw, _ := json.Marshal(req)
	want := &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "SENSITIVE_RAW_SDK_MESSAGE"}
	_, err := Admit(context.Background(), raw, Host{Store: &admissionStore{}, Mint: func(context.Context, string, string, bool) (string, error) { return "", want }})
	if !errors.Is(err, want) {
		t.Fatal(err)
	}
	if strings.Contains(logs.String(), want.Message) || !strings.Contains(logs.String(), `"error_code":"AccessDeniedException"`) || !strings.Contains(logs.String(), `"operation":"mint_github_token"`) || !strings.Contains(logs.String(), `"decision":"failed"`) {
		t.Fatalf("unsafe or unactionable admission log: %s", logs.String())
	}
}

func TestAdmissionFailureDoesNotInventHandoff(t *testing.T) {
	want := errors.New("GitHub unavailable")
	req := admissionRequest()
	raw, _ := json.Marshal(req)
	s := &admissionStore{}
	_, err := Admit(context.Background(), raw, Host{Store: s, Mint: func(context.Context, string, string, bool) (string, error) { return "", want }})
	if !errors.Is(err, want) || len(s.objects) != 0 {
		t.Fatal(err, s.objects)
	}
}
