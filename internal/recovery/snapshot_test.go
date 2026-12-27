package recovery

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewstatus"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
	"github.com/conn-castle/multi-agent-reviewer/internal/statusqueue"
	"github.com/conn-castle/multi-agent-reviewer/internal/webhook"
)

const snapshotNotice = "The saved code snapshot is no longer available. Start a new review to review the current pull request."

type snapshotReadFailure int

func (s snapshotReadFailure) Error() string       { return http.StatusText(int(s)) }
func (s snapshotReadFailure) HTTPStatusCode() int { return int(s) }

type snapshotFault struct {
	*memory
	key      string
	readErr  error
	probeErr error
	probes   int
	reads    int
}

func (s *snapshotFault) GetVerified(ctx context.Context, bucket, key string, dest io.Writer, size int64, sum string) error {
	if key == s.key {
		s.reads++
		if s.readErr != nil {
			return s.readErr
		}
	}
	return s.memory.GetVerified(ctx, bucket, key, dest, size, sum)
}

func (s *snapshotFault) ExactObjectExists(ctx context.Context, bucket, key string) (bool, error) {
	if key == s.key {
		s.probes++
		if s.probeErr != nil {
			return false, s.probeErr
		}
	}
	return s.memory.ExactObjectExists(ctx, bucket, key)
}

func snapshotCheckFIFO(t *testing.T, f *fixture) (*githubState, func(string)) {
	t.Helper()
	const queueARN = "arn:aws:sqs:us-east-1:123456789012:review-status.fifo"
	const checkID = 100
	gh := &githubState{head: f.action.Head, checks: []map[string]any{{
		"id": checkID, "name": reviewstatus.CheckName, "head_sha": f.action.Head,
		"external_id": runID, "status": "completed", "conclusion": "action_required",
		"output":  map[string]any{"title": "Usage limit", "summary": "Prior output", "text": "Prior details"},
		"actions": []any{map[string]any{"identifier": reviewstatus.ResumeAction}},
	}}}
	server := gh.serve(t)
	t.Cleanup(server.Close)
	f.pr.r.CheckID = checkID
	f.controller.GitHub = func(context.Context, string) (reviewstatus.GitHub, error) {
		return reviewstatus.GitHub{URL: server.URL, AppID: 9}, nil
	}
	worker := statusqueue.Worker{Store: f.s, Bucket: bucket, QueueARN: queueARN,
		Resolve: func(ctx context.Context, event reviewstatus.Event) (reviewstatus.Event, bool, error) {
			arn, err := f.controller.Handle(ctx, *event.CheckAction)
			return reviewstatus.Event{ExecutionARN: arn}, arn == "", err
		},
		Report: func(_ context.Context, event reviewstatus.Event) (reviewstatus.Result, error) {
			if _, exists := f.ex.input[event.ExecutionARN]; !exists {
				t.Errorf("FIFO reported an execution that did not start: %s", event.ExecutionARN)
			}
			return reviewstatus.Result{RunID: runID}, nil
		},
	}
	count := 0
	hook := webhook.Handler{Lifecycle: openWebhookLifecycle(), InstallationID: 8, Secret: func(context.Context) ([]byte, error) {
		return []byte("synthetic-webhook-secret"), nil
	}, Resume: func(ctx context.Context, action reviewstatus.CheckActionRequest) error {
		count++
		message := fmt.Sprintf("resume-%d", count)
		envelope := statusqueue.Envelope{Version: statusqueue.Version, Kind: "resume", RequestID: fmt.Sprintf("%032x", count), Event: reviewstatus.Event{CheckAction: &action}}
		return worker.Handle(ctx, encoded(events.SQSEvent{Records: []events.SQSMessage{{
			MessageId: message, EventSource: "aws:sqs", EventSourceARN: queueARN,
			Attributes: map[string]string{"MessageGroupId": statusqueue.Group}, Body: string(encoded(envelope)),
		}}}))
	}}
	return gh, func(delivery string) {
		signedResume(t, hook, 1, checkID, gh.checks[0]["external_id"].(string), f.action.Head, delivery)
	}
}

