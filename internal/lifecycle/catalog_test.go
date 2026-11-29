package lifecycle

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/conn-castle/multi-agent-reviewer/internal/install"
)

type publishedRelease struct {
	bundle  install.Bundle
	entry   CatalogEntry
	payload []byte
}

// catalogServer publishes releases newest first, as /api/releases does.
func catalogServer(t *testing.T, protocol string, releases ...publishedRelease) (*httptest.Server, Catalog) {
	t.Helper()
	mux := http.NewServeMux()
	var server *httptest.Server
	doc := CatalogDocument{Protocol: protocol}
	for i, r := range releases {
		path := "/release-" + r.bundle.Version + ".json"
		payload := r.payload
		mux.HandleFunc(path, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(payload) })
		releases[i].entry.Release.URL = "PLACEHOLDER" + path
		doc.Entries = append(doc.Entries, releases[i].entry)
	}
	mux.HandleFunc("/api/releases", func(w http.ResponseWriter, _ *http.Request) {
		raw, _ := json.Marshal(doc)
		_, _ = w.Write([]byte(strings.ReplaceAll(string(raw), "PLACEHOLDER", server.URL)))
	})
	server = httptest.NewTLSServer(mux)
	t.Cleanup(server.Close)
	return server, Catalog{HTTP: server.Client(), URL: server.URL + "/api/releases"}
}

func release(version, schema string, withdrawn bool) publishedRelease {
	b := fixtureBundle()
	b.Version, b.Schema = version, schema
	raw, _ := json.Marshal(b)
	sum := sha256.Sum256(raw)
	return publishedRelease{bundle: b, payload: raw, entry: CatalogEntry{Version: version, BundleID: b.ID(), Withdrawn: withdrawn, Release: ObjectRef{SHA256: hex.EncodeToString(sum[:]), Bytes: int64(len(raw))}, Worker: ObjectRef{URL: "https://releases.test/worker", SHA256: b.NativeWorkerSHA, Bytes: 100}}}
}

func TestCatalogOffersSteppingStoneReleasesAndValidatesSchemas(t *testing.T) {
	ctx := context.Background()
	schema1 := strings.Repeat("1", 64)
	schema2 := strings.Repeat("2", 64)
	installed := Binding{Installed: strings.Repeat("c", 64), Schema: schema1}

	// From an older install absent from the catalog, offer the oldest non-withdrawn
	// stepping-stone release first, then advance sequentially while skipping withdrawn.
	_, c := catalogServer(t, Protocol, release("v1.3.0", schema1, true), release("v1.2.0", schema1, false), release("v1.1.0", schema1, false))
	target, e := c.Latest(ctx, installed)
	if e != nil || target.Version != "v1.1.0" || target.Schema != schema1 {
		t.Fatalf("first stepping-stone release wrong: %+v %v", target, e)
	}
	if _, e = c.Bundle(ctx, target); e != nil {
		t.Fatalf("accepted release could not be fetched again: %v", e)
	}
	installed.Installed = target.BundleID
	target, e = c.Latest(ctx, installed)
	if e != nil || target.Version != "v1.2.0" || target.Schema != schema1 {
		t.Fatalf("second stepping-stone release wrong: %+v %v", target, e)
	}
	installed.Installed = target.BundleID
	if _, e = c.Latest(ctx, installed); !errors.Is(e, ErrUpToDate) {
		t.Fatalf("installed newest non-withdrawn release not reported up to date: %v", e)
	}

	// Stepping-stone through R1 (same schema) before R2 (cross-schema) without skipping R1.
	r2 := release("v2.0.0", schema2, false)
	r1 := release("v1.5.0", schema1, false)
	alpha := release("v1.4.0", schema1, false)
	_, c = catalogServer(t, Protocol, r2, r1, alpha)
	target, e = c.Latest(ctx, Binding{Installed: alpha.entry.BundleID, Schema: schema1})
	if e != nil || target.Version != "v1.5.0" {
		t.Fatalf("did not offer R1 stepping-stone before R2: %+v %v", target, e)
	}
	target, e = c.Latest(ctx, Binding{Installed: r1.entry.BundleID, Schema: schema1})
	if e != nil || target.Version != "v2.0.0" || target.Schema != schema2 {
		t.Fatalf("cross-schema transition from R1 to R2 refused: %+v %v", target, e)
	}

	// Invalid non-64-hex installed schema is rejected.
	if _, e = c.Latest(ctx, Binding{Installed: strings.Repeat("c", 64), Schema: "schema0"}); e == nil || !strings.Contains(e.Error(), "invalid database schema") {
		t.Fatalf("invalid installed schema accepted: %v", e)
	}

	// When all entries are withdrawn (and installed release is not in catalog), fail with no release published.
	_, c = catalogServer(t, Protocol, release("v1.3.0", schema1, true))
	if _, e = c.Latest(ctx, Binding{Installed: strings.Repeat("c", 64), Schema: schema1}); e == nil || !strings.Contains(e.Error(), "no release is published") {
		t.Fatalf("withdrawn-only catalog offered: %v", e)
	}
}

