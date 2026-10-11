package reviewstatus

import (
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
	gets, patches := 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "PATCH" {
			patches++
			if !strings.HasSuffix(r.URL.Path, "/123") {
				t.Errorf("updated wrong check %s", r.URL.Path)
			}
			fmt.Fprintf(w, `{"id":123,"external_id":%q,"head_sha":%q,"app":{"id":17}}`, runID, strings.Repeat("a", 40))
			return
		}
		gets++
		if r.URL.Query().Get("filter") != "all" || r.URL.Query().Get("check_name") != CheckName {
			t.Error("check lookup could omit existing checks")
		}
		items := []any{}
		if r.URL.Query().Get("page") == "1" {
			for i := 0; i < 100; i++ {
				items = append(items, map[string]any{"id": i + 1, "external_id": runID, "head_sha": strings.Repeat("a", 40), "app": map[string]int{"id": 99}})
			}
		} else {
			items = append(items, map[string]any{"id": 123, "external_id": runID, "head_sha": strings.Repeat("a", 40), "app": map[string]int{"id": 17}})
		}
		json.NewEncoder(w).Encode(map[string]any{"check_runs": items})
	}))
	defer server.Close()
	g := GitHub{URL: server.URL, AppID: 17}
	if _, err := g.Upsert(context.Background(), "acme/widget", Check{RunID: runID, Head: strings.Repeat("a", 40)}, 0); err != nil {
		t.Fatal(err)
	}
	if gets != 2 || patches != 1 {
		t.Fatalf("gets=%d patches=%d", gets, patches)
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
	} {
		t.Run(fmt.Sprintf("%s-%d-%d", tc.method, tc.status, tc.failures), func(t *testing.T) {
			calls := 0
			check := Check{Name: CheckName, RunID: runID, Head: strings.Repeat("a", 40), Status: "completed", Conclusion: "success"}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == tc.method {
					calls++
					if calls <= tc.failures {
						w.WriteHeader(tc.status)
						return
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

func TestCheckReadTimeoutIsNotRetried(t *testing.T) {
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
