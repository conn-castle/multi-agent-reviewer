package reviewstatus

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/credential"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx/logctxtest"
)

func TestAmbiguousCreateRecoversExistingCheckOnRetry(t *testing.T) {
	created, patches := 0, 0
	check := Check{Name: CheckName, RunID: runID, Head: strings.Repeat("a", 40), Status: "in_progress"}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "GET":
			items := []any{}
			if created > 0 {
				items = append(items, map[string]any{"id": 42, "external_id": runID, "head_sha": check.Head, "app": map[string]int{"id": 17}})
			}
			json.NewEncoder(w).Encode(map[string]any{"check_runs": items})
		case "POST":
			created++
			http.Error(w, "secret response body", 502) // Server accepted it, gateway lost the response.
		case "PATCH":
			patches++
			if r.URL.Path != "/repos/acme/widget/check-runs/42" {
				t.Errorf("path = %s", r.URL.Path)
			}
			fmt.Fprintf(w, `{"id":42,"external_id":%q,"head_sha":%q,"status":"in_progress","app":{"id":17}}`, runID, check.Head)
		}
	}))
	defer server.Close()
	g := GitHub{URL: server.URL, Token: "secret-token", AppID: 17}
	if _, err := g.Upsert(context.Background(), "acme/widget", check, 0); err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatalf("error=%v", err)
	}
	if _, err := g.Upsert(context.Background(), "acme/widget", check, 0); err != nil {
		t.Fatal(err)
	}
	if created != 1 || patches != 1 {
		t.Fatalf("created=%d patches=%d", created, patches)
	}
}

func TestLookupPaginatesAndDoesNotUpdateAnotherAppsCheck(t *testing.T) {
	head := strings.Repeat("a", 40)
	summary, escaped := strings.Repeat("x", checkSummaryLimit), strings.Repeat("&", checkSummaryLimit)
	runs := make([]CheckIdentity, 123)
	for i := range runs {
		runs[i] = CheckIdentity{ID: int64(i + 1), Head: head, RunID: runID, Output: Output{Summary: summary}}
		runs[i].App.ID = 99
		if i >= 100 {
			runs[i].Output = Output{Summary: escaped, Text: escaped}
		}
	}
	runs[122].App.ID = 17
	// The first page exceeds 2 MiB. The second exceeds 16 MiB until split.
	pages := map[string][]CheckIdentity{
		"100/1": runs[:100], "100/2": runs[100:],
		"10/11": runs[100:110], "10/12": runs[110:120], "10/13": runs[120:],
	}
	gets, patches := 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "PATCH" {
			patches++
			if !strings.HasSuffix(r.URL.Path, "/123") {
				t.Errorf("updated wrong check %s", r.URL.Path)
			}
			fmt.Fprintf(w, `{"id":123,"external_id":%q,"head_sha":%q,"app":{"id":17}}`, runID, head)
			return
		}
		gets++
		if r.URL.Query().Get("filter") != "all" || r.URL.Query().Get("check_name") != CheckName {
			t.Error("check lookup could omit existing checks")
		}
		items, ok := pages[r.URL.Query().Get("per_page")+"/"+r.URL.Query().Get("page")]
		if !ok {
			t.Errorf("unexpected page: %s", r.URL.RawQuery)
		}
		json.NewEncoder(w).Encode(map[string]any{"check_runs": items})
	}))
	defer server.Close()
	g := GitHub{URL: server.URL, AppID: 17}
	if _, err := g.Upsert(context.Background(), "acme/widget", Check{RunID: runID, Head: head}, 0); err != nil {
		t.Fatal(err)
	}
	if gets != len(pages) || patches != 1 {
		t.Fatalf("gets=%d patches=%d", gets, patches)
	}
}