func TestCatalogRejectsReleaseMetadataThatDoesNotMatchItsChecksum(t *testing.T) {
	ctx := context.Background()
	installed := Binding{Installed: strings.Repeat("c", 64), Schema: strings.Repeat("1", 64)}
	tampered := release("v1.2.0", strings.Repeat("1", 64), false)
	tampered.payload = append([]byte(nil), tampered.payload...)
	tampered.payload[len(tampered.payload)-2] = ' '
	_, c := catalogServer(t, Protocol, tampered)
	if _, e := c.Latest(ctx, installed); e == nil || !strings.Contains(e.Error(), "SHA-256") {
		t.Fatalf("tampered release accepted: %v", e)
	}
	mismatched := release("v1.2.0", strings.Repeat("1", 64), false)
	mismatched.entry.BundleID = strings.Repeat("d", 64)
	_, c = catalogServer(t, Protocol, mismatched)
	if _, e := c.Latest(ctx, installed); e == nil || !strings.Contains(e.Error(), "differs from its catalog entry") {
		t.Fatalf("release with another identity accepted: %v", e)
	}
	_, c = catalogServer(t, "unsupported-catalog-format", release("v1.2.0", strings.Repeat("1", 64), false))
	if _, e := c.Latest(ctx, installed); e == nil || !strings.Contains(e.Error(), "not supported") {
		t.Fatalf("old catalog format accepted: %v", e)
	}
	undeclared := release("v1.2.0", "", false)
	_, c = catalogServer(t, Protocol, undeclared)
	if _, e := c.Latest(ctx, installed); e == nil || !strings.Contains(e.Error(), "release schema must be") {
		t.Fatalf("release without schema accepted: %v", e)
	}
}

