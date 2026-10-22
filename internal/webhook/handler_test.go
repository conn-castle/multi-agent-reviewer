package webhook

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/hosted"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

type fakeStarter struct {
	calls []*sfn.StartExecutionInput
	err   error
}

func (f *fakeStarter) StartExecution(_ context.Context, in *sfn.StartExecutionInput, _ ...func(*sfn.Options)) (*sfn.StartExecutionOutput, error) {
	f.calls = append(f.calls, in)
	return &sfn.StartExecutionOutput{}, f.err
}

func signedRequest(action string) events.LambdaFunctionURLRequest {
	body := `{"action":"` + action + `","number":79,"installation":{"id":123},"repository":{"id":42,"full_name":"acme/widget"},"pull_request":{"state":"open","draft":true,"head":{"sha":"stale-payload-head"}}}`
	sig := hmac.New(sha256.New, []byte("synthetic-secret"))
	sig.Write([]byte(body))
	return events.LambdaFunctionURLRequest{Body: body, Headers: map[string]string{
		"x-github-event": "pull_request", "x-github-delivery": "delivery-1", "x-hub-signature-256": "sha256=" + hex.EncodeToString(sig.Sum(nil)),
	}, RequestContext: events.LambdaFunctionURLRequestContext{HTTP: events.LambdaFunctionURLRequestContextHTTPDescription{Method: "POST"}}}
}

type settingsStore struct {
	doc reviewsettings.Document
	err error
}

func (s settingsStore) Load(context.Context) (reviewsettings.Document, error) { return s.doc, s.err }
func (s settingsStore) Save(context.Context, reviewsettings.Document, int64) error {
	return errors.New("webhook must not save settings")
}

func TestConfiguredAdmissionAndDisabledRepositories(t *testing.T) {
	for _, tc := range []string{"override", "all-disabled", "unavailable", "invalid"} {
		t.Run(tc, func(t *testing.T) {
			d := reviewsettings.Empty()
			d.Revision = 3
			d.Repositories["42"] = reviewsettings.Override{Name: "old-name/widget", Instances: customReviewerBlock(map[string]reviewsettings.Reviewer{"claude": {Enabled: false, Selection: reviewsettings.Selection{Model: "custom-claude", Reasoning: "high"}}}), NormalizationFields: &reviewsettings.AgentSelectionOverride{Agent: textPointer("codex"), Model: textPointer("custom-synthesis"), Reasoning: textPointer("medium")}}
			var storageErr error
			switch tc {
			case "all-disabled":
				delete(d.Repositories, "42")
				for _, fixtureReviewer := range d.Defaults.ReviewerInstances() {
					p, v := fixtureReviewer.Provider, fixtureReviewer.Reviewer
					v.Enabled = false
					d.Defaults.Instances[providerIndex(p)].Reviewer = v
				}
			case "unavailable":
				storageErr = errors.New("outage")
			case "invalid":
				d.Defaults.Normalization.Model = ""
			}
			starter := &fakeStarter{}
			h := testHandler(starter)
			h.Settings = settingsStore{d, storageErr}
			h.Store = &recordingStore{objects: map[string][]byte{}}
			h.Deployment = testDeployment
			out, err := h.Handle(context.Background(), signedRequest("synchronize"))
			if err != nil {
				t.Fatal(err)
			}
			if tc != "override" {
				want := 503
				if tc == "all-disabled" {
					want = 200
				}
				if out.StatusCode != want || len(starter.calls) != 0 {
					t.Fatal(out, len(starter.calls))
				}
				return
			}
			if out.StatusCode != 202 || len(starter.calls) != 1 {
				t.Fatal(out)
			}
			var input hosted.ExecutionInput
			var encoded map[string]any
			if err := json.Unmarshal([]byte(*starter.calls[0].Input), &encoded); err != nil {
				t.Fatal(err)
			}
			stored := h.Store.(*recordingStore)
			for key, body := range stored.objects {
				if strings.HasSuffix(key, "execution-input.json") {
					if err := json.Unmarshal(body, &input); err != nil {
						t.Fatal(err)
					}
				}
			}

			if len(input.Providers) != 3 || input.Settings == nil || input.Settings.RepositoryID != 42 || input.Settings.Revision != 3 || input.Settings.Settings.Normalization.Model != "custom-synthesis" {
				t.Fatal(input)
			}
			for _, p := range input.Providers {
				if p.Provider == "claude" {
					t.Fatal("disabled reviewer launched")
				}
			}
		})
	}
}
func testHandler(f *fakeStarter) Handler {
	return Handler{SFN: f, Secret: func(context.Context) ([]byte, error) { return []byte("synthetic-secret"), nil }, InstallationID: 123, Machine: "arn:review", Bucket: "mar-dev-bucket"}
}

