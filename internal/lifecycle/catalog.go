package lifecycle

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/install"
)

// Protocol identifies the release catalog format served at /api/releases.
const Protocol = "mar-lifecycle/2"

var hashPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)

// ErrUpToDate means the newest offered release is already installed.
var ErrUpToDate = errors.New("MAR is up to date")

type ObjectRef struct {
	URL    string `json:"url"`
	SHA256 string `json:"sha256"`
	Bytes  int64  `json:"bytes"`
}

// CatalogEntry is one published release, newest first in the catalog.
type CatalogEntry struct {
	Version   string    `json:"version"`
	BundleID  string    `json:"bundle_id"`
	Release   ObjectRef `json:"release"`
	Worker    ObjectRef `json:"worker"`
	Withdrawn bool      `json:"withdrawn"`
}
type CatalogDocument struct {
	Protocol string         `json:"protocol"`
	Entries  []CatalogEntry `json:"entries"`
}

// Candidate is the pinned identity of the release an update installs.
type Candidate struct {
	Version  string            `json:"version"`
	BundleID string            `json:"bundle_id"`
	Schema   string            `json:"schema"`
	Images   map[string]string `json:"images"`
	Release  ObjectRef         `json:"release"`
	Worker   ObjectRef         `json:"worker"`
}

// ManagementDigest is the image digest of the management and updater Lambdas.
func (c Candidate) ManagementDigest() string {
	_, digest, _ := strings.Cut(c.Images["management"], "@")
	return digest
}

type Catalog struct {
	HTTP *http.Client
	URL  string
}

func (c Catalog) client() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(r *http.Request, via []*http.Request) error {
		if len(via) > 4 || r.URL.Scheme != "https" {
			return errors.New("release redirect refused")
		}
		return nil
	}}
}

// fetch reads an HTTPS object and, when the reference is pinned, verifies its
// exact size and SHA-256.
func (c Catalog) fetch(ctx context.Context, ref ObjectRef, limit int64) ([]byte, error) {
	u, e := url.Parse(ref.URL)
	if e != nil || u.Scheme != "https" || u.User != nil || u.Host == "" {
		return nil, errors.New("release object needs an HTTPS URL")
	}
	r, e := http.NewRequestWithContext(ctx, "GET", u.String(), nil)
	if e != nil {
		return nil, e
	}
	out, e := c.client().Do(r)
	if e != nil {
		return nil, fmt.Errorf("release download from %s failed: %s", u.Host, SafeDiagnostic(e))
	}
	defer out.Body.Close()
	if out.StatusCode != 200 {
		return nil, fmt.Errorf("release download from %s returned HTTP %d", u.Host, out.StatusCode)
	}
	raw, e := io.ReadAll(io.LimitReader(out.Body, limit+1))
	if e != nil {
		return nil, fmt.Errorf("release download from %s was interrupted", u.Host)
	}
	if int64(len(raw)) > limit {
		return nil, errors.New("release object is larger than allowed")
	}
	if ref.SHA256 != "" {
		sum := sha256.Sum256(raw)
		if hex.EncodeToString(sum[:]) != ref.SHA256 || ref.Bytes != int64(len(raw)) {
			return nil, errors.New("downloaded release metadata does not match its published SHA-256 and size")
		}
	}
	return raw, nil
}

func (c Catalog) Document(ctx context.Context) (CatalogDocument, error) {
	raw, e := c.fetch(ctx, ObjectRef{URL: c.URL}, 2<<20)
	var doc CatalogDocument
	if e != nil {
		return doc, e
	}
	if json.Unmarshal(raw, &doc) != nil || doc.Protocol != Protocol {
		return doc, errors.New("release catalog format is not supported by this version")
	}
	return doc, nil
}

// LatestRelease is the newest non-withdrawn entry returned by /api/releases/latest.
type LatestRelease struct {
	Version  string `json:"version"`
	BundleID string `json:"bundle_id"`
}

// LatestDocument is the cached version-check payload served at /api/releases/latest.
type LatestDocument struct {
	Protocol string         `json:"protocol"`
	Latest   *LatestRelease `json:"latest"`
}

func (c Catalog) latestURL() (string, bool) {
	u, e := url.Parse(c.URL)
	if e != nil || u.Scheme != "https" || u.User != nil || u.Host == "" {
		return "", false
	}
	trimmed := strings.TrimRight(u.Path, "/")
	if !strings.HasSuffix(trimmed, "/api/releases") {
		return "", false
	}
	u.Path = trimmed + "/latest"
	return u.String(), true
}