func TestSignedResumeSnapshotAvailabilityThroughFIFO(t *testing.T) {
	denied := snapshotReadFailure(http.StatusForbidden)
	notFound := snapshotReadFailure(http.StatusNotFound)
	transient := snapshotReadFailure(http.StatusServiceUnavailable)
	for _, tc := range []struct {
		name        string
		missing     bool
		claimed     bool
		patchFails  bool
		read, probe error
		wantNotice  bool
		wantProbes  int
	}{
		{name: "unexpired"},
		{name: "absent under conditioned listing", missing: true, read: denied, wantNotice: true, wantProbes: 1},
		{name: "current delete marker with a failing list", missing: true, read: notFound, probe: transient, wantNotice: true},
		{name: "claimed without execution", claimed: true, missing: true, read: denied, wantNotice: true, wantProbes: 1},
		{name: "patch rejection leaves delivery available", patchFails: true, missing: true, read: denied, wantNotice: true, wantProbes: 2},
		{name: "denied on existing key", read: denied, wantProbes: 1},
		{name: "bucket missing", missing: true, read: errors.Join(&smithy.GenericAPIError{Code: "NoSuchBucket"}, notFound)},
		{name: "denied probe", missing: true, read: denied, probe: denied, wantProbes: 1},
		{name: "failed probe", missing: true, read: denied, probe: transient, wantProbes: 1},
		{name: "transient read", missing: true, read: transient},
		{name: "bad checksum", read: artifacts.ErrIntegrity},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			key := f.snapshotKey(t)
			store := &snapshotFault{memory: f.s, key: key}
			f.controller.Store = store
			gh, click := snapshotCheckFIFO(t, f)
			const delivery = "resume-delivery"
			digest := fmt.Sprintf("%x", sha256.Sum256([]byte(delivery)))
			if tc.claimed {
				// Revoke the second authorization check after the claim, before StartExecution.
				calls := 0
				f.controller.Authorize = func(context.Context, int64) (bool, error) {
					calls++
					return calls == 1, nil
				}
				click(delivery)
				if f.pr.r.Generation != 1 || f.ex.starts != 0 || !f.pr.receipts[digest] {
					t.Fatalf("fixture did not establish a pre-launch claim: %+v", f.pr.r)
				}
				f.controller.Authorize = func(context.Context, int64) (bool, error) { return true, nil }
			}
			if tc.missing {
				delete(f.s.objects, key)
			}
			store.readErr, store.probeErr = tc.read, tc.probe
			lineage, objects := f.pr.r, maps.Clone(f.s.objects)
			receipts := len(f.pr.receipts)
			if tc.patchFails {
				gh.patchStatus = http.StatusUnprocessableEntity
				click(delivery)
				if len(f.pr.receipts) != receipts || gh.patches != 1 || f.pr.r != lineage || f.ex.starts != 0 || !reflect.DeepEqual(f.s.objects, objects) {
					t.Fatal("rejected Check patch spent the delivery or wrote recovery state")
				}
				gh.patchStatus = 0
			}
			click(delivery)
			if tc.read == nil {
				if f.ex.starts != 1 || f.pr.r.Generation != 1 || gh.patches != 0 {
					t.Fatalf("unexpired recovery: starts=%d, lineage=%+v, patches=%d", f.ex.starts, f.pr.r, gh.patches)
				}
				delete(f.s.objects, key)
				store.readErr = denied
				click("running-recovery")
				if f.ex.starts != 1 || gh.patches != 0 || store.probes != 0 {
					t.Fatalf("running recovery was not joined: starts=%d patches=%d probes=%d", f.ex.starts, gh.patches, store.probes)
				}
				return
			}
			if f.ex.starts != 0 || f.pr.r != lineage || !reflect.DeepEqual(f.s.objects, objects) || store.probes != tc.wantProbes {
				t.Fatalf("failure changed recovery or probed incorrectly: starts=%d lineage=%+v probes=%d", f.ex.starts, f.pr.r, store.probes)
			}
			check := gh.checks[0]
			if tc.wantNotice {
				patches := gh.patches
				click(delivery) // Same GitHub delivery in a new FIFO envelope.
				if gh.patches != patches || len(f.pr.receipts) != receipts+1 || f.ex.starts != 0 || f.pr.r != lineage || !reflect.DeepEqual(f.s.objects, objects) {
					t.Fatal("replaying delivered expiry changed the Check or recovery state")
				}
				if !reflect.DeepEqual(check["output"], map[string]any{"title": "Usage limit", "summary": "Prior output\n\n" + snapshotNotice, "text": "Prior details"}) ||
					check["conclusion"] != "action_required" || check["status"] != "completed" || fmt.Sprint(check["actions"]) != "[]" || len(gh.checks) != 1 {
					t.Fatalf("original Check was not updated in place: %v", gh.checks)
				}
				loaded, err := stage.LoadPreparedRun(t.Context(), f.s, bucket, runID)
				if err != nil || len(loaded.Raw) == 0 || loaded.Manifest.HeadCommit != f.action.Head {
					t.Fatalf("retained Prepare result: %+v %v", loaded.Manifest, err)
				}
				if _, err := stage.LoadProviderManifest(t.Context(), f.s, bucket, runID, stage.ProviderAttemptIdentity{
					Provider: "codex", ReviewerID: "reviewer5", AttemptID: "nativeattempt005",
				}); err != nil {
					t.Fatalf("retained reviewer history: %v", err)
				}
			} else if gh.patches != 0 || len(f.pr.receipts) != receipts || !strings.Contains(fmt.Sprint(check["actions"]), reviewstatus.ResumeAction) {
				t.Fatalf("ordinary failure spent delivery or patched Check: %v", check)
			}
		})
	}
}

