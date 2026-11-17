package lifecycle_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/sfn"
	. "github.com/conn-castle/multi-agent-reviewer/internal/lifecycle"
	"github.com/conn-castle/multi-agent-reviewer/internal/maintenance"
	"github.com/conn-castle/multi-agent-reviewer/internal/management"
)

func TestIndependentPageUsesSharedOwnerSessionOriginAndCSRFBoundary(t *testing.T) {
	store, api := localStore(t)
	ctx := context.Background()
	native := &nativeExecutions{executions: map[string]*sfn.DescribeExecutionOutput{}}
	c := Controller{Store: store, SFN: native, Machine: "arn:aws:states:us-east-1:111122223333:stateMachine:Lifecycle"}
	target := fixtureCandidate()
	target.Compatibility.Notes = "Release notes from the qualified catalog."
	page := HTTP{Controller: c, Target: func(context.Context) (Candidate, error) { return target, nil }}
	authStore := management.DynamoStore{API: api, Table: store.Table}
	config := management.Config{ClientID: "client", ClientSecret: "secret", Origin: "https://lifecycle.test", Owner: management.User{ID: 1, Login: "owner", Type: "User"}, Generation: strings.Repeat("g", 43)}
	handler := management.Handler{Store: authStore, GitHub: management.NewGitHub(), Config: func(context.Context) (management.Config, error) { return config, nil }, PrivatePage: func(w http.ResponseWriter, r *http.Request, _ management.Config, s management.Record) {
		page.Serve(w, r, Actor{ID: s.User.ID, Login: s.User.Login, CSRF: s.CSRF})
	}}
	createSession := func(id int64, token string) {
		t.Helper()
		user := management.User{ID: id, Login: "owner", Type: "User"}
		grant := "owner"
		if id != 1 {
			user.Login = "admin"
			grant = strings.Repeat("x", 43)
			if e := authStore.Create(ctx, "grants:"+config.Generation, strconv.FormatInt(id, 10), management.Record{User: user, Grant: grant}); e != nil {
				t.Fatal(e)
			}
		}
		sum := sha256.Sum256([]byte(token))
		if e := authStore.Create(ctx, "session:"+base64.RawURLEncoding.EncodeToString(sum[:]), "value", management.Record{User: user, Generation: config.Generation, Grant: grant, CSRF: strings.Repeat("s", 43), Expires: time.Now().Add(time.Hour).Unix()}); e != nil {
			t.Fatal(e)
		}
	}
	ownerToken, adminToken := strings.Repeat("o", 43), strings.Repeat("a", 43)
	createSession(1, ownerToken)
	createSession(9, adminToken)
	request := func(method, path, token, origin string, form url.Values) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, "https://lifecycle.test"+path, strings.NewReader(form.Encode()))
		if method == "POST" {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.Header.Set("Origin", origin)
		}
		if token != "" {
			req.AddCookie(&http.Cookie{Name: "__Host-mar-session", Value: token})
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w
	}
	if w := request("GET", "/", "", "", nil); w.Code != 200 || !strings.Contains(w.Body.String(), "Sign in with GitHub") || strings.Contains(w.Body.String(), "Start update") {
		t.Fatalf("independent sign-in=%d %s", w.Code, w.Body.String())
	}
	if w := request("GET", "/", ownerToken, "", nil); w.Code != 200 || !strings.Contains(w.Body.String(), "Start update") || !strings.Contains(w.Body.String(), "Prepare update") || strings.Count(w.Body.String(), `class="milestones"`) != 1 || !strings.Contains(w.Body.String(), target.Compatibility.Notes) {
		t.Fatalf("owner page=%d %s", w.Code, w.Body.String())
	}
	if native.starts != 0 {
		t.Fatal("reading status started an update")
	}
	if w := request("GET", "/", adminToken, "", nil); w.Code != 200 || strings.Contains(w.Body.String(), ">Start update</button>") || !strings.Contains(w.Body.String(), "read-only update status") && !strings.Contains(w.Body.String(), "Administrator access permits viewing status") {
		t.Fatalf("admin page=%d %s", w.Code, w.Body.String())
	}
	st, _ := store.Read(ctx)
	form := url.Values{"csrf": {strings.Repeat("s", 43)}, "revision": {strconv.FormatInt(st.Revision, 10)}, "readiness": {Readiness(st, target)}}
	for _, test := range []struct{ token, origin, csrf string }{{ownerToken, "https://other.test", strings.Repeat("s", 43)}, {ownerToken, config.Origin, "bad"}, {adminToken, config.Origin, strings.Repeat("s", 43)}} {
		form.Set("csrf", test.csrf)
		if w := request("POST", "/actions/start", test.token, test.origin, form); w.Code != 403 {
			t.Fatalf("unauthorized action=%d %s", w.Code, w.Body.String())
		}
	}
	if native.starts != 0 {
		t.Fatal("unauthorized action started AWS work")
	}
	form.Set("csrf", strings.Repeat("s", 43))
	form.Set("readiness", "stale")
	if w := request("POST", "/actions/start", ownerToken, config.Origin, form); w.Code != 409 {
		t.Fatalf("stale start=%d", w.Code)
	}
	form.Set("readiness", Readiness(st, target))
	if w := request("POST", "/actions/start", ownerToken, config.Origin, form); w.Code != 303 {
		t.Fatalf("owner start=%d %s", w.Code, w.Body.String())
	}
	if native.starts != 1 {
		t.Fatal("explicit start did not start exactly one execution")
	}
}

