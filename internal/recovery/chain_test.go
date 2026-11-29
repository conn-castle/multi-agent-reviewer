package recovery

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dynamodbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/lifecycle"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-lambda-go/events"
	st "github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/postgres"
	"github.com/conn-castle/multi-agent-reviewer/internal/publish"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewstatus"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
	"github.com/conn-castle/multi-agent-reviewer/internal/webhook"
)

// githubState is a stateful GitHub API substitute for the Check and review
// endpoints MAR uses. It keeps what GitHub would show: Check runs with their
// actions and outputs, and submitted reviews.
type githubState struct {
	mu             sync.Mutex
	head           string
	checks         []map[string]any
	reviews        []map[string]any
	patches        int
	patchStatus    int
	normalizePatch bool
	lagList        bool
}

func (g *githubState) serve(t *testing.T) *httptest.Server {
	identity := func(c map[string]any) map[string]any {
		out := map[string]any{"app": map[string]any{"id": 9, "slug": "mar"}}
		for k, v := range c {
			out[k] = v
		}
		return out
	}
	checkPath := regexp.MustCompile(`^/repos/acme/repo/check-runs/([0-9]+)$`)
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		var id int
		switch {
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/repos/acme/repo/commits/"):
			runs := []any{}
			if !g.lagList {
				for _, c := range g.checks {
					if c["head_sha"] == strings.Split(r.URL.Path, "/")[5] {
						runs = append(runs, identity(c))
					}
				}
			}
			json.NewEncoder(w).Encode(map[string]any{"check_runs": runs})
		case r.Method == "POST" && r.URL.Path == "/repos/acme/repo/check-runs":
			var c map[string]any
			json.NewDecoder(r.Body).Decode(&c)
			c["id"] = len(g.checks) + 100
			g.checks = append(g.checks, c)
			json.NewEncoder(w).Encode(identity(c))
		case checkPath.MatchString(r.URL.Path):
			id, _ = strconv.Atoi(checkPath.FindStringSubmatch(r.URL.Path)[1])
			if id < 100 || id-100 >= len(g.checks) {
				http.Error(w, "not found", 404)
				return
			}
			c := g.checks[id-100]
			if r.Method == "PATCH" {
				g.patches++
				if g.patchStatus != 0 {
					w.WriteHeader(g.patchStatus)
					return
				}
				var patch map[string]any
				json.NewDecoder(r.Body).Decode(&patch)
				if g.normalizePatch {
					output := patch["output"].(map[string]any)
					summary := output["summary"].(string)
					if len(summary) > 65535 {
						w.WriteHeader(http.StatusUnprocessableEntity)
						return
					}
					output["summary"] = strings.ReplaceAll(summary, "\n\n", "\n")
				}
				completed := c["status"] == "completed"
				for k, v := range patch {
					// GitHub never reopens a completed Check.
					if completed && (k == "status" || k == "conclusion") {
						continue
					}
					c[k] = v
				}
			}
			json.NewEncoder(w).Encode(identity(c))
		case r.Method == "POST" && r.URL.Path == "/repos/acme/repo/issues/31/reactions":
			w.WriteHeader(201)
			w.Write([]byte("{}"))
		case r.Method == "GET" && r.URL.Path == "/repos/acme/repo/pulls/31":
			json.NewEncoder(w).Encode(map[string]any{"head": map[string]string{"sha": g.head}})
		case r.Method == "GET" && r.URL.Path == "/repos/acme/repo/pulls/31/reviews":
			json.NewEncoder(w).Encode(g.reviews)
		default:
			t.Errorf("unexpected GitHub request %s %s", r.Method, r.URL)
			http.Error(w, "unexpected", 400)
		}
	}))
}

type webhookBarrier struct{ maintenance.API }

func (webhookBarrier) GetItem(context.Context, *dynamodb.GetItemInput, ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	return &dynamodb.GetItemOutput{Item: map[string]dynamodbtypes.AttributeValue{
		"admission_open": &dynamodbtypes.AttributeValueMemberBOOL{Value: true},
	}}, nil
}

