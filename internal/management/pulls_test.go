package management

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type pullServer struct {
	full, revalidated atomic.Int32
	status            atomic.Int32
	noETag            atomic.Bool
	state             atomic.Value
	release           chan struct{}
}

func newPullClient(t *testing.T, server *pullServer) (*PullClient, *time.Time) {
	t.Helper()
	server.status.Store(200)
	server.state.Store("open")
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/acme/widget/pulls/7" || r.Header.Get("Authorization") != "Bearer synthetic-installation-token" {
			http.Error(w, "unexpected request", 400)
			return
		}
		if server.release != nil {
			<-server.release
		}
		if status := int(server.status.Load()); status != 200 {
			server.full.Add(1)
			w.WriteHeader(status)
			return
		}
		etag := `"` + server.state.Load().(string) + `"`
		if r.Header.Get("If-None-Match") == etag {
			server.revalidated.Add(1)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		server.full.Add(1)
		if !server.noETag.Load() {
			w.Header().Set("ETag", etag)
		}
		_, _ = w.Write([]byte(`{"number":7,"title":"Fix session expiry","state":"` + server.state.Load().(string) + `","user":{"login":"contributor"},"head":{"ref":"fix/session"}}`))
	}))
	t.Cleanup(api.Close)
	now := time.Date(2026, 10, 24, 12, 0, 0, 0, time.UTC)
	client := &PullClient{HTTP: api.Client(), APIURL: api.URL, PrivateKey: func(context.Context) (string, error) {
		t.Fatal("test token was not used")
		return "", nil
	}, Now: func() time.Time { return now }}
	client.tokens = map[string]pullToken{"acme/widget": {"synthetic-installation-token", now.Add(time.Hour)}}
	return client, &now
}

func TestPullMetadataDedupesConcurrentRowsAndCachesPolls(t *testing.T) {
	server := &pullServer{release: make(chan struct{})}
	client, now := newPullClient(t, server)
	var wg sync.WaitGroup
	results := make([]PullRequest, 25)
	errs := make([]error, 25)
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = client.Get(context.Background(), "acme/widget", 7)
		}(i)
	}
	// Let every row join the in-flight read before GitHub answers.
	time.Sleep(50 * time.Millisecond)
	close(server.release)
	wg.Wait()
	for i := range results {
		if errs[i] != nil || results[i].Title != "Fix session expiry" || results[i].State != "open" {
			t.Fatalf("row %d: %+v %v", i, results[i], errs[i])
		}
	}
	if server.full.Load() != 1 {
		t.Fatalf("25 identical rows made %d GitHub reads", server.full.Load())
	}
	// The next 15-second poll is served from memory.
	*now = now.Add(15 * time.Second)
	if _, err := client.Get(context.Background(), "acme/widget", 7); err != nil || server.full.Load()+server.revalidated.Load() != 1 {
		t.Fatalf("poll within the fresh window called GitHub: %v", err)
	}
	// After the fresh window the entry is revalidated conditionally.
	*now = now.Add(pullFresh)
	if _, err := client.Get(context.Background(), "acme/widget", 7); err != nil || server.revalidated.Load() != 1 || server.full.Load() != 1 {
		t.Fatalf("stale entry was not revalidated with its ETag: full=%d 304=%d %v", server.full.Load(), server.revalidated.Load(), err)
	}
	// Current always confirms with GitHub, and observes a changed state.
	server.state.Store("closed")
	current, err := client.Current(context.Background(), "acme/widget", 7)
	if err != nil || current.State != "closed" || server.full.Load() != 2 {
		t.Fatalf("current state was served from cache: %+v %v", current, err)
	}
	// An entry past its expiry is dropped rather than revalidated.
	*now = now.Add(pullExpiry)
	if _, err := client.Get(context.Background(), "acme/widget", 7); err != nil || server.full.Load() != 3 || server.revalidated.Load() != 1 {
		t.Fatalf("expired entry was reused: full=%d 304=%d %v", server.full.Load(), server.revalidated.Load(), err)
	}
}

func TestPullMetadataNeverServesAFailedReadAsSuccess(t *testing.T) {
	server := &pullServer{}
	client, now := newPullClient(t, server)
	if _, err := client.Get(context.Background(), "acme/widget", 7); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(pullFresh)
	// Access revoked or GitHub failing: the cached entry is not a fallback.
	server.status.Store(404)
	if _, err := client.Get(context.Background(), "acme/widget", 7); err == nil {
		t.Fatal("failed revalidation returned cached metadata")
	}
	if _, err := client.Get(context.Background(), "acme/widget", 7); err == nil {
		t.Fatal("failure was cached as success")
	}
	if server.full.Load() != 3 {
		t.Fatalf("failed reads were not retried: %d", server.full.Load())
	}
	server.status.Store(200)
	if pr, err := client.Get(context.Background(), "acme/widget", 7); err != nil || pr.Title == "" || server.full.Load() != 4 {
		t.Fatalf("recovery after failure: %+v %v", pr, err)
	}
}

