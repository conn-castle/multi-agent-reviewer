package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

func (h *harness) page(target error) HTTP {
	return HTTP{
		Controller: h.controller(),
		Pending:    func(context.Context) (int, error) { return 2, nil },
		Target: func(context.Context) (Candidate, error) {
			if target != nil {
				return Candidate{}, target
			}
			return h.target, nil
		},
	}
}

func (h *harness) get(t *testing.T, page HTTP, path string) string {
	t.Helper()
	w := httptest.NewRecorder()
	page.Serve(w, httptest.NewRequest("GET", path, nil), Actor{ID: 1, Login: "owner", CSRF: "csrf"})
	if w.Code != 200 {
		t.Fatalf("GET %s: %d %s", path, w.Code, w.Body.String())
	}
	return w.Body.String()
}

func (h *harness) post(t *testing.T, page HTTP, action string, actor int64) *httptest.ResponseRecorder {
	t.Helper()
	st := h.state()
	form := url.Values{"csrf": {"csrf"}, "revision": {strconv.FormatInt(st.Revision, 10)}, "readiness": {Readiness(st, h.target)}}
	r := httptest.NewRequest("POST", "/actions/"+action, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	_ = r.ParseForm()
	w := httptest.NewRecorder()
	page.Serve(w, r, Actor{ID: actor, Login: "owner", CSRF: "csrf"})
	return w
}

func TestUpdatePageShowsSixStepsAndCurrentStep(t *testing.T) {
	h := newHarness(t)
	page := h.page(nil)
	body := h.get(t, page, "/")
	for _, label := range StepLabels {
		if !strings.Contains(body, label) {
			t.Fatalf("page lacks step %q", label)
		}
	}
	if !strings.Contains(body, "Start update") || !strings.Contains(body, h.target.Version) {
		t.Fatal("page does not offer the newest release")
	}
	if w := h.post(t, page, "start", 2); w.Code != 403 || len(h.sfn.inputs) != 0 {
		t.Fatalf("administrator started an update: %d", w.Code)
	}
	if w := h.post(t, page, "start", 1); w.Code != 303 || len(h.sfn.inputs) != 1 {
		t.Fatalf("owner start failed: %d %s", w.Code, w.Body.String())
	}
	if _, e := h.step("prepare"); e != nil { // its image job still runs
		t.Fatal(e)
	}
	h.through(t, "pause")
	if _, e := h.updater.Worker(context.Background(), h.input("backup")); e != nil {
		t.Fatal(e)
	}
	body = h.get(t, page, "/")
	if !strings.Contains(body, "<h2 id=\"current-title\">Back up.</h2>") || !strings.Contains(body, "Backups finished: 0 of 2.") || !strings.Contains(body, "New reviews are paused.") || strings.Contains(body, "Start update") {
		t.Fatalf("running update page is wrong: %s", body)
	}
	var status struct{ Step, Progress string }
	if json.Unmarshal([]byte(h.get(t, page, "/api/status")), &status) != nil || status.Step != "backup" {
		t.Fatalf("status API lacks the current step: %+v", status)
	}
	// Prepare runs beside Pause and Back up until its image job finishes.
	if !strings.Contains(body, "<span>Prepare<small>In progress</small>") || !strings.Contains(body, "Preparing the new version&#39;s images.") {
		t.Fatalf("running image preparation not shown: %s", body)
	}
	if _, e := h.updater.Worker(context.Background(), h.input("prepared")); e != nil {
		t.Fatal(e)
	}
	if body = h.get(t, page, "/"); !strings.Contains(body, "<span>Prepare<small>Complete</small>") || strings.Contains(body, "Preparing the new version") {
		t.Fatalf("finished image preparation not shown: %s", body)
	}
}

func TestUpdatePageOffersRunChecksAgainAfterCheckFailure(t *testing.T) {
	h := newHarness(t)
	page := h.page(nil)
	h.start(t)
	h.through(t, "prepare", "pause", "backup", "apply")
	h.cloud.unhealthy = "https://webhook.test"
	_, cause := h.step("check")
	if cause == nil {
		t.Fatal("unhealthy endpoint passed the check")
	}
	if _, e := h.fail(cause); e != nil {
		t.Fatal(e)
	}
	body := h.get(t, page, "/")
	if !strings.Contains(body, "Run checks again") || !strings.Contains(body, "Check failed: https://webhook.test/health did not respond") || strings.Contains(body, "Start update") {
		t.Fatalf("check failure page is wrong: %s", body)
	}
	if n := strings.Count(strings.ToLower(body), "check failed:"); n != 1 {
		t.Fatalf("check failure page labels the failure %d times: %s", n, body)
	}
	// Earlier releases stored the label twice; the page still shows it once.
	st := h.state()
	legacy := st
	legacy.Revision++
	o := st.Operation.clone()
	o.Failure = "Check failed: check failed: https://webhook.test/health did not respond: HTTP 502. Reviews stay paused."
	legacy.Operation = &o
	if e := h.store.Save(context.Background(), st, legacy); e != nil {
		t.Fatal(e)
	}
	if body := h.get(t, page, "/"); !strings.Contains(body, "Check failed: https://webhook.test/health did not respond: HTTP 502.") || strings.Count(strings.ToLower(body), "check failed:") != 1 {
		t.Fatalf("stored check failure is not shown once: %s", body)
	}
	h.cloud.unhealthy = ""
	if w := h.post(t, page, "retry-checks", 1); w.Code != 303 {
		t.Fatalf("retry checks failed: %d %s", w.Code, w.Body.String())
	}
	h.through(t, "check", "resume")
	body = h.get(t, page, "/")
	if !strings.Contains(body, "is installed.") {
		t.Fatal("completed update not confirmed")
	}
	// A release that can still be started keeps the steps of that update.
	if !strings.Contains(body, "Start update") || strings.Count(body, "Up next") != len(StepLabels) || strings.Contains(body, "<small>Complete</small>") {
		t.Fatalf("startable release after a completed update does not show the steps ahead: %s", body)
	}
}

// Earlier releases recorded "Resume failed: check failed: " both for checks
// that failed during Resume and for Resume's unsettled stack; the page names
// the step each actually belongs to.
func TestUpdatePageNamesTheStepOfStoredResumeFailures(t *testing.T) {
	h := newHarness(t)
	page := h.page(nil)
	h.start(t)
	h.through(t, "prepare", "pause", "backup", "apply", "check")
	h.cloud.unhealthy = "https://webhook.test"
	_, cause := h.step("resume")
	if cause == nil {
		t.Fatal("unhealthy endpoint passed Resume's check")
	}
	if _, e := h.fail(cause); e != nil {
		t.Fatal(e)
	}
	for _, c := range []struct{ stored, heading, shown, absent string }{
		{
			stored:  "Resume failed: check failed: https://webhook.test/health did not respond: HTTP 502. Reviews stay paused.",
			heading: "Checks need attention.",
			shown:   "Check failed: https://webhook.test/health did not respond: HTTP 502. Reviews stay paused.",
			absent:  "Resume failed",
		},
		{
			stored:  "Resume failed: check failed: could not count saved reviews: timeout. Reviews stay paused.",
			heading: "Checks need attention.",
			shown:   "Check failed: could not count saved reviews: timeout. Reviews stay paused.",
			absent:  "Resume failed",
		},
		{
			stored:  "Resume failed: check failed: a CloudFormation stack is still changing. Reviews stay paused.",
			heading: "Resume needs attention.",
			shown:   "Resume failed: a CloudFormation stack is still changing. Reviews stay paused.",
			absent:  "check failed",
		},
	} {
		st := h.state()
		if st.AdmissionOpen || st.Operation.Phase != "checks_failed" || st.Operation.Step != "resume" {
			t.Fatalf("failed Resume: open=%v %+v", st.AdmissionOpen, st.Operation)
		}
		legacy := st
		legacy.Revision++
		o := st.Operation.clone()
		o.Failure = c.stored
		legacy.Operation = &o
		if e := h.store.Save(context.Background(), st, legacy); e != nil {
			t.Fatal(e)
		}
		body := h.get(t, page, "/")
		for _, want := range []string{c.heading, c.shown, "Run checks again"} {
			if !strings.Contains(body, want) {
				t.Fatalf("stored %q: page lacks %q: %s", c.stored, want, body)
			}
		}
		if strings.Contains(strings.ToLower(body), strings.ToLower(c.absent)) {
			t.Fatalf("stored %q: page shows %q: %s", c.stored, c.absent, body)
		}
		if n := strings.Count(strings.ToLower(body), "failed:"); n != 1 {
			t.Fatalf("stored %q: page labels the failure %d times: %s", c.stored, n, body)
		}
	}
	h.cloud.unhealthy = ""
	if w := h.post(t, page, "retry-checks", 1); w.Code != 303 {
		t.Fatalf("retry checks failed: %d %s", w.Code, w.Body.String())
	}
	h.through(t, "check", "resume")
	if st := h.state(); st.Operation.Phase != "complete" || !st.AdmissionOpen {
		t.Fatalf("checks run again: open=%v %+v", st.AdmissionOpen, st.Operation)
	}
}

func TestUpdatePageExplainsWhyNoUpdateIsAvailable(t *testing.T) {
	h := newHarness(t)
	if body := h.get(t, h.page(ErrUpToDate), "/"); !strings.Contains(body, "MAR is up to date.") || strings.Contains(body, "Start update") {
		t.Fatal("up-to-date installation offered an update")
	}
	refused := h.target.Compatible("schema0")
	body := h.get(t, h.page(refused), "/")
	if !strings.Contains(body, "changes the database schema") || strings.Contains(body, "Start update") {
		t.Fatal("schema refusal not shown")
	}
	if w := h.post(t, h.page(refused), "start", 1); w.Code != 409 || len(h.sfn.inputs) != 0 {
		t.Fatalf("refused release started: %d", w.Code)
	}
}

// An open page learns from its status poll that the update's status cannot be
// read, and again when it can.
func TestStatusPollReportsUnreadableUpdateStatus(t *testing.T) {
	h := newHarness(t)
	page := h.page(nil)
	h.start(t)
	h.through(t, "prepare", "pause")
	h.clock = h.clock.Add(2 * time.Minute)
	before := h.get(t, page, "/api/status")
	h.sfn.err = errors.New("simulated DescribeExecution failure")
	during := h.get(t, page, "/api/status")
	h.sfn.err = nil
	if before == during || h.get(t, page, "/api/status") != before {
		t.Fatalf("poll does not track unreadable status: %s / %s", before, during)
	}
	if !strings.Contains(during, `"unreadable":true`) || !strings.Contains(h.get(t, page, "/assets/update.js"), "unreadable") {
		t.Fatalf("poll or script ignores unreadable status: %s", during)
	}
}

// legacyState is a control record as the earlier update system stored it (git
// show 4366935:internal/lifecycle/store.go and release.go): old phase names,
// no step, a hold, fixture and backup fields, and reviews left paused.
func legacyState(t *testing.T, h *harness, phase string) State {
	t.Helper()
	var st State
	if e := json.Unmarshal(legacyRecord(h.state().Binding, phase), &st); e != nil {
		t.Fatal(e)
	}
	return st
}

// legacyRecord is the raw JSON of legacyState for binding b.
func legacyRecord(b Binding, phase string) []byte {
	hash := strings.Repeat("a", 64)
	ref := func(name string) map[string]any {
		return map[string]any{"key": "releases/v0.9.0/" + name, "sha256": hash, "bytes": 2048}
	}
	binding := map[string]any{}
	raw, _ := json.Marshal(b)
	_ = json.Unmarshal(raw, &binding)
	binding["recovery_origin"] = "https://recovery.test"
	record := map[string]any{
		"admission_epoch": 7, "revision": 12, "binding": binding, "admission_open": false, "writers_open": false,
		"operation": map[string]any{
			"id": hash,
			"target": map[string]any{
				"native_recipe": "recipe", "prepared_images": map[string]string{"codex": "sha256:" + hash}, "version": "v0.9.0",
				"images":  map[string]string{"management": "111122223333.dkr.ecr.us-east-1.amazonaws.com/mar@sha256:" + hash},
				"release": ref("release.json"), "worker": ref("worker"), "sidecar": ref("compatibility.json"),
				"compatibility": map[string]any{"protocol": "mar-lifecycle/1", "bundle_id": hash, "release_sha256": hash, "worker_sha256": hash, "controller_digest": "sha256:" + hash, "sources": []string{hash}, "source_schema": "schema1", "target_schema": "schema1", "additive_only": true, "restore": []any{}, "withdrawn": false, "notes": ""},
			},
			"source": binding, "readiness": hash, "created": "2026-11-01T10:00:00Z", "updated": "2026-11-01T10:40:00Z",
			"phase": phase, "subphase": "", "previous_admission": true, "previous_writers": true, "cancel": false, "apply_started": true, "hold": true,
			"attempt": 2, "execution": "arn:aws:states:us-east-1:111122223333:execution:MultiAgentReviewerLifecycle:legacy-2",
			"native": map[string]string{"fixture-execution": "legacy"}, "plan_hash": hash,
			"backup":       map[string]any{"id": "b1", "operation": hash, "account": "111122223333", "region": "us-east-1", "created": "2026-11-01T10:10:00Z", "expires": "2026-12-01T10:10:00Z", "hold": true, "complete": true, "resources": []any{}},
			"baseline_key": "baseline", "verification_key": "verification", "failure": "Verification failed; use the recovery page.",
		},
	}
	raw, _ = json.Marshal(record)
	return raw
}

// After the manual switch, an operation stored by the earlier update system
// neither breaks the page nor blocks updates: starting an update finishes with
// reviews open.
func TestUpdatePageAndStartAcceptAnOperationFromTheEarlierUpdateSystem(t *testing.T) {
	for _, phase := range []string{"checks_failed", "apply_failed", "verify", "canceled"} {
		t.Run(phase, func(t *testing.T) {
			h := newHarness(t)
			h.store.state = legacyState(t, h, phase)
			page := h.page(nil)
			body := h.get(t, page, "/")
			if !strings.Contains(body, "Start update") || !strings.Contains(body, "New reviews are paused.") || strings.Contains(body, "Run checks again") {
				t.Fatalf("earlier-system %s page is wrong: %s", phase, body)
			}
			if w := h.post(t, page, "retry-checks", 1); w.Code != 409 {
				t.Fatalf("checks ran for an earlier-system operation: %d", w.Code)
			}
			if w := h.post(t, page, "start", 1); w.Code != 303 {
				t.Fatalf("start after earlier-system %s: %d %s", phase, w.Code, w.Body.String())
			}
			h.through(t, "prepare", "pause", "backup", "apply", "check", "resume")
			if st := h.state(); st.Operation.Phase != "complete" || !st.AdmissionOpen || !st.WritersOpen {
				t.Fatalf("update after earlier-system %s: open=%v %+v", phase, st.AdmissionOpen, st.Operation)
			}
		})
	}
}

// Launched and Interrupted never act on an operation from the earlier update
// system. That system never wrote the phase "running"; a step-less record with
// it is covered too.
func TestEarlierSystemOperationIsNotRecordedAsInterrupted(t *testing.T) {
	for _, phase := range []string{"apply", "verify", "running"} {
		t.Run(phase, func(t *testing.T) {
			h := newHarness(t)
			h.store.state = legacyState(t, h, phase)
			h.clock = time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
			before := h.state()
			h.get(t, h.page(nil), "/")
			if e := h.updater.Interrupted(context.Background(), before.Operation.Execution, "TIMED_OUT"); e != nil {
				t.Fatal(e)
			}
			if after := h.state(); after.Revision != before.Revision || after.AdmissionOpen || after.Operation.Phase != phase {
				t.Fatalf("earlier-system %s operation was rewritten: open=%v %+v", phase, after.AdmissionOpen, after.Operation)
			}
		})
	}
}