func openWebhookLifecycle() lifecycle.Store {
	return lifecycle.Store{API: webhookBarrier{}, Table: "lifecycle"}
}

func signedResume(t *testing.T, hook webhook.Handler, sender, checkID int64, externalID, head, delivery string) {
	t.Helper()
	body := fmt.Sprintf(`{"action":"requested_action","requested_action":{"identifier":"resume_review"},"sender":{"id":%d},"installation":{"id":8},"repository":{"id":42,"full_name":"acme/repo"},"check_run":{"id":%d,"name":"Multi-Agent Review","external_id":%q,"head_sha":%q,"app":{"id":9}}}`, sender, checkID, externalID, head)
	mac := hmac.New(sha256.New, []byte("synthetic-webhook-secret"))
	mac.Write([]byte(body))
	resp, err := hook.Handle(t.Context(), events.LambdaFunctionURLRequest{Body: body, Headers: map[string]string{"x-github-event": "check_run", "x-github-delivery": delivery, "x-hub-signature-256": "sha256=" + hex.EncodeToString(mac.Sum(nil))},
		RequestContext: events.LambdaFunctionURLRequestContext{HTTP: events.LambdaFunctionURLRequestContextHTTPDescription{Method: "POST"}}})
	if err != nil || resp.StatusCode != 202 {
		t.Fatalf("webhook: %+v %v", resp, err)
	}
}

// chainPublisher is the Publish task's GitHub write: one submitted review on the pinned commit.
type chainPublisher struct{ g *githubState }

func (p chainPublisher) Identity(context.Context) (string, error) { return "mar[bot]", nil }
func (p chainPublisher) FindMarker(context.Context, string, string, int, string) (*postgres.Publication, error) {
	return nil, nil
}
func (p chainPublisher) Create(ctx context.Context, _, _ string, _ int, r publish.ReviewRequest, authorize func(context.Context) error) (*postgres.Publication, error) {
	if authorize != nil {
		if err := authorize(ctx); err != nil {
			return nil, err
		}
	}
	p.g.mu.Lock()
	defer p.g.mu.Unlock()
	id := int64(len(p.g.reviews) + 500)
	p.g.reviews = append(p.g.reviews, map[string]any{"id": id, "body": r.Body, "state": "COMMENTED", "submitted_at": "2026-09-28T12:00:00Z", "commit_id": r.CommitID, "user": map[string]string{"login": "mar[bot]"}})
	return &postgres.Publication{ReviewID: id, URL: fmt.Sprintf("https://github.com/acme/repo/pull/31#pullrequestreview-%d", id), Commit: r.CommitID, Login: "mar[bot]"}, nil
}