func TestPullMetadataCacheIsBounded(t *testing.T) {
	client := &PullClient{}
	for i := 0; i < pullEntries+10; i++ {
		client.store("acme/widget#"+time.Duration(i).String(), PullRequest{Number: i + 1}, `"etag"`)
	}
	if len(client.pulls) != pullEntries {
		t.Fatalf("cache grew to %d entries", len(client.pulls))
	}
}

func TestPullMetadataWithoutETagStillServesItsFreshWindow(t *testing.T) {
	server := &pullServer{}
	client, now := newPullClient(t, server)
	server.noETag.Store(true)
	for i := 0; i < 3; i++ {
		if _, err := client.Get(context.Background(), "acme/widget", 7); err != nil {
			t.Fatal(err)
		}
	}
	if server.full.Load() != 1 {
		t.Fatalf("an ETag-less response was not cached: %d reads", server.full.Load())
	}
	// After the fresh window it is refetched unconditionally, never as a 304.
	*now = now.Add(pullFresh)
	if _, err := client.Get(context.Background(), "acme/widget", 7); err != nil || server.full.Load() != 2 || server.revalidated.Load() != 0 {
		t.Fatalf("stale ETag-less entry: full=%d 304=%d %v", server.full.Load(), server.revalidated.Load(), err)
	}
}

func TestPullTokenMintingNeverBlocksCachedMetadataAndIsShared(t *testing.T) {
	server := &pullServer{}
	client, _ := newPullClient(t, server)
	if _, err := client.Get(context.Background(), "acme/widget", 7); err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	var keys atomic.Int32
	client.PrivateKey = func(context.Context) (string, error) {
		keys.Add(1)
		<-release
		return "", errors.New("private key unavailable")
	}
	var wg sync.WaitGroup
	errs := make([]error, 5)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = client.token(context.Background(), "acme/other")
		}(i)
	}
	// A slow mint for another repository does not hold the cache lock.
	done := make(chan error, 1)
	go func() {
		_, err := client.Get(context.Background(), "acme/widget", 7)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cached metadata waited on token minting")
	}
	// Let every token request join the in-flight mint before it completes.
	time.Sleep(100 * time.Millisecond)
	close(release)
	wg.Wait()
	for i, err := range errs {
		if err == nil {
			t.Fatalf("token request %d succeeded without a key", i)
		}
	}
	if keys.Load() != 1 {
		t.Fatalf("concurrent token requests made %d private-key reads", keys.Load())
	}
	// A failed mint is not cached: the next request tries again.
	if _, err := client.token(context.Background(), "acme/other"); err == nil || keys.Load() != 2 {
		t.Fatalf("failed mint was cached: %v keys=%d", err, keys.Load())
	}
}

func TestPullListReturnsOnlyValidOpenPullRequests(t *testing.T) {
	var body atomic.Value
	var status atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/acme/widget/pulls" || r.URL.Query().Get("state") != "open" || r.URL.Query().Get("per_page") != "100" {
			http.Error(w, "unexpected request", 400)
			return
		}
		w.WriteHeader(int(status.Load()))
		_, _ = w.Write([]byte(body.Load().(string)))
	}))
	defer api.Close()
	now := time.Now()
	client := &PullClient{HTTP: api.Client(), APIURL: api.URL, PrivateKey: func(context.Context) (string, error) { return "", errors.New("unused") }}
	client.tokens = map[string]pullToken{"acme/widget": {"synthetic-installation-token", now.Add(time.Hour)}}
	for _, tc := range []struct {
		name, body string
		status     int32
		valid      bool
	}{
		{"open pull requests", `[{"number":7,"title":"Fix","state":"open","user":{"login":"a"},"head":{"ref":"b"}}]`, 200, true},
		{"empty", `[]`, 200, true},
		{"rejected", `{"message":"Not Found"}`, 404, false},
		{"closed in an open listing", `[{"number":7,"title":"Fix","state":"closed"}]`, 200, false},
		{"missing title", `[{"number":7,"title":"","state":"open"}]`, 200, false},
		{"invalid number", `[{"number":0,"title":"Fix","state":"open"}]`, 200, false},
		{"malformed", `[{"number":`, 200, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body.Store(tc.body)
			status.Store(tc.status)
			pulls, err := client.List(context.Background(), "acme/widget")
			if (err == nil) != tc.valid {
				t.Fatalf("List: %v %v", pulls, err)
			}
			if tc.valid && pulls == nil {
				t.Fatal("an empty listing must be an empty list, not null")
			}
			for _, pr := range pulls {
				if pr.State != "open" || pr.Repo != "acme/widget" {
					t.Fatalf("listed pull request: %+v", pr)
				}
			}
		})
	}
}
