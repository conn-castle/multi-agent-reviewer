//go:build browserfixture

package management

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/sfn/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/branding"
	"github.com/conn-castle/multi-agent-reviewer/internal/lifecycle"
	"github.com/conn-castle/multi-agent-reviewer/internal/modelcatalog"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

// A bounded, loopback-only test server exercises the embedded production app
// against its actual authenticated handlers and settings store. Synthetic cloud
// boundaries do not contact AWS, GitHub, or any review provider.
func TestWorkspaceBrowserServer(t *testing.T) {
	if os.Getenv("MAR_WORKSPACE_BROWSER_SERVER") != "1" {
		t.Skip("workspace browser server is opt-in")
	}
	if testing.Short() {
		t.Skip("interactive browser fixture")
	}
	f, cloud := connectionFixture(t)
	const accountNumber = "000000000000"
	f.h.Installation = func(context.Context) (branding.Installation, error) {
		return branding.Installation{Account: accountNumber, Region: "us-east-1", Administrator: f.config.Owner.Login}, nil
	}
	f.h.Readiness = func(context.Context) (InstallationStatus, error) {
		return InstallationStatus{Total: 1, Repositories: []Repository{{ID: 42, Name: "acme/widget"}}, SettingsURL: "https://github.com/settings/installations/42"}, nil
	}
	f.h.UpdateSummary = func(context.Context) (lifecycle.Summary, error) {
		return lifecycle.Summary{Installed: "v1.0.0", Available: "v1.2.3", URL: "https://syntheticupdate.lambda-url.us-east-1.on.aws/", Action: "Review update", Ready: true}, nil
	}
	f.h.Licensing = &LicenseConnection{Store: f.store}
	f.store.records["licensing/state"] = Record{License: &licenseState{Installation: "c39b4041-1eb8-4811-9654-23ebd3e24a43", AccountID: qaAccount, Connection: "connected", Use: "commercial", Status: "trial_not_started"}}
	catalog := addCatalog(f, cloud)
	if os.Getenv("MAR_WORKSPACE_BROWSER_FRESH") != "1" {
		for _, provider := range reviewsettings.Providers {
			c := f.h.Connections.forProvider(provider)
			if err := c.Start(context.Background(), "", f.now); err != nil {
				t.Fatal(err)
			}
			record, err := c.current(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			cloud.states[record.Connection.arn()] = types.ExecutionStatusSucceeded
			publishConnectionResult(t, c, *record.Connection)
		}
	}
	f.h.Reviews = &ReviewService{History: &historyFixture{}, Executions: &reviewCloud{}, Pulls: &pullsFixture{}, Machine: "arn:aws:states:us-east-1:" + accountNumber + ":stateMachine:Reviews", Bucket: "mar-artifacts"}
	session := f.login(t)
	stop := make(chan struct{})
	var once sync.Once
	var requests sync.Mutex
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Lock()
		defer requests.Unlock()
		if r.URL.Path == "/__fixture__/account/unlink" || r.URL.Path == "/__fixture__/account/approve" {
			record := f.store.records["licensing/state"]
			record.License.Connection = "unlinked"
			if strings.HasSuffix(r.URL.Path, "/approve") {
				record.License.Connection = "connected"
			}
			f.store.records["licensing/state"] = record
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.URL.Path == "/__fixture__/catalog/complete" {
			for provider, row := range catalog.rows {
				if row.Pending != nil {
					options := reviewerOptionCatalog[provider]
					models := append([]string{}, options.Models...)
					if provider == "codex" {
						models = append(models, "fresh-codex-model")
					}
					choices := modelcatalog.Choices{Models: models, Efforts: options.Efforts}
					if err := catalog.Complete(r.Context(), *row.Pending, &choices, "", f.now); err != nil {
						http.Error(w, "Catalog completion failed", 500)
						return
					}
				}
			}
			w.WriteHeader(204)
			return
		}
		if r.URL.Path == "/__fixture__/stop" {
			w.WriteHeader(204)
			once.Do(func() { close(stop) })
			return
		}
		if r.URL.Path == "/__fixture__/session" {
			http.SetCookie(w, session)
			http.Redirect(w, r, "/", 303)
			return
		}
		// A failed sign-in task leaves no connected receipt.
		if strings.HasPrefix(r.URL.Path, "/__fixture__/fail/") {
			c := f.h.Connections.forProvider(strings.TrimPrefix(r.URL.Path, "/__fixture__/fail/"))
			if c == nil {
				http.NotFound(w, r)
				return
			}
			record, err := c.current(r.Context())
			if err != nil || record.Connection == nil {
				http.Error(w, "No connection attempt", 409)
				return
			}
			cloud.mu.Lock()
			cloud.states[record.Connection.arn()] = types.ExecutionStatusFailed
			cloud.mu.Unlock()
			w.WriteHeader(204)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/__fixture__/complete/") {
			provider := strings.TrimPrefix(r.URL.Path, "/__fixture__/complete/")
			c := f.h.Connections.forProvider(provider)
			if c == nil {
				http.NotFound(w, r)
				return
			}
			record, err := c.current(r.Context())
			if err != nil || record.Connection == nil {
				http.Error(w, "No connection attempt", 409)
				return
			}
			cloud.mu.Lock()
			cloud.states[record.Connection.arn()] = types.ExecutionStatusSucceeded
			cloud.mu.Unlock()
			handoff, err := c.handoff(*record.Connection)
			if err == nil {
				if record.Connection.Operation == "disconnect" {
					err = handoff.PublishDisconnected(r.Context())
				} else {
					err = handoff.PublishConnected(r.Context())
				}
			}
			if err != nil {
				http.Error(w, "Could not complete synthetic provider operation", 500)
				return
			}
			w.WriteHeader(204)
			return
		}
		// Map only this loopback origin to the fixture’s valid HTTPS origin.
		// Cross-origin requests retain their original Origin and are rejected.
		if r.Header.Get("Origin") == server.URL {
			r.Header.Set("Origin", f.config.Origin)
		}
		f.h.ServeHTTP(w, r)
	}))
	defer server.Close()
	fmt.Println("WORKSPACE_BROWSER_URL=" + server.URL)
	select {
	case <-stop:
	case <-time.After(4 * time.Minute):
		t.Fatal("workspace browser fixture exceeded its bound")
	}
}