// The local recovery qualification chain: PR 31's eligible usage-limit
// failure is reported to a GitHub substitute, a synthetic HMAC-signed
// check_run.requested_action for the Check the reporter created passes the
// production webhook, and the review-status composition (controller, then
// reporter) starts one recovery generation that reuses the five native
// successes, supersedes the old Check and publishes once. Repeated and stale
// clicks start nothing more. Controlled provider outcomes are test-only;
// real GitHub delivery and UI remain the live qualification.
func TestSignedResumeRecoversOnceThroughPublication(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	head := f.action.Head
	f.pr.r = reviewprogress.Recovery{} // No root until the reporter offers Resume.
	gh := &githubState{head: head}
	server := gh.serve(t)
	t.Cleanup(server.Close)
	client := func(context.Context, string) (reviewstatus.GitHub, error) {
		return reviewstatus.GitHub{URL: server.URL, AppID: 9}, nil
	}
	f.controller.GitHub = client
	reporter := reviewstatus.Reporter{SFN: f.ex, Evidence: f.s, ExecutionPrefix: "arn:aws:states:us-east-1:123456789012:execution:", Bucket: bucket, GitHub: client,
		ReadProviderManifest: func(ctx context.Context, run string, id stage.ProviderAttemptIdentity) (stage.LoadedProviderAttempt, error) {
			return stage.LoadProviderManifest(ctx, f.s, bucket, run, id)
		},
		Read: func(ctx context.Context, key string) ([]byte, error) {
			f.s.mu.Lock()
			defer f.s.mu.Unlock()
			return f.s.objects[key], nil
		},
		Published: f.controller.Published, Recovery: f.pr.Recovery, OfferResume: f.controller.Offer,
		RecordRecoveryCheck: func(_ context.Context, run string, generation, check int64) error {
			f.pr.mu.Lock()
			defer f.pr.mu.Unlock()
			if f.pr.r.RunID != run || f.pr.r.Generation != generation {
				return fmt.Errorf("recovery Check for generation %d does not match the root", generation)
			}
			f.pr.r.LatestCheckID = check
			return nil
		}}
	// cmd/review-status composes the controller and reporter the same way.
	reviewStatus := func(a reviewstatus.CheckActionRequest) {
		t.Helper()
		arn, err := f.controller.Handle(ctx, a)
		if err != nil {
			t.Fatalf("resume: %v", err)
		}
		if arn != "" {
			if _, err := reporter.ReportResult(ctx, reviewstatus.Event{ExecutionARN: arn}); err != nil {
				t.Fatalf("report %s: %v", arn, err)
			}
		}
	}
	var queued []reviewstatus.CheckActionRequest
	hook := webhook.Handler{Lifecycle: openWebhookLifecycle(), InstallationID: 8, Secret: func(context.Context) ([]byte, error) { return []byte("synthetic-webhook-secret"), nil },
		Resume: func(_ context.Context, a reviewstatus.CheckActionRequest) error {
			queued = append(queued, a)
			return nil
		}}
	click := func(sender, checkID int64, externalID, delivery string) {
		t.Helper()
		signedResume(t, hook, sender, checkID, externalID, head, delivery)
		for _, a := range queued {
			reviewStatus(a)
		}
		queued = nil
	}

	// The first terminal report creates the failed Check, registers the
	// recovery root, and attaches Resume in a single pass.
	if _, err := reporter.ReportResult(ctx, reviewstatus.Event{ExecutionARN: originalARN}); err != nil {
		t.Fatalf("first terminal report: %v", err)
	}
	original := gh.checks[0]
	if len(gh.checks) != 1 || original["conclusion"] != "action_required" || !strings.Contains(fmt.Sprint(original["actions"]), reviewstatus.ResumeAction) {
		t.Fatalf("original Check=%v", gh.checks)
	}
	originalID := int64(original["id"].(int))

	// Only the MAR owner or a management administrator may start paid work.
	f.controller.Authorize = func(_ context.Context, sender int64) (bool, error) { return sender == 1, nil }
	click(2, originalID, runID, "delivery-resume-0")
	if f.ex.starts != 0 || len(gh.checks) != 1 {
		t.Fatalf("unauthorized click started recovery: starts=%d", f.ex.starts)
	}
	click(1, originalID, runID, "delivery-resume-1")
	if f.ex.starts != 1 || f.pr.r.Generation != 1 || len(gh.checks) != 2 {
		t.Fatalf("starts=%d root=%+v checks=%d", f.ex.starts, f.pr.r, len(gh.checks))
	}
	recoveryCheck := gh.checks[1]
	if recoveryCheck["status"] != "in_progress" || recoveryCheck["external_id"] != reviewstatus.CheckExternalID(runID, 1) || !strings.HasPrefix(fmt.Sprint(gh.checks[0]["output"]), "map[summary:**[Recovery attempt 1]") || fmt.Sprint(gh.checks[0]["actions"]) != "[]" {
		t.Fatalf("checks=%v", gh.checks)
	}
	// A repeated click on the superseded Check starts nothing.
	click(1, originalID, runID, "delivery-resume-2")
	if f.ex.starts != 1 {
		t.Fatal("stale Check started another recovery")
	}

	// Recovery execution: only Codex runs natively; every reviewer is normalized.
	req, _, err := f.controller.input(ctx, f.pr.r)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range req.Providers {
		if !p.ReuseNative {
			f.nativeReview(t, p, "success")
		}
		f.normalizeFixture(t, p, req.ConsolidationAttemptID, false)
	}
	f.group(t, req.Providers, req.ConsolidationAttemptID)
	finalReq, err := cloudstage.RequestFromExactKeys(ctx, f.s, cloudstage.PublishRequest{RunID: runID, Bucket: bucket, Providers: req.Providers, ConsolidationAttemptID: req.ConsolidationAttemptID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := publish.Run(ctx, finalReq, publish.Deps{Store: f.s, DB: &database{}, Publisher: chainPublisher{gh}}); err != nil {
		t.Fatal(err)
	}
	f.ex.mu.Lock()
	f.ex.status[f.pr.r.Execution] = st.ExecutionStatusSucceeded
	f.ex.mu.Unlock()
	if _, err := reporter.ReportResult(ctx, reviewstatus.Event{ExecutionARN: f.pr.r.Execution}); err != nil {
		t.Fatal(err)
	}
	recoveryCheck = gh.checks[1]
	if recoveryCheck["conclusion"] != "success" || !strings.Contains(fmt.Sprint(recoveryCheck["output"]), "Review published") {
		t.Fatalf("recovery Check=%v", recoveryCheck)
	}
	// Clicking the published recovery Check again reuses its publication.
	click(1, int64(recoveryCheck["id"].(int)), reviewstatus.CheckExternalID(runID, 1), "delivery-resume-3")
	if f.ex.starts != 1 || len(gh.reviews) != 1 || gh.reviews[0]["commit_id"] != head || len(gh.checks) != 2 {
		t.Fatalf("starts=%d reviews=%v checks=%d", f.ex.starts, gh.reviews, len(gh.checks))
	}
	for id, count := range f.native {
		if want := map[bool]int{true: 2, false: 1}[id == "reviewer5"]; count != want {
			t.Fatalf("%s native calls=%d", id, count)
		}
	}
}

func TestTerminalReportDefeatsGitHubListLagWhenOfferingResume(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.pr.r = reviewprogress.Recovery{}
	gh := &githubState{head: f.action.Head, lagList: true}
	server := gh.serve(t)
	t.Cleanup(server.Close)
	client := func(context.Context, string) (reviewstatus.GitHub, error) {
		return reviewstatus.GitHub{URL: server.URL, AppID: 9}, nil
	}
	f.controller.GitHub = client
	reporter := reviewstatus.Reporter{
		SFN:             f.ex,
		Evidence:        f.s,
		ExecutionPrefix: "arn:aws:states:us-east-1:123456789012:execution:",
		Bucket:          bucket,
		GitHub:          client,
		ReadProviderManifest: func(ctx context.Context, run string, id stage.ProviderAttemptIdentity) (stage.LoadedProviderAttempt, error) {
			return stage.LoadProviderManifest(ctx, f.s, bucket, run, id)
		},
		Read: func(ctx context.Context, key string) ([]byte, error) {
			f.s.mu.Lock()
			defer f.s.mu.Unlock()
			return f.s.objects[key], nil
		},
		Published:   f.controller.Published,
		Recovery:    f.pr.Recovery,
		OfferResume: f.controller.Offer,
	}
	if _, err := reporter.ReportResult(ctx, reviewstatus.Event{ExecutionARN: originalARN}); err != nil {
		t.Fatalf("terminal report failed under GitHub list lag: %v", err)
	}
	if len(gh.checks) != 1 || f.pr.r.CheckID != 100 || !strings.Contains(fmt.Sprint(gh.checks[0]["actions"]), reviewstatus.ResumeAction) {
		t.Fatalf("check=%v root=%+v", gh.checks, f.pr.r)
	}
}