func TestAgedExecutionStillClearsExpiredSnapshotAction(t *testing.T) {
	for _, latest := range []bool{false, true} {
		t.Run(fmt.Sprintf("latest-recovery=%t", latest), func(t *testing.T) {
			f := newFixture(t)
			key := f.snapshotKey(t)
			gh, click := snapshotCheckFIFO(t, f)
			if latest {
				click("initial-recovery")
				f.pr.r.LatestCheckID = 100
				gh.checks[0]["external_id"] = reviewstatus.CheckExternalID(runID, 1)
			}
			delete(f.ex.input, f.pr.r.Execution)
			lineage, starts := f.pr.r, f.ex.starts
			click("unexpired-snapshot")
			if f.ex.starts != starts || gh.patches != 0 || f.pr.r != lineage {
				t.Fatal("missing workflow history allowed a recovery or altered the Check")
			}
			delete(f.s.objects, key)
			click("expired-snapshot")
			click("expired-snapshot")
			if f.ex.starts != starts || f.pr.r != lineage || gh.patches != 1 ||
				!strings.Contains(fmt.Sprint(gh.checks[0]["output"]), snapshotNotice) || fmt.Sprint(gh.checks[0]["actions"]) != "[]" {
				t.Fatalf("expired snapshot failed to clear original action: %v", gh.checks)
			}
		})
	}
}

