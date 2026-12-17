//go:build browserfixture

package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/branding"
)

// TestLifecycleBrowserServer serves the update page over the in-memory update
// harness for browser-tests/lifecycle.spec.mjs. /__fixture__/next runs the
// workflow's next step, as the state machine would.
func TestLifecycleBrowserServer(t *testing.T) {
	if os.Getenv("MAR_LIFECYCLE_BROWSER_SERVER") != "1" {
		t.Skip("run by browser-tests/lifecycle.spec.mjs")
	}
	var mu sync.Mutex
	h := newHarness(t)
	stop := make(chan struct{})
	fixture := func(path string) error {
		switch path {
		case "reset":
			h = newHarness(t)
		case "unhealthy":
			h.cloud.unhealthy = "https://webhook.test"
		case "healthy":
			h.cloud.unhealthy = ""
		case "unreadable":
			h.sfn.err = errors.New("simulated DescribeExecution failure")
			h.clock = h.clock.Add(2 * time.Minute)
		case "readable":
			h.sfn.err = nil
		case "next", "start-backup":
			o := h.state().Operation
			if o == nil || o.Phase != "running" {
				return errors.New("no running update")
			}
			step := o.Step
			if finished(*o, step) {
				step = Steps[slices.Index(Steps, step)+1]
			}
			if path == "start-backup" && step != "backup" {
				return fmt.Errorf("expected backup step, got %q", step)
			}
			// The workflow starts Prepare and Pause together; Prepare plans
			// the stack updates, and its image job ends during Back up.
			if o.Step == "prepare" {
				if _, cause := h.step("prepare"); cause != nil {
					_, e := h.fail(cause)
					return e
				}
			}
			if step == "backup" {
				if _, e := h.updater.Worker(context.Background(), h.input("backup")); e != nil {
					return e
				}
				if path == "start-backup" {
					return nil
				}
				h.cloud.complete()
				if _, e := h.updater.Worker(context.Background(), h.input("prepared")); e != nil {
					return e
				}
			}
			if _, cause := h.step(step); cause != nil {
				_, e := h.fail(cause)
				return e
			}
		case "stop":
			close(stop)
		default:
			return fmt.Errorf("unknown fixture action %q", path)
		}
		return nil
	}
	// Keep screenshot-only cases independent of the active workflow fixture.
	resuming := newHarness(t)
	resuming.start(t)
	resuming.through(t, "prepare", "pause", "backup", "apply", "check")
	// Show the recorded step before the worker finishes reopening reviews.
	resuming.store.state.Operation.Step = "resume"
	failed := newHarness(t)
	failed.start(t)
	if _, err := failed.fail(errors.New("Prepare failed: AWS could not build the update image")); err != nil {
		t.Fatal(err)
	}
	// Views that show an installation with no update are independent of the
	// workflow fixture, whatever ran before them.
	available := newHarness(t).page(nil)
	upToDate := newHarness(t).page(ErrUpToDate)
	unavailable := newHarness(t).page(errors.New("the release catalog could not be read"))

	mux := http.NewServeMux()
	mux.HandleFunc("/__fixture__/", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if e := fixture(r.URL.Path[len("/__fixture__/"):]); e != nil {
			http.Error(w, e.Error(), 409)
		}
	})
	// Production serves the journey assets and onboarding's shared stylesheet
	// beside the update page (internal/lifecycleruntime). Without them the
	// page is unstyled. Importing githubonboarding here would be a cycle.
	mux.HandleFunc("/assets/sign-in.js", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFile(w, r, "../management/assets/sign-in.js")
	})
	mux.HandleFunc("/github/setup.css", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFile(w, r, "../githubonboarding/setup.css")
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if branding.ServeHTTP(w, r) {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		_ = r.ParseForm()
		actor := Actor{ID: 1, Login: "owner", CSRF: "csrf"}
		page := h.page(nil)
		if h.state().Binding.Installed == h.target.BundleID {
			page = h.page(ErrUpToDate)
			page.Pending = func(context.Context) (int, error) { return 0, nil }
		}
		switch r.URL.Query().Get("visual") {
		case "sign-in":
			actor, page = Actor{}, available
		case "administrator":
			actor, page = Actor{ID: 2, Login: "administrator", CSRF: "csrf"}, available
		case "up-to-date":
			page = upToDate
		case "unavailable":
			page = unavailable
		case "resume":
			page = resuming.page(nil)
		case "failed":
			page = failed.page(nil)
		}
		page.Serve(w, r, actor)
	})
	listener, e := net.Listen("tcp", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	server := &http.Server{Handler: mux}
	go func() { _ = server.Serve(listener) }()
	fmt.Printf("LIFECYCLE_BROWSER_URL=http://%s\n", listener.Addr())
	<-stop
	_ = server.Shutdown(context.Background())
}