func TestFindCheckRejectsOversizedPage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{"check_runs":[]}`)
		io.WriteString(w, strings.Repeat(" ", 16<<20))
	}))
	defer server.Close()
	g := GitHub{URL: server.URL}
	if _, err := g.FindCheck(t.Context(), "acme/widget", "head", runID); err == nil || !strings.Contains(err.Error(), "size limit") {
		t.Fatalf("oversized page error = %v", err)
	}
}

func TestReportingGETOmitsJSONBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("method = %s", r.Method)
		}
		if ct := r.Header.Get("Content-Type"); ct != "" {
			t.Errorf("Content-Type = %q", ct)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		if len(body) != 0 {
			t.Errorf("GET body = %q", body)
		}
		json.NewEncoder(w).Encode(map[string]any{"head": map[string]string{"sha": strings.Repeat("a", 40)}})
	}))
	defer server.Close()
	head, err := (GitHub{URL: server.URL, Token: "secret-token"}).Head(context.Background(), "acme/widget", 7)
	if err != nil || head != strings.Repeat("a", 40) {
		t.Fatalf("head=%s err=%v", head, err)
	}
}

func TestReportingNeverFollowsRedirectOrEchoesResponse(t *testing.T) {
	leaked := false
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { leaked = true }))
	defer target.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", target.URL)
		w.WriteHeader(302)
		fmt.Fprint(w, "secret body")
	}))
	defer source.Close()
	err := (GitHub{URL: source.URL, Token: "secret-token"}).Eyes(context.Background(), "acme/widget", 7)
	if err == nil || leaked || strings.Contains(err.Error(), "secret") || !strings.Contains(err.Error(), "/repos/acme/widget/issues/7/reactions") {
		t.Fatalf("err=%v leaked=%v", err, leaked)
	}
}

func TestRecoveryAmbiguousCreateAndSupersededHistory(t *testing.T) {
	// The server accepted the new Check but the response was lost. Retry must
	// find that attempt, never POST another, and only then remove the old action.
	created, patchedOld := 0, 0
	head := strings.Repeat("a", 40)
	id := CheckExternalID(runID, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "GET":
			items := []any{map[string]any{"id": 1, "external_id": runID, "head_sha": head, "status": "completed", "conclusion": "action_required", "output": Output{Summary: "Codex exhausted its allowance"}, "app": map[string]int{"id": 17}}}
			if created > 0 {
				items = append(items, map[string]any{"id": 2, "external_id": id, "head_sha": head, "status": "in_progress", "app": map[string]int{"id": 17}})
			}
			json.NewEncoder(w).Encode(map[string]any{"check_runs": items})
		case "POST":
			created++
			http.Error(w, "lost response", 502)
		case "PATCH":
			if strings.HasSuffix(r.URL.Path, "/1") {
				patchedOld++
				var body map[string]json.RawMessage
				json.NewDecoder(r.Body).Decode(&body)
				if body["status"] != nil || body["conclusion"] != nil || string(body["actions"]) != "[]" {
					t.Errorf("rewrote historical outcome: %v", body)
				}
				if !strings.Contains(string(body["output"]), "/runs/2") || !strings.Contains(string(body["output"]), "Codex exhausted") {
					t.Error("lost link or history")
				}
			} else {
				fmt.Fprintf(w, `{"id":2,"external_id":%q,"head_sha":%q,"status":"in_progress","app":{"id":17}}`, id, head)
			}
		}
	}))
	defer server.Close()
	g := GitHub{URL: server.URL, AppID: 17}
	check := Check{Name: CheckName, RunID: id, Head: head, Status: "in_progress"}
	if _, err := g.Upsert(context.Background(), "acme/widget", check, 0); err == nil {
		t.Fatal("lost response accepted")
	}
	if patchedOld != 0 {
		t.Fatal("old Check changed before replacement was confirmed")
	}
	if _, err := g.Upsert(context.Background(), "acme/widget", check, 0); err != nil {
		t.Fatal(err)
	}
	if err := g.SupersedePrevious(context.Background(), "acme/widget", head, runID, 1, 2); err != nil {
		t.Fatal(err)
	}
	if created != 1 || patchedOld != 1 {
		t.Fatalf("created=%d patchedOld=%d", created, patchedOld)
	}
}

func TestDuplicateAttemptChecksFailWithoutMutation(t *testing.T) {
	writes := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			writes++
			return
		}
		fmt.Fprintf(w, `{"check_runs":[{"id":1,"external_id":%q,"head_sha":%q,"app":{"id":17}},{"id":2,"external_id":%q,"head_sha":%q,"app":{"id":17}}]}`, CheckExternalID(runID, 1), strings.Repeat("a", 40), CheckExternalID(runID, 1), strings.Repeat("a", 40))
	}))
	defer server.Close()
	_, err := (GitHub{URL: server.URL, AppID: 17}).Upsert(context.Background(), "acme/widget", Check{Name: CheckName, RunID: CheckExternalID(runID, 1), Head: strings.Repeat("a", 40), Status: "in_progress"}, 0)
	if err == nil || writes != 0 {
		t.Fatalf("duplicate was changed: %v writes=%d", err, writes)
	}
}

func TestCheckCreationResponseAndRecordedIDAvoidListLag(t *testing.T) {
	head := strings.Repeat("a", 40)
	current := CheckIdentity{ID: 42, RunID: CheckExternalID(runID, 1), Head: head, Name: CheckName, Status: "in_progress"}
	current.App.ID = 17
	lists, creates, patches := 0, 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/check-runs"):
			lists++
			// Deliberately never reflect the successful creation in list results.
			io.WriteString(w, `{"check_runs":[]}`)
		case r.Method == "POST":
			creates++
			json.NewEncoder(w).Encode(current)
		case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/42"):
			json.NewEncoder(w).Encode(current)
		case r.Method == "PATCH" && strings.HasSuffix(r.URL.Path, "/42"):
			patches++
			json.NewEncoder(w).Encode(current)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL)
			http.Error(w, "unexpected", 400)
		}
	}))
	defer server.Close()
	g := GitHub{URL: server.URL, AppID: 17}
	check := Check{Name: CheckName, RunID: current.RunID, Head: head, Status: "in_progress"}
	created, err := g.Upsert(context.Background(), "acme/widget", check, 0)
	if err != nil || created.ID != 42 {
		t.Fatalf("did not use create response: %+v %v", created, err)
	}
	if _, err = g.Upsert(context.Background(), "acme/widget", check, created.ID); err != nil {
		t.Fatal(err)
	}
	if lists != 1 || creates != 1 || patches != 1 {
		t.Fatalf("lists=%d creates=%d patches=%d", lists, creates, patches)
	}
	// A lagging workflow observation must not reopen or rewrite a terminal Check.
	current.Status = "completed"
	current.Conclusion = "action_required"
	terminal, err := g.Upsert(context.Background(), "acme/widget", check, created.ID)
	if err != nil || terminal.Conclusion != "action_required" || patches != 1 {
		t.Fatalf("terminal regressed: %+v %v patches=%d", terminal, err, patches)
	}
}

func TestCheckUpsertRetriesOnlySafeOperations(t *testing.T) {
	for _, tc := range []struct {
		method                      string
		status, failures, wantCalls int
		success                     bool
	}{
		{"GET", 503, 2, 3, true}, {"PATCH", 502, 2, 3, true},
		{"GET", 503, 3, 3, false}, {"PATCH", 503, 3, 3, false},
		{"GET", 403, 1, 1, false}, {"PATCH", 403, 1, 1, false},
		{"GET", 429, 1, 1, false}, {"PATCH", 422, 1, 1, false},
		{"POST", 503, 1, 1, false},
		// A success status whose body is cut short.
		{"GET", 200, 1, 2, true}, {"PATCH", 200, 1, 2, true}, {"POST", 200, 1, 1, false},
		// The Check arrives whole, then the connection fails.
		{"POST", 201, 1, 1, true},
	} {
		t.Run(fmt.Sprintf("%s-%d-%d", tc.method, tc.status, tc.failures), func(t *testing.T) {
			calls := 0
			check := Check{Name: CheckName, RunID: runID, Head: strings.Repeat("a", 40), Status: "completed", Conclusion: "success"}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == tc.method {
					calls++
					if calls <= tc.failures {
						if tc.status < 300 {
							w.Header().Set("Content-Length", "1000")
						}
						w.WriteHeader(tc.status)
						if tc.status != 201 {
							return
						}
					}
				}
				identity := map[string]any{"id": 42, "external_id": runID, "head_sha": check.Head, "app": map[string]int{"id": 17}}
				if r.Method == "GET" {
					items := []any{identity}
					if tc.method == "POST" {
						items = nil
					}
					json.NewEncoder(w).Encode(map[string]any{"check_runs": items})
					return
				}
				json.NewEncoder(w).Encode(identity)
			}))
			defer server.Close()
			_, err := (GitHub{URL: server.URL, AppID: 17}).Upsert(context.Background(), "acme/widget", check, 0)
			if (err == nil) != tc.success || calls != tc.wantCalls {
				t.Fatalf("calls=%d error=%v", calls, err)
			}
		})
	}
}

func TestCheckReadStopsAtTheCallersDeadline(t *testing.T) {
	var calls atomic.Int32
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); <-release }))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err := (GitHub{URL: server.URL}).Head(ctx, "acme/widget", 1)
	close(release)
	if err == nil || calls.Load() != 1 {
		t.Fatalf("calls=%d error=%v", calls.Load(), err)
	}
}

func TestCheckReceiptsUseAcceptedGitHubFacts(t *testing.T) {
	logs := logctxtest.Capture(t, "reviewstatus")
	reached := make(chan struct{})
	finish := make(chan struct{})
	released := false
	var callbacks atomic.Int32
	head := strings.Repeat("a", 40)
	const execution = "arn:aws:states:us-east-1:123456789012:execution:ReviewMachine:resume-" + runID + "-1"
	const previous = "arn:aws:states:us-east-1:123456789012:execution:ReviewMachine:" + runID
	const privateBody = "private native review content"
	const privateCallback = "https://example.invalid/callback?token=private"
	const secret = "ghp_abcdefghijklmnopqrstuvwxyz0123456789"
	external := CheckExternalID(runID, 1)
	prior := CheckIdentity{ID: 53, Head: head, RunID: runID, Status: "completed", Conclusion: "action_required", Output: Output{Summary: privateBody}}
	prior.App.ID = 17
	current := CheckIdentity{ID: 61, Head: head, RunID: external, Status: "completed", Conclusion: "neutral", Output: Output{Summary: privateBody}, DetailsURL: privateCallback}
	current.App.ID = 17
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && strings.Contains(r.URL.Path, "/commits/"):
			_ = json.NewEncoder(w).Encode(map[string][]CheckIdentity{"check_runs": {prior}})
		case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/61"):
			_ = json.NewEncoder(w).Encode(current)
		case r.Method == "POST":
			callbacks.Add(1)
			close(reached)
			<-finish
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(current)
		case r.Method == "PATCH" && strings.HasSuffix(r.URL.Path, "/53"):
			callbacks.Add(1)
			// Supersession reads no response body; the receipt must not need one.
		default:
			t.Errorf("unexpected HTTP %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	defer func() {
		if !released {
			close(finish)
		}
	}()
	ctx, cancel := context.WithTimeout(logctx.ReviewExecution(t.Context(), execution), 8*time.Second)
	defer cancel()
	github := GitHub{URL: server.URL, AppID: 17, Token: secret}
	check := Check{RunID: external, Head: head, Status: "in_progress", Output: Output{Summary: privateBody}, DetailsURL: privateCallback}
	done := make(chan error, 1)
	go func() {
		_, err := github.Upsert(ctx, "acme/widget", check, 0)
		done <- err
	}()
	select {
	case <-reached:
	case err := <-done:
		t.Fatalf("GitHub write never began: %v", err)
	case <-ctx.Done():
		t.Fatal("GitHub write never reached the fake")
	}
	// The fake is blocked in the mutation. No outcome can have been logged.
	blocked := logctxtest.Lines(t, bytes.Clone(logs.Bytes()))
	last := blocked[len(blocked)-1]
	if last["msg"] != "work_phase" || last["operation"] != "write_github_check" || last["execution_arn"] != nil || last["run_id"] != runID || last["generation"] != float64(1) {
		t.Fatalf("last line before a stalled Check write: %v", last)
	}
	close(finish)
	released = true
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := github.Upsert(ctx, "acme/widget", check, 61); err != nil {
		t.Fatal(err)
	}
	if err := github.SupersedePrevious(logctx.With(ctx, "previous_execution_arn", previous), "acme/widget", head, runID, 1, 61); err != nil {
		t.Fatal(err)
	}
	if callbacks.Load() != 2 {
		t.Fatalf("expected two writes and a no-op, got %d writes", callbacks.Load())
	}
	var receipts []map[string]any
	for _, line := range logctxtest.Lines(t, logs.Bytes()) {
		if line["msg"] == "github_check_receipt" {
			receipts = append(receipts, line)
		}
	}
	wants := []map[string]any{
		{"outcome": "created", "check_id": float64(61), "status": "completed", "conclusion": "neutral"},
		{"outcome": "skipped", "reason": "already_completed", "check_id": float64(61), "status": "completed", "conclusion": "neutral"},
		{"outcome": "superseded", "check_id": float64(53), "status": "completed", "conclusion": "action_required", "previous_execution_arn": previous},
	}
	if len(receipts) != len(wants) {
		t.Fatalf("receipts=%v", receipts)
	}
	for i, fields := range wants {
		fields["execution_arn"], fields["generation"], fields["run_id"] = execution, float64(1), runID
		for field, want := range fields {
			if receipts[i][field] != want {
				t.Errorf("receipt %d %s=%v, want %v", i, field, receipts[i][field], want)
			}
		}
	}
	if credential.Contains(logs.Bytes()) || strings.Contains(logs.String(), privateBody) || strings.Contains(logs.String(), privateCallback) {
		t.Fatalf("Check logs contain private data: %s", logs)
	}
}

func TestCheckReceiptScreensStatusAndRequiresSuccessfulWrite(t *testing.T) {
	const hostileStatus = "https://example.invalid/setup/private-state"
	for _, test := range []struct {
		name string
		code int
	}{
		{"non_enum_status", http.StatusOK},
		{"failed_write", http.StatusBadGateway},
	} {
		t.Run(test.name, func(t *testing.T) {
			logs := logctxtest.Capture(t, "reviewstatus")
			head := strings.Repeat("b", 40)
			var patches atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				response := CheckIdentity{ID: 42, RunID: runID, Head: head, Status: "in_progress"}
				response.App.ID = 17
				switch r.Method {
				case http.MethodGet:
				case http.MethodPatch:
					patches.Add(1)
					response.Status = hostileStatus
					w.WriteHeader(test.code)
				default:
					t.Errorf("unexpected request method: %s", r.Method)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				_ = json.NewEncoder(w).Encode(response)
			}))
			defer server.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			check := Check{RunID: runID, Head: head, Status: "in_progress"}
			_, err := (GitHub{URL: server.URL, AppID: 17}).Upsert(ctx, "acme/widget", check, 42)
			if (err != nil) != (test.code != http.StatusOK) || patches.Load() == 0 {
				t.Fatalf("unexpected Check write: PATCHes=%d err=%v", patches.Load(), err)
			}
			var receipts []map[string]any
			for _, row := range logctxtest.Lines(t, logs.Bytes()) {
				if row["msg"] == "github_check_receipt" {
					receipts = append(receipts, row)
				}
			}
			if test.code != http.StatusOK {
				if len(receipts) != 0 {
					t.Fatalf("failed write produced a receipt: %v", receipts)
				}
				return
			}
			if len(receipts) != 1 || receipts[0]["check_id"] != float64(42) || receipts[0]["outcome"] != "updated" ||
				receipts[0]["status"] != nil || strings.Contains(logs.String(), hostileStatus) {
				t.Fatalf("receipt failed to screen the response status: %s", logs)
			}
		})
	}
}

// GitHub acknowledges a supersession with its headers. Supersession must not
// wait for a response body it does not use.
func TestSupersessionDoesNotWaitForResponseBody(t *testing.T) {
	logs := logctxtest.Capture(t, "reviewstatus")
	head := strings.Repeat("c", 40)
	prior := CheckIdentity{ID: 53, Head: head, RunID: runID, Status: "completed", Conclusion: "failure"}
	prior.App.ID = 17
	stall := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			_ = json.NewEncoder(w).Encode(map[string][]CheckIdentity{"check_runs": {prior}})
		case http.MethodPatch:
			w.Header().Set("Content-Length", "100")
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, `{"id":53`)
			w.(http.Flusher).Flush()
			<-stall
		default:
			t.Errorf("unexpected HTTP %s", r.Method)
		}
	}))
	defer server.Close()
	defer close(stall)
	started := time.Now()
	if err := (GitHub{URL: server.URL, AppID: 17}).SupersedePrevious(t.Context(), "acme/widget", head, runID, 1, 61); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		t.Fatalf("supersession waited %s for a response body", elapsed)
	}
	var receipts []map[string]any
	for _, line := range logctxtest.Lines(t, logs.Bytes()) {
		if line["msg"] == "github_check_receipt" {
			receipts = append(receipts, line)
		}
	}
	if len(receipts) != 1 || receipts[0]["outcome"] != "superseded" || receipts[0]["check_id"] != float64(53) {
		t.Fatalf("receipts=%v", receipts)
	}
}

// A Check MAR rejects for its identity was not a successful write.
func TestRejectedCheckResponseHasNoReceipt(t *testing.T) {
	logs := logctxtest.Capture(t, "reviewstatus")
	head := strings.Repeat("d", 40)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			_ = json.NewEncoder(w).Encode(map[string][]CheckIdentity{"check_runs": {}})
		case http.MethodPost:
			foreign := CheckIdentity{ID: 99, Head: head, RunID: runID, Status: "in_progress"}
			foreign.App.ID = 18
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(foreign)
		default:
			t.Errorf("unexpected HTTP %s", r.Method)
		}
	}))
	defer server.Close()
	_, err := (GitHub{URL: server.URL, AppID: 17}).Upsert(t.Context(), "acme/widget", Check{RunID: runID, Head: head, Status: "in_progress"}, 0)
	if err == nil || !strings.Contains(err.Error(), "unexpected identity") {
		t.Fatalf("err=%v", err)
	}
	if strings.Contains(logs.String(), "github_check_receipt") {
		t.Fatalf("rejected Check produced a receipt: %s", logs)
	}
}