func TestClaimedResumeUsesSnapshotProbeAndIgnoresCheckProse(t *testing.T) {
	f := newFixture(t)
	key := f.snapshotKey(t)
	store := &snapshotFault{memory: f.s, key: key}
	f.controller.Store = store
	gh, click := snapshotCheckFIFO(t, f)
	calls := 0
	f.controller.Authorize = func(context.Context, int64) (bool, error) {
		calls++
		return calls == 1, nil
	}
	click("resume-delivery") // Creates the claim and remembers the delivery without launching.
	if f.pr.r.Generation != 1 || f.ex.starts != 0 {
		t.Fatalf("fixture did not leave a pending claim: %+v", f.pr.r)
	}
	f.controller.Authorize = func(context.Context, int64) (bool, error) { return true, nil }
	gh.checks[0]["output"].(map[string]any)["summary"] = snapshotNotice
	store.reads = 0
	store.readErr = errors.New("body must not be read by pre-launch availability check")
	click("resume-delivery")
	if f.ex.starts != 1 || store.probes != 1 || store.reads != 0 || gh.patches != 0 {
		t.Fatalf("claimed relaunch: starts=%d probes=%d reads=%d patches=%d", f.ex.starts, store.probes, store.reads, gh.patches)
	}
}

func TestResumeAtGitHubSummaryLimitClearsActionAndConsumesDelivery(t *testing.T) {
	f := newFixture(t)
	key := f.snapshotKey(t)
	delete(f.s.objects, key)
	gh, click := snapshotCheckFIFO(t, f)
	gh.normalizePatch = true
	out := gh.checks[0]["output"].(map[string]any)
	const end = ", then choose **Resume review**. Only the MAR owner or a management administrator may start this paid action."
	var instructions string // current wording, then wording saved by earlier releases
	for _, start := range []string{
		"Switch to a provider account with available usage, or wait for the usage limit to reset", "Fix the license or seat problem above",
		"Restore provider capacity", "Resolve licensing or seat access",
	} {
		instructions += "No review was published. " + start + end + "\n"
	}
	const details = "Provider usage limit reached.\n\n"
	prefix := details + instructions + "\n"
	out["summary"] = prefix + strings.Repeat("界", (65535-len(prefix))/3) + strings.Repeat("x", (65535-len(prefix))%3)
	click("same-delivery")
	click("same-delivery")
	result := gh.checks[0]["output"].(map[string]any)
	summary := result["summary"].(string)
	if gh.patches != 1 || len(f.pr.receipts) != 1 || fmt.Sprint(gh.checks[0]["actions"]) != "[]" ||
		!strings.HasPrefix(summary, details) || strings.Contains(summary, "Resume review") ||
		strings.Count(summary, snapshotNotice) != 1 || len(summary) > 65535 || !utf8.ValidString(summary) {
		t.Fatalf("summary size %d, patches %d, receipts %d, actions %v", len(summary), gh.patches, len(f.pr.receipts), gh.checks[0]["actions"])
	}
}

func TestSnapshotExpiryDuringOfferAndStageReplay(t *testing.T) {
	f := newFixture(t)
	key := f.snapshotKey(t)
	delete(f.s.objects, key)
	store := &snapshotFault{memory: f.s, key: key, readErr: &smithy.GenericAPIError{Code: "NoSuchKey"}}
	f.controller.Store = store
	if ok, err := f.controller.Offer(t.Context(), f.request, originalARN); ok || !errors.Is(err, stage.ErrSnapshotUnavailable) || err.Error() != snapshotNotice {
		t.Fatalf("offer: %t %v", ok, err)
	}
	projected := f.request
	projected.Providers = nil // Prepare receives the stored-input reference.
	if ok, err := cloudstage.ReplayPreparation(t.Context(), encoded(projected), cloudstage.Host{Store: store}); ok || !errors.Is(err, stage.ErrSnapshotUnavailable) || err.Error() != snapshotNotice {
		t.Fatalf("Prepare replay: %t %v", ok, err)
	}
	if _, err := stage.ConsumeRun(t.Context(), store, bucket, filepath.Join(t.TempDir(), "input"), runID); !errors.Is(err, stage.ErrSnapshotUnavailable) || err.Error() != snapshotNotice {
		t.Fatalf("checkout consumption: %v", err)
	}
}
