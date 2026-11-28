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
