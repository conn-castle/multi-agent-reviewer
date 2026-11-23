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
		case "next":
			o := h.state().Operation
			if o == nil || o.Phase != "running" {
				return errors.New("no running update")
			}
			step := o.Step
			if finished(*o, step) {
				step = Steps[slices.Index(Steps, step)+1]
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
		h.page(nil).Serve(w, r, Actor{ID: 1, Login: "owner", CSRF: "csrf"})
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