func TestUnresolvedRecoveryPagesNeverFetchCatalogAndCompletedStatusIsConsistent(t *testing.T) {
	store, _ := localStore(t)
	ctx := context.Background()
	before, _ := store.Read(ctx)
	after := before
	after.AdmissionOpen = false
	after.WritersOpen = false
	after.Operation = &Operation{ID: strings.Repeat("e", 64), Execution: "owned", Phase: "apply_failed", ApplyStarted: true, Hold: true, Target: fixtureCandidate().Pinned()}
	if e := store.Save(ctx, before, after); e != nil {
		t.Fatal(e)
	}
	calls := 0
	page := HTTP{Controller: Controller{Store: store}, Target: func(context.Context) (Candidate, error) {
		calls++
		return Candidate{}, errors.New("synthetic catalog outage")
	}}
	for _, path := range []string{"/", "/guide", "/api/status"} {
		w := httptest.NewRecorder()
		page.Serve(w, httptest.NewRequest("GET", "https://lifecycle.test"+path, nil), Actor{ID: 1})
		if w.Code != 200 {
			t.Fatalf("recovery path %s failed during vendor outage: %d", path, w.Code)
		}
	}
	if calls != 0 {
		t.Fatal("unresolved recovery depends on vendor availability")
	}
	before, _ = store.Read(ctx)
	after = before
	after.Operation.Phase = "complete"
	after.Operation.Hold = false
	after.AdmissionOpen = true
	after.WritersOpen = true
	if e := store.Save(ctx, before, after); e != nil {
		t.Fatal(e)
	}
	w := httptest.NewRecorder()
	page.Serve(w, httptest.NewRequest("GET", "https://lifecycle.test/", nil), Actor{ID: 1})
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Update complete.") || strings.Contains(w.Body.String(), "Update unavailable:") {
		t.Fatal("completed status contradicts its verified operation")
	}
}