func (c Catalog) fetchLatest(ctx context.Context, endpoint string) (LatestDocument, bool, error) {
	u, e := url.Parse(endpoint)
	if e != nil || u.Scheme != "https" || u.User != nil || u.Host == "" {
		return LatestDocument{}, false, errors.New("release object needs an HTTPS URL")
	}
	r, e := http.NewRequestWithContext(ctx, "GET", u.String(), nil)
	if e != nil {
		return LatestDocument{}, false, e
	}
	out, e := c.client().Do(r)
	if e != nil {
		return LatestDocument{}, false, fmt.Errorf("release download from %s failed: %s", u.Host, SafeDiagnostic(e))
	}
	defer out.Body.Close()
	if out.StatusCode == http.StatusNotFound || out.StatusCode == http.StatusMethodNotAllowed {
		return LatestDocument{}, false, nil
	}
	if out.StatusCode != http.StatusOK {
		return LatestDocument{}, false, fmt.Errorf("release download from %s returned HTTP %d", u.Host, out.StatusCode)
	}
	raw, e := io.ReadAll(io.LimitReader(out.Body, (64<<10)+1))
	if e != nil {
		return LatestDocument{}, false, fmt.Errorf("release download from %s was interrupted", u.Host)
	}
	if len(raw) > 64<<10 {
		return LatestDocument{}, false, errors.New("release object is larger than allowed")
	}
	var doc LatestDocument
	if json.Unmarshal(raw, &doc) != nil || doc.Protocol != Protocol {
		return LatestDocument{}, false, errors.New("release catalog format is not supported by this version")
	}
	return doc, true, nil
}

// Latest offers the oldest non-withdrawn stepping-stone release newer than
// b.Installed (or the oldest non-withdrawn release if b.Installed is absent from
// the catalog), so installations never skip intermediate releases.
func (c Catalog) Latest(ctx context.Context, b Binding) (Candidate, error) {
	if latestEndpoint, ok := c.latestURL(); ok {
		latestDoc, hit, e := c.fetchLatest(ctx, latestEndpoint)
		if e != nil {
			return Candidate{}, e
		}
		if hit {
			if latestDoc.Latest == nil {
				return Candidate{}, ErrUpToDate
			}
			if !hashPattern.MatchString(latestDoc.Latest.BundleID) {
				return Candidate{}, errors.New("release catalog latest entry is invalid")
			}
			if latestDoc.Latest.BundleID == b.Installed && hashPattern.MatchString(b.Installed) {
				return Candidate{}, ErrUpToDate
			}
		}
	}
	doc, e := c.Document(ctx)
	if e != nil {
		return Candidate{}, e
	}
	installedIdx := -1
	for i, entry := range doc.Entries {
		if entry.BundleID == b.Installed {
			installedIdx = i
			break
		}
	}
	search := doc.Entries
	if installedIdx >= 0 {
		search = doc.Entries[:installedIdx]
	}
	for i := len(search) - 1; i >= 0; i-- {
		if search[i].Withdrawn {
			continue
		}
		target, _, e := c.Load(ctx, search[i])
		if e != nil {
			return Candidate{}, e
		}
		return target, target.Compatible(b.Schema)
	}
	if installedIdx >= 0 {
		return Candidate{}, ErrUpToDate
	}
	return Candidate{}, errors.New("no release is published")
}

// Load downloads and verifies one entry's release metadata.
func (c Catalog) Load(ctx context.Context, entry CatalogEntry) (Candidate, install.Bundle, error) {
	for _, ref := range []ObjectRef{entry.Release, entry.Worker} {
		if !hashPattern.MatchString(ref.SHA256) || ref.Bytes < 1 || ref.Bytes > 128<<20 {
			return Candidate{}, install.Bundle{}, fmt.Errorf("release %s has no valid SHA-256 and size in the catalog", entry.Version)
		}
	}
	raw, e := c.fetch(ctx, entry.Release, 2<<20)
	if e != nil {
		return Candidate{}, install.Bundle{}, e
	}
	bundle, e := install.DecodeBundle(raw)
	if e != nil {
		return Candidate{}, install.Bundle{}, fmt.Errorf("release %s metadata is invalid: %s", entry.Version, SafeDiagnostic(e))
	}
	if bundle.ID() != entry.BundleID || bundle.Version != entry.Version || bundle.NativeWorkerSHA != entry.Worker.SHA256 {
		return Candidate{}, install.Bundle{}, fmt.Errorf("release %s metadata differs from its catalog entry", entry.Version)
	}
	return Candidate{Version: bundle.Version, BundleID: entry.BundleID, Schema: bundle.Schema, Images: bundle.Images, Release: entry.Release, Worker: entry.Worker}, bundle, nil
}

// Bundle downloads the accepted release again and verifies it is unchanged.
func (c Catalog) Bundle(ctx context.Context, target Candidate) (install.Bundle, error) {
	_, bundle, e := c.Load(ctx, CatalogEntry{Version: target.Version, BundleID: target.BundleID, Release: target.Release, Worker: target.Worker})
	return bundle, e
}

// Compatible requires valid 64-character lowercase SHA-256 schema identities
// on both the installed database and the candidate release.
func (c Candidate) Compatible(installedSchema string) error {
	if !hashPattern.MatchString(installedSchema) || !hashPattern.MatchString(c.Schema) {
		return fmt.Errorf("release %s has an invalid database schema", c.Version)
	}
	return nil
}

func mustJSON(v any) []byte    { b, _ := json.Marshal(v); return b }
func fingerprint(v any) string { s := sha256.Sum256(mustJSON(v)); return hex.EncodeToString(s[:]) }