func TestEligibleDeliveryStartsAllProvidersWithoutPayloadHead(t *testing.T) {
	for _, action := range []string{"opened", "reopened", "synchronize", "ready_for_review"} {
		t.Run(action, func(t *testing.T) {
			f := &fakeStarter{}
			h := testHandler(f)
			req := signedRequest(action)
			req.Body = base64.StdEncoding.EncodeToString([]byte(req.Body))
			req.IsBase64Encoded = true
			out, err := h.Handle(context.Background(), req)
			if err != nil || out.StatusCode != 202 || len(f.calls) != 1 {
				t.Fatalf("out=%+v err=%v calls=%d", out, err, len(f.calls))
			}
			var input hosted.ExecutionInput
			if err := json.Unmarshal([]byte(*f.calls[0].Input), &input); err != nil {
				t.Fatal(err)
			}
			if !input.Automatic || input.Repository != "acme/widget" || input.PullNumber != 79 || len(input.Providers) != 4 {
				t.Fatalf("input=%+v", input)
			}
			var raw map[string]any
			json.Unmarshal([]byte(*f.calls[0].Input), &raw)
			if _, ok := raw["head"]; ok {
				t.Fatal("webhook head was pinned before preparation")
			}
		})
	}
}

func TestInvalidAndUnneededDeliveriesDoNotStartWork(t *testing.T) {
	for _, tc := range []struct {
		name string
		code int
		edit func(*events.LambdaFunctionURLRequest, *Handler)
	}{
		{"tampered", 401, func(r *events.LambdaFunctionURLRequest, _ *Handler) { r.Body += " " }},
		{"missing-signature", 401, func(r *events.LambdaFunctionURLRequest, _ *Handler) { delete(r.Headers, "x-hub-signature-256") }},
		{"wrong-installation", 403, func(_ *events.LambdaFunctionURLRequest, h *Handler) { h.InstallationID = 321 }},
		{"unconfigured-installation", 403, func(_ *events.LambdaFunctionURLRequest, h *Handler) { h.InstallationID = 0 }},
		{"ignored-action", 200, func(r *events.LambdaFunctionURLRequest, _ *Handler) { *r = signedRequest("edited") }},
		{"closed", 200, func(r *events.LambdaFunctionURLRequest, _ *Handler) { *r = signedRequest("closed") }},
		{"check-suite", 200, func(r *events.LambdaFunctionURLRequest, _ *Handler) { r.Headers["x-github-event"] = "check_suite" }},
		{"ping", 200, func(r *events.LambdaFunctionURLRequest, _ *Handler) { r.Headers["x-github-event"] = "ping" }},
		{"missing-delivery", 400, func(r *events.LambdaFunctionURLRequest, _ *Handler) { delete(r.Headers, "x-github-delivery") }},
		{"get", 405, func(r *events.LambdaFunctionURLRequest, _ *Handler) { r.RequestContext.HTTP.Method = "GET" }},
		{"secret-unavailable", 503, func(_ *events.LambdaFunctionURLRequest, h *Handler) {
			h.Secret = func(context.Context) ([]byte, error) { return nil, errors.New("unavailable") }
		}},
		{"missing-machine", 503, func(_ *events.LambdaFunctionURLRequest, h *Handler) { h.Machine = "" }},
		{"missing-bucket", 503, func(_ *events.LambdaFunctionURLRequest, h *Handler) { h.Bucket = "" }},
		{"invalid-bucket", 503, func(_ *events.LambdaFunctionURLRequest, h *Handler) { h.Bucket = "AB" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeStarter{}
			h := testHandler(f)
			req := signedRequest("synchronize")
			tc.edit(&req, &h)
			out, err := h.Handle(context.Background(), req)
			if err != nil || out.StatusCode != tc.code || len(f.calls) != 0 {
				t.Fatalf("out=%+v err=%v calls=%d", out, err, len(f.calls))
			}
		})
	}
}

func TestDeliveryRedeliveryAndStartFailure(t *testing.T) {
	f := &fakeStarter{}
	h := testHandler(f)
	store := &recordingStore{objects: map[string][]byte{}}
	h.Store = store
	h.Deployment = testDeployment
	req := signedRequest("synchronize")
	_, _ = h.Handle(context.Background(), req)
	f.err = &types.ExecutionAlreadyExists{}
	out, _ := h.Handle(context.Background(), req)
	if out.StatusCode != 200 || *f.calls[0].Name != *f.calls[1].Name {
		t.Fatal("delivery identity was not reused")
	}
	if store.puts != 2 || len(store.objects) != 2 {
		t.Fatalf("redelivery leaked stored input puts=%d objects=%d", store.puts, len(store.objects))
	}
	var first, second hosted.ExecutionInput
	if err := json.Unmarshal([]byte(*f.calls[0].Input), &first); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(*f.calls[1].Input), &second); err != nil {
		t.Fatal(err)
	}
	if first.RunID != second.RunID || first.StoredInput == nil || second.StoredInput == nil || first.StoredInput.SHA256 != second.StoredInput.SHA256 {
		t.Fatalf("redelivery changed stored run identity first=%+v second=%+v", first, second)
	}
	f.err = errors.New("unavailable")
	out, _ = h.Handle(context.Background(), req)
	if out.StatusCode != 503 {
		t.Fatal("start failure was hidden")
	}
}