func TestIndependentHTTPProjectsSafeProgressAndKeepsHistoricalCancellationReadable(t *testing.T) {
	store, api := localStore(t)
	ctx := context.Background()
	page := HTTP{Controller: Controller{Store: store}, Target: func(context.Context) (Candidate, error) { return fixtureCandidate(), nil }}
	read := func(path string) string {
		t.Helper()
		w := httptest.NewRecorder()
		page.Serve(w, httptest.NewRequest("GET", "https://lifecycle.test"+path, nil), Actor{ID: 1})
		if w.Code != 200 {
			t.Fatalf("%s: %d", path, w.Code)
		}
		return w.Body.String()
	}
	before, _ := store.Read(ctx)
	after := before
	after.Operation = &Operation{ID: strings.Repeat("e", 64), Phase: "prepare", Target: fixtureCandidate().Pinned(), Native: map[string]string{"prepare-index": "1", "sql-input/verify": "SENSITIVE_CONFIG"}, Subphase: "SENSITIVE_SUBPHASE"}
	if err := store.Save(ctx, before, after); err != nil {
		t.Fatal(err)
	}
	// This fixture changes only retained progress data, deliberately leaving
	// phase and revision alone to exercise the public status projection.
	writeProgress := func(st State) {
		t.Helper()
		raw, err := json.Marshal(st)
		if err != nil {
			t.Fatal(err)
		}
		_, err = api.UpdateItem(ctx, &dynamodb.UpdateItemInput{
			TableName: aws.String(store.Table), Key: maintenance.Key(maintenance.Control),
			UpdateExpression: aws.String("SET #data = :data"), ConditionExpression: aws.String("revision = :revision"),
			ExpressionAttributeNames:  map[string]string{"#data": "data"},
			ExpressionAttributeValues: map[string]dtypes.AttributeValue{":data": maintenance.S(string(raw)), ":revision": maintenance.N(st.Revision)},
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	checkProgress := func(st State, want string) {
		t.Helper()
		writeProgress(st)
		raw := read("/api/status")
		var status struct {
			Revision        int64 `json:"revision"`
			Phase, Progress string
		}
		if err := json.Unmarshal([]byte(raw), &status); err != nil {
			t.Fatal(err)
		}
		if status.Revision != st.Revision || status.Phase != st.Operation.Phase || !strings.Contains(status.Progress, want) {
			t.Fatalf("progress changed phase/revision or lost %q: %s", want, raw)
		}
		body := read("/")
		if !strings.Contains(body, status.Progress) || strings.Contains(body, "SENSITIVE_") || strings.Contains(raw, "SENSITIVE_") || strings.Contains(raw, "sql-input") {
			t.Fatal("page/status lost safe progress or exposed retained inputs")
		}
	}
	st, _ := store.Read(ctx)
	for _, count := range []string{"1", "2"} {
		st.Operation.Native["prepare-index"] = count
		checkProgress(st, "Review tools prepared: "+count+" of ")
	}
	st.Operation.Phase, st.Operation.Hold = "backup", true
	st.Operation.Source = st.Binding
	st.AdmissionOpen, st.WritersOpen = false, false
	if err := store.Save(ctx, st, st); err != nil {
		t.Fatal(err)
	}
	st, _ = store.Read(ctx)
	checkProgress(st, "Recording the installation before backup.")
	m := NewBackup(*st.Operation, []BackupResource{
		{Kind: "aurora", Status: "available", Source: "cluster", Copy: "snapshot"},
		{Kind: "dynamodb", Status: "AVAILABLE", Source: "table", Copy: "table-copy"},
		{Kind: "efs", Status: "COMPLETED", Source: "filesystem", Copy: "filesystem-copy"},
		{Kind: "s3", Status: "COPYING", Source: "bucket", Copy: "bucket-copy"},
		{Kind: "s3", Status: "COMPLETED", Source: "old-bucket", Copy: "old-copy", Superseded: true},
	}, time.Now().UTC())
	st.Operation.Backup = &m
	m.SourceKey = "SENSITIVE_SOURCE_RECEIPT"
	checkProgress(st, "Recording review history before backup.")
	st.Operation.BaselineKey, m.BaselineKey = "SENSITIVE_HISTORY_RECEIPT", "SENSITIVE_HISTORY_RECEIPT"
	checkProgress(st, "Recording saved credentials before backup.")
	st.Operation.Native["efs-baseline"], m.CredentialKey = "SENSITIVE_EFS_RECEIPT", "SENSITIVE_EFS_RECEIPT"
	checkProgress(st, "Recording stored artifacts before backup.")
	st.Operation.Native["inventory-page"] = "1"
	checkProgress(st, "Recording stored artifacts. Batches recorded: 1.")
	st.Operation.Native["inventory-page"] = "2"
	checkProgress(st, "Recording stored artifacts. Batches recorded: 2.")
	m.InventoryKey = "SENSITIVE_INVENTORY_RECEIPT"
	checkProgress(st, "Saving encrypted settings.")
	m.ConfigurationKey = "SENSITIVE_SETTINGS_RECEIPT"
	checkProgress(st, "Backup copies ready: 3 of 4.")
	m.Resources[3].Status = "COMPLETED"
	checkProgress(st, "Backup copies ready: 4 of 4. Checking backup coverage.")
	m.Complete = true // Missing queue provenance still makes the full backup unusable.
	if m.Usable() == nil {
		t.Fatal("copy completion bypassed backup provenance")
	}
	checkProgress(st, "Backup copies ready: 4 of 4. Checking backup coverage.")
	m.QueueWatermark = "SENSITIVE_QUEUE_RECEIPT"
	if err := m.Usable(); err != nil {
		t.Fatal(err)
	}
	checkProgress(st, "Backup verified. Preparing the update plan.")
	m.Resources[2].Status = "available" // EFS needs COMPLETED, not another provider's spelling.
	checkProgress(st, "Backup copies ready: 3 of 4.")
	m.Resources[2].Status = "COMPLETED"
	m.Resources[1].Deleted = true
	checkProgress(st, "Backup copies ready: 3 of 4.")
	m.Resources[1].Deleted = false
	st.Operation.Phase = "verify"
	if err := store.Save(ctx, st, st); err != nil {
		t.Fatal(err)
	}
	st, _ = store.Read(ctx)
	st.Operation.Native["verified-unrelated"] = "true"
	st.Operation.Native["verified-configuration"] = "false"
	checkProgress(st, "Preservation checks passed: 0 of 5. Checking review history.")
	for i, check := range []struct{ key, work string }{
		{"verified-sql", "Checking saved credentials."},
		{"verified-efs", "Checking stored artifacts."},
		{"verified-storage", "Checking encrypted settings."},
		{"verified-configuration", "Checking a test review."},
		{"verified-fixture", "Checking installation health."},
	} {
		value := "SENSITIVE_VERIFICATION_RECEIPT"
		if check.key == "verified-configuration" {
			value = "true"
		}
		st.Operation.Native[check.key] = value
		checkProgress(st, fmt.Sprintf("Preservation checks passed: %d of 5. %s", i+1, check.work))
	}
	if body := read("/"); strings.Contains(body, "<h2 id=\"current-title\">Update complete.") || !strings.Contains(body, "Verifying before reopening.") {
		t.Fatal("five preservation receipts bypassed final native health checks")
	}
	retained, err := store.Read(ctx)
	if err != nil || retained.AdmissionOpen || retained.WritersOpen || !retained.Operation.Hold || retained.Operation.VerificationKey != "" {
		t.Fatal("displaying preservation receipts changed native completion gates", err)
	}

	next := regexp.MustCompile(`<dt>Next</dt><dd>.*?<span>([^<]+)</span>`)
	for _, phase := range []string{"prepare", "prepare_failed", "drain", "backup", "plan", "plan_failed", "backup_failed", "apply", "apply_failed", "verify", "checks_failed", "canceled"} {
		before, _ = store.Read(ctx)
		after = before
		after.Operation.Phase = phase
		after.AdmissionOpen = phase == "prepare" || phase == "prepare_failed" || phase == "canceled"
		if err := store.Save(ctx, before, after); err != nil {
			t.Fatal(err)
		}
		body := read("/")
		if !next.MatchString(body) || strings.Contains(body, "/actions/cancel") || strings.Contains(body, "cancel the update") {
			t.Fatalf("%s lost Next or offers cancellation", phase)
		}
		if phase == "canceled" && !strings.Contains(body, "Update canceled. No release changes were applied.") {
			t.Fatal("historical cancellation lost its explanation")
		}
	}
	before, _ = store.Read(ctx)
	after = before
	after.Operation.Phase, after.Operation.Cancel = "drain", true
	if err := store.Save(ctx, before, after); err != nil {
		t.Fatal(err)
	}
	if body := read("/"); !strings.Contains(body, "Canceling update.") || !next.MatchString(body) {
		t.Fatal("pending cancellation lost readable status")
	}
}