func TestCatalogLatestUsesCachedLatestEndpointBeforeFetchingCatalog(t *testing.T) {
	ctx := context.Background()
	schema1 := strings.Repeat("1", 64)
	r1 := release("v1.1.0", schema1, false)
	r2 := release("v1.2.0", schema1, false)

	t.Run("up-to-date-skips-catalog-and-release-json", func(t *testing.T) {
		var fullCalls atomic.Int32
		var server *httptest.Server
		mux := http.NewServeMux()
		mux.HandleFunc("/api/releases/latest", func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(LatestDocument{
				Protocol: Protocol,
				Latest:   &LatestRelease{Version: r2.entry.Version, BundleID: r2.entry.BundleID},
			})
		})
		mux.HandleFunc("/api/releases", func(w http.ResponseWriter, _ *http.Request) {
			fullCalls.Add(1)
			http.Error(w, "should not be called", http.StatusInternalServerError)
		})
		server = httptest.NewTLSServer(mux)
		t.Cleanup(server.Close)

		c := Catalog{HTTP: server.Client(), URL: server.URL + "/api/releases"}
		if _, e := c.Latest(ctx, Binding{Installed: r2.entry.BundleID, Schema: schema1}); !errors.Is(e, ErrUpToDate) {
			t.Fatalf("expected ErrUpToDate, got %v", e)
		}
		if fullCalls.Load() != 0 {
			t.Fatalf("fetched /api/releases despite matching /api/releases/latest")
		}
	})

	t.Run("null-latest-returns-up-to-date", func(t *testing.T) {
		var fullCalls atomic.Int32
		mux := http.NewServeMux()
		mux.HandleFunc("/api/releases/latest", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"protocol":"mar-lifecycle/2","latest":null}`))
		})
		mux.HandleFunc("/api/releases", func(w http.ResponseWriter, _ *http.Request) {
			fullCalls.Add(1)
			http.Error(w, "should not be called", http.StatusInternalServerError)
		})
		server := httptest.NewTLSServer(mux)
		t.Cleanup(server.Close)

		c := Catalog{HTTP: server.Client(), URL: server.URL + "/api/releases"}
		if _, e := c.Latest(ctx, Binding{Installed: r1.entry.BundleID, Schema: schema1}); !errors.Is(e, ErrUpToDate) {
			t.Fatalf("expected ErrUpToDate on null latest, got %v", e)
		}
		if fullCalls.Load() != 0 {
			t.Fatalf("fetched /api/releases despite null latest")
		}
	})

	t.Run("mismatch-fetches-full-catalog-and-stepping-stone", func(t *testing.T) {
		var server *httptest.Server
		mux := http.NewServeMux()
		mux.HandleFunc("/api/releases/latest", func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(LatestDocument{
				Protocol: Protocol,
				Latest:   &LatestRelease{Version: r2.entry.Version, BundleID: r2.entry.BundleID},
			})
		})
		for _, item := range []publishedRelease{r1, r2} {
			payload := item.payload
			mux.HandleFunc("/release-"+item.bundle.Version+".json", func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write(payload)
			})
		}
		mux.HandleFunc("/api/releases", func(w http.ResponseWriter, _ *http.Request) {
			doc := CatalogDocument{Protocol: Protocol, Entries: []CatalogEntry{r2.entry, r1.entry}}
			doc.Entries[0].Release.URL = server.URL + "/release-" + r2.bundle.Version + ".json"
			doc.Entries[1].Release.URL = server.URL + "/release-" + r1.bundle.Version + ".json"
			_ = json.NewEncoder(w).Encode(doc)
		})
		server = httptest.NewTLSServer(mux)
		t.Cleanup(server.Close)

		c := Catalog{HTTP: server.Client(), URL: server.URL + "/api/releases"}
		target, e := c.Latest(ctx, Binding{Installed: strings.Repeat("c", 64), Schema: schema1})
		if e != nil || target.Version != "v1.1.0" {
			t.Fatalf("stepping stone after latest mismatch: %+v %v", target, e)
		}
	})

	for _, status := range []int{http.StatusNotFound, http.StatusMethodNotAllowed} {
		t.Run(http.StatusText(status)+"-falls-back-to-full-catalog", func(t *testing.T) {
			var server *httptest.Server
			mux := http.NewServeMux()
			mux.HandleFunc("/api/releases/latest", func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(status)
			})
			mux.HandleFunc("/release-"+r1.bundle.Version+".json", func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write(r1.payload)
			})
			mux.HandleFunc("/api/releases", func(w http.ResponseWriter, _ *http.Request) {
				doc := CatalogDocument{Protocol: Protocol, Entries: []CatalogEntry{r1.entry}}
				doc.Entries[0].Release.URL = server.URL + "/release-" + r1.bundle.Version + ".json"
				_ = json.NewEncoder(w).Encode(doc)
			})
			server = httptest.NewTLSServer(mux)
			t.Cleanup(server.Close)

			c := Catalog{HTTP: server.Client(), URL: server.URL + "/api/releases"}
			target, e := c.Latest(ctx, Binding{Installed: strings.Repeat("c", 64), Schema: schema1})
			if e != nil || target.Version != "v1.1.0" {
				t.Fatalf("fallback on HTTP %d failed: %+v %v", status, target, e)
			}
		})
	}

	t.Run("server-error-does-not-fall-back", func(t *testing.T) {
		var fullCalls atomic.Int32
		mux := http.NewServeMux()
		mux.HandleFunc("/api/releases/latest", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		})
		mux.HandleFunc("/api/releases", func(w http.ResponseWriter, _ *http.Request) {
			fullCalls.Add(1)
		})
		server := httptest.NewTLSServer(mux)
		t.Cleanup(server.Close)

		c := Catalog{HTTP: server.Client(), URL: server.URL + "/api/releases"}
		if _, e := c.Latest(ctx, Binding{Installed: strings.Repeat("c", 64), Schema: schema1}); e == nil || !strings.Contains(e.Error(), "HTTP 503") {
			t.Fatalf("expected HTTP 503 error, got %v", e)
		}
		if fullCalls.Load() != 0 {
			t.Fatalf("fell back to /api/releases on 503")
		}
	})

	t.Run("custom-non-api-releases-url-skips-latest", func(t *testing.T) {
		var latestCalls atomic.Int32
		var server *httptest.Server
		mux := http.NewServeMux()
		mux.HandleFunc("/custom.json/latest", func(w http.ResponseWriter, _ *http.Request) {
			latestCalls.Add(1)
		})
		mux.HandleFunc("/release-"+r1.bundle.Version+".json", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write(r1.payload)
		})
		mux.HandleFunc("/custom.json", func(w http.ResponseWriter, _ *http.Request) {
			doc := CatalogDocument{Protocol: Protocol, Entries: []CatalogEntry{r1.entry}}
			doc.Entries[0].Release.URL = server.URL + "/release-" + r1.bundle.Version + ".json"
			_ = json.NewEncoder(w).Encode(doc)
		})
		server = httptest.NewTLSServer(mux)
		t.Cleanup(server.Close)

		c := Catalog{HTTP: server.Client(), URL: server.URL + "/custom.json"}
		target, e := c.Latest(ctx, Binding{Installed: strings.Repeat("c", 64), Schema: schema1})
		if e != nil || target.Version != "v1.1.0" || latestCalls.Load() != 0 {
			t.Fatalf("custom URL unexpected behavior: %+v %v latestCalls=%d", target, e, latestCalls.Load())
		}
	})

	t.Run("empty-schema-with-latest-endpoint", func(t *testing.T) {
		var fullCalls atomic.Int32
		var latestPayload atomic.Value
		latestPayload.Store(LatestDocument{
			Protocol: Protocol,
			Latest:   &LatestRelease{Version: r2.entry.Version, BundleID: r2.entry.BundleID},
		})
		var server *httptest.Server
		mux := http.NewServeMux()
		mux.HandleFunc("/api/releases/latest", func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(latestPayload.Load())
		})
		mux.HandleFunc("/release-"+r1.bundle.Version+".json", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write(r1.payload)
		})
		mux.HandleFunc("/release-"+r2.bundle.Version+".json", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write(r2.payload)
		})
		mux.HandleFunc("/api/releases", func(w http.ResponseWriter, _ *http.Request) {
			fullCalls.Add(1)
			doc := CatalogDocument{Protocol: Protocol, Entries: []CatalogEntry{r2.entry, r1.entry}}
			doc.Entries[0].Release.URL = server.URL + "/release-" + r2.bundle.Version + ".json"
			doc.Entries[1].Release.URL = server.URL + "/release-" + r1.bundle.Version + ".json"
			_ = json.NewEncoder(w).Encode(doc)
		})
		server = httptest.NewTLSServer(mux)
		t.Cleanup(server.Close)

		c := Catalog{HTTP: server.Client(), URL: server.URL + "/api/releases"}
		if _, e := c.Latest(ctx, Binding{Installed: r2.entry.BundleID, Schema: ""}); !errors.Is(e, ErrUpToDate) {
			t.Fatalf("match with empty schema: got %v, want ErrUpToDate", e)
		}
		if fullCalls.Load() != 0 {
			t.Fatalf("match with empty schema fetched /api/releases")
		}

		latestPayload.Store(LatestDocument{Protocol: Protocol, Latest: nil})
		if _, e := c.Latest(ctx, Binding{Installed: r1.entry.BundleID, Schema: ""}); !errors.Is(e, ErrUpToDate) {
			t.Fatalf("null latest with empty schema: got %v, want ErrUpToDate", e)
		}
		if fullCalls.Load() != 0 {
			t.Fatalf("null latest with empty schema fetched /api/releases")
		}

		latestPayload.Store(LatestDocument{
			Protocol: Protocol,
			Latest:   &LatestRelease{Version: r2.entry.Version, BundleID: r2.entry.BundleID},
		})
		if _, e := c.Latest(ctx, Binding{Installed: strings.Repeat("c", 64), Schema: ""}); e == nil || !strings.Contains(e.Error(), "invalid database schema") {
			t.Fatalf("mismatch with empty schema: got %v, want invalid database schema", e)
		}
		if fullCalls.Load() != 1 {
			t.Fatalf("mismatch with empty schema did not fall back to /api/releases: calls=%d", fullCalls.Load())
		}
	})
}