func TestRedeliveryStartsStoredRunAfterReviewersDisabled(t *testing.T) {
	d := reviewsettings.Empty()
	starter := &fakeStarter{}
	h := testHandler(starter)
	h.Store = &recordingStore{objects: map[string][]byte{}}
	h.Deployment = testDeployment
	h.Settings = settingsStore{d, nil}
	req := signedRequest("synchronize")
	out, err := h.Handle(context.Background(), req)
	if err != nil || out.StatusCode != 202 || len(starter.calls) != 1 {
		t.Fatalf("first=%+v err=%v calls=%d", out, err, len(starter.calls))
	}
	for _, fixtureReviewer := range d.Defaults.ReviewerInstances() {
		p, v := fixtureReviewer.Provider, fixtureReviewer.Reviewer
		v.Enabled = false
		d.Defaults.Instances[providerIndex(p)].Reviewer = v
	}
	h.Settings = settingsStore{d, nil}
	out, err = h.Handle(context.Background(), req)
	if err != nil || out.StatusCode != 202 || out.Body == "all reviewers disabled for repository" || len(starter.calls) != 2 {
		t.Fatalf("stored delivery was dropped after disable out=%+v err=%v calls=%d", out, err, len(starter.calls))
	}
}

type recordingStore struct {
	objects   map[string][]byte
	puts      int
	putErr    error
	putErrFor map[string]error
	existsErr error
}

func TestStoredDeliveryProbeDenialDoesNotStartOrAcknowledge(t *testing.T) {
	f := &fakeStarter{}
	h := testHandler(f)
	store := &recordingStore{objects: map[string][]byte{}, existsErr: artifacts.ServiceFailure(context.Background(), "S3", "ListObjectsV2", "runs/x", &smithy.GenericAPIError{Code: "AccessDenied"})}
	h.Store = store
	out, err := h.Handle(context.Background(), signedRequest("synchronize"))
	if err != nil || out.StatusCode != 503 || len(f.calls) != 0 || store.puts != 0 {
		t.Fatalf("storage denial hidden: status=%d starts=%d writes=%d err=%v", out.StatusCode, len(f.calls), store.puts, err)
	}
}

func (s *recordingStore) ExactObjectExists(_ context.Context, _, key string) (bool, error) {
	if s.existsErr != nil {
		return false, s.existsErr
	}
	_, ok := s.objects[key]
	return ok, nil
}

func (s *recordingStore) HeadBucket(context.Context, string) error { return nil }
func (s *recordingStore) PutImmutable(_ context.Context, _, key string, body io.Reader, size int64, sha, _ string) error {
	s.puts++
	if s.putErr != nil {
		return s.putErr
	}
	if err := s.putErrFor[key]; err != nil {
		return err
	}
	if _, ok := s.objects[key]; ok {
		return artifacts.ErrAlreadyExists
	}
	raw, err := io.ReadAll(body)
	if err != nil || int64(len(raw)) != size {
		return errors.New("bad body")
	}
	_, got := artifacts.HashBytes(raw)
	if got != sha {
		return errors.New("bad digest")
	}
	s.objects[key] = append([]byte(nil), raw...)
	return nil
}
func (s *recordingStore) GetVerified(_ context.Context, _, key string, dest io.Writer, size int64, sha string) error {
	raw, ok := s.objects[key]
	if !ok {
		return errors.New("missing")
	}
	gotSize, gotSHA := artifacts.HashBytes(raw)
	if gotSize != size || gotSHA != sha {
		return errors.New("identity mismatch")
	}
	_, err := dest.Write(raw)
	return err
}
func (s *recordingStore) GetExact(_ context.Context, _, key string, dest io.Writer, max int64) (int64, string, error) {
	raw, ok := s.objects[key]
	if !ok {
		return 0, "", &smithy.GenericAPIError{Code: "NoSuchKey", Message: "missing"}
	}
	if int64(len(raw)) > max {
		return 0, "", errors.New("too large")
	}
	_, _ = io.Copy(dest, bytes.NewReader(raw))
	size, sha := artifacts.HashBytes(raw)
	return size, sha, nil
}
