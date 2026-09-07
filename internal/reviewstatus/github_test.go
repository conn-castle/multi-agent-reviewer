package reviewstatus

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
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
		}
	}))
	defer server.Close()
	g := GitHub{URL: server.URL, Token: "secret-token", AppID: 17}
	if err := g.Upsert(context.Background(), "acme/widget", check); err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatalf("error=%v", err)
	}
	if err := g.Upsert(context.Background(), "acme/widget", check); err != nil {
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
	if err := g.Upsert(context.Background(), "acme/widget", Check{RunID: runID, Head: strings.Repeat("a", 40)}); err != nil {
		t.Fatal(err)
	}
	if gets != 2 || patches != 1 {
		t.Fatalf("gets=%d patches=%d", gets, patches)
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
	if err == nil || leaked || strings.Contains(err.Error(), "secret") {
		t.Fatalf("err=%v leaked=%v", err, leaked)
	}
}
