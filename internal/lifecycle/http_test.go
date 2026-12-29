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
	pauseBody := h.get(t, page, "/")
	if !strings.Contains(pauseBody, `<h2 id="current-title">Pause reviews.</h2>`) ||
		!strings.Contains(pauseBody, `<strong>New reviews are paused.</strong> Waiting requests are saved and run when reviews reopen.`) ||
		strings.Contains(pauseBody, `<p class="description" role="status">New reviews are paused`) {
		t.Fatalf("pause step layout/copy is wrong: %s", pauseBody)
	}
	freshnessIdx := strings.Index(pauseBody, `id="update-freshness"`)
	whatIdx := strings.Index(pauseBody, `<summary>What the update does</summary>`)
	detailsIdx := strings.Index(pauseBody, `<summary>Update details</summary>`)
	optionsIdx := strings.Index(pauseBody, `<summary>More options</summary>`)
	if freshnessIdx < 0 || whatIdx < 0 || detailsIdx < 0 || optionsIdx < 0 ||
		!(freshnessIdx < whatIdx && whatIdx < detailsIdx && detailsIdx < optionsIdx) {
		t.Fatalf("#update-freshness must precede all <details> sections: %s", pauseBody)
	}
	if !strings.Contains(pauseBody, "AWS Backup deletes the pre-update backups after 7 days.") {
		t.Fatalf("update page misstates how long pre-update backups are kept: %s", pauseBody)
	}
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
	descStatusIdx := strings.Index(body, `<p class="description" role="status">`)
	noticeStatusIdx := strings.Index(body, `<div class="notice warning" role="status">`)
	if descStatusIdx < 0 || noticeStatusIdx < 0 || descStatusIdx >= noticeStatusIdx {
		t.Fatalf("description role=status must precede paused notice role=status: %s", body)
	}
	if n := strings.Count(strings.ToLower(body), "check failed:"); n != 1 {
		t.Fatalf("check failure page labels the failure %d times: %s", n, body)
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

func TestUpdatePageExplainsWhyNoUpdateIsAvailable(t *testing.T) {
	h := newHarness(t)
	if body := h.get(t, h.page(ErrUpToDate), "/"); !strings.Contains(body, "MAR is up to date.") || strings.Contains(body, "Start update") {
		t.Fatal("up-to-date installation offered an update")
	}
	refused := h.target.Compatible("schema0")
	body := h.get(t, h.page(refused), "/")
	if !strings.Contains(body, "invalid database schema") || strings.Contains(body, "Start update") {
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
