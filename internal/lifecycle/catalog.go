package lifecycle

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	stypes "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/install"
)

type ObjectRef struct {
	Key    string `json:"key"`
	SHA256 string `json:"sha256"`
	Bytes  int64  `json:"bytes"`
	URL    string `json:"url,omitempty"`
}
type CatalogEntry struct {
	Version   string    `json:"version"`
	BundleID  string    `json:"bundle_id"`
	Release   ObjectRef `json:"release"`
	Worker    ObjectRef `json:"worker"`
	Sidecar   ObjectRef `json:"sidecar"`
	Withdrawn bool      `json:"withdrawn"`
}
type CatalogDocument struct {
	Protocol string         `json:"protocol"`
	Entries  []CatalogEntry `json:"entries"`
}
type EvidenceManifest struct {
	Protocol      string      `json:"protocol"`
	Component     string      `json:"component"`
	BundleID      string      `json:"bundle_id"`
	ReleaseSHA    string      `json:"release_sha256"`
	WorkerSHA     string      `json:"worker_sha256"`
	SourceSchema  string      `json:"source_schema"`
	RealAWS       bool        `json:"real_aws"`
	AllVersions   bool        `json:"all_versions"`
	FailedObjects int64       `json:"failed_objects"`
	FixtureReads  bool        `json:"fixture_reads"`
	Completed     time.Time   `json:"completed"`
	Artifacts     []ObjectRef `json:"artifacts"`
}
type Catalog struct {
	HTTP  *http.Client
	URL   string
	Cache Cache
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
func (c Catalog) fetch(ctx context.Context, ref ObjectRef, limit int64) ([]byte, error) {
	u, e := url.Parse(ref.URL)
	if e != nil || u.Scheme != "https" || u.User != nil || u.Host == "" || u.Fragment != "" {
		return nil, errors.New("release object needs an HTTPS immutable URL")
	}
	r, e := http.NewRequestWithContext(ctx, "GET", u.String(), nil)
	if e != nil {
		return nil, e
	}
	out, e := c.client().Do(r)
	if e != nil {
		return nil, fmt.Errorf("release metadata transport unavailable: %w", e)
	}
	defer out.Body.Close()
	if out.StatusCode != 200 {
		return nil, &install.Error{Reason: "release_metadata_unavailable", Message: fmt.Sprintf("release metadata unavailable (HTTP %d)", out.StatusCode), HTTPStatus: out.StatusCode}
	}
	raw, e := io.ReadAll(io.LimitReader(out.Body, limit+1))
	if e != nil {
		return nil, fmt.Errorf("release object read failed: %w", e)
	}
	if int64(len(raw)) > limit {
		return nil, errors.New("release object read exceeded bound")
	}
	if ref.SHA256 != "" {
		sum := sha256.Sum256(raw)
		if !hashPattern.MatchString(ref.SHA256) || hex.EncodeToString(sum[:]) != ref.SHA256 || ref.Bytes != int64(len(raw)) {
			return nil, errors.New("release object checksum/size mismatch")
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
		return doc, errors.New("release catalog protocol is unsupported")
	}
	return doc, nil
}

// Latest uses the vendor's explicitly ordered compatible catalog. Unqualified
// entries are never offered; no version or live qualification is manufactured.
func (c Catalog) Latest(ctx context.Context, b Binding) (Candidate, error) {
	doc, e := c.Document(ctx)
	if e != nil {
		return Candidate{}, e
	}
	var reasons []string
	for _, entry := range doc.Entries {
		if entry.Withdrawn || entry.BundleID == b.Installed {
			continue
		}
		target, e := c.Load(ctx, entry, b)
		if e == nil {
			return target, nil
		}
		reasons = append(reasons, e.Error())
	}
	if len(reasons) > 0 {
		return Candidate{}, fmt.Errorf("no qualified compatible release: %s", strings.Join(reasons, "; "))
	}
	return Candidate{}, errors.New("no qualified compatible update is published")
}

// Forward uses only entries strictly ahead of the accepted failed target in
// the publisher's authoritative order. Excluding B from Latest is insufficient.
func (c Catalog) Forward(ctx context.Context, b Binding, failed Candidate, excluded map[string]bool) (Candidate, error) {
	doc, err := c.Document(ctx)
	if err != nil {
		return Candidate{}, err
	}
	boundary := -1
	for i, entry := range doc.Entries {
		if entry.BundleID == failed.Compatibility.BundleID {
			boundary = i
			break
		}
	}
	if boundary < 0 {
		return Candidate{}, errors.New("failed target is missing from the qualified catalog; retry remains available")
	}
	var reasons []string
	for _, entry := range doc.Entries[:boundary] {
		if entry.Withdrawn || entry.BundleID == b.Installed || entry.BundleID == failed.Compatibility.BundleID || excluded[entry.BundleID] {
			continue
		}
		target, err := c.Load(ctx, entry, b)
		if err == nil {
			return target, nil
		}
		reasons = append(reasons, err.Error())
	}
	if len(reasons) > 0 {
		return Candidate{}, fmt.Errorf("no newer qualified fix is available; retry remains available: %s", strings.Join(reasons, "; "))
	}
	return Candidate{}, errors.New("no newer qualified fix is available; retry remains available")
}
func (c Catalog) Load(ctx context.Context, entry CatalogEntry, b Binding) (Candidate, error) {
	var target Candidate
	for _, ref := range []ObjectRef{entry.Release, entry.Worker, entry.Sidecar} {
		if !hashPattern.MatchString(ref.SHA256) || ref.Bytes < 1 || ref.Bytes > 128<<20 {
			return target, errors.New("catalog entry is missing immutable object checksums/sizes")
		}
	}
	if entry.Withdrawn || !hashPattern.MatchString(entry.BundleID) {
		return target, errors.New("release is withdrawn or unpinned")
	}
	raw, e := c.fetch(ctx, entry.Release, 2<<20)
	if e != nil {
		return target, e
	}
	bundle, e := install.DecodeBundle(raw)
	if e != nil {
		return target, e
	}
	if bundle.ID() != entry.BundleID || bundle.Version != entry.Version {
		return target, errors.New("catalog release identity differs from bundle")
	}
	side, e := c.fetch(ctx, entry.Sidecar, 2<<20)
	if e != nil {
		return target, e
	}
	var p Compatibility
	if json.Unmarshal(side, &p) != nil {
		return target, errors.New("release compatibility sidecar is malformed")
	}
	if bundle.NativeWorkerSHA != entry.Worker.SHA256 || p.ReleaseSHA != entry.Release.SHA256 || p.WorkerSHA != entry.Worker.SHA256 || p.BundleID != bundle.ID() {
		return target, errors.New("catalog and sidecar pins differ")
	}
	target = Candidate{Bundle: bundle, Version: bundle.Version, Images: bundle.Images, Compatibility: p, ReleaseBytes: raw, Release: entry.Release, Worker: entry.Worker, Sidecar: entry.Sidecar}
	// Real qualification artifacts, including their fixture receipts, are hashed
	// and bound to the SOURCE backup schema and exact target/worker pins.
	for _, q := range p.Restore {
		evidence, e := c.fetch(ctx, ObjectRef{URL: q.EvidenceURL, SHA256: q.EvidenceSHA, Bytes: q.EvidenceBytes}, 4<<20)
		if e != nil {
			return Candidate{}, e
		}
		var proof EvidenceManifest
		if json.Unmarshal(evidence, &proof) != nil || proof.Protocol != Protocol || proof.Component != q.Component || proof.BundleID != p.BundleID || proof.ReleaseSHA != p.ReleaseSHA || proof.WorkerSHA != p.WorkerSHA || proof.SourceSchema != p.SourceSchema || !proof.RealAWS || !proof.FixtureReads || proof.FailedObjects != 0 || proof.Completed.IsZero() || !proof.Completed.Equal(q.QualifiedAt) || (q.Component == "s3" && !proof.AllVersions) || len(proof.Artifacts) == 0 {
			return Candidate{}, errors.New("component restore proof is not bound to this release/source schema")
		}
		for _, artifact := range proof.Artifacts {
			if _, e = c.fetch(ctx, artifact, 8<<20); e != nil {
				return Candidate{}, fmt.Errorf("restore fixture artifact verification failed: %w", e)
			}
		}
	}
	target.EvidenceVerified = true
	if e = target.Ready(b.Installed, b.Schema); e != nil {
		return Candidate{}, e
	}
	prefix := "releases/" + bundle.ID() + "/"
	for name, v := range map[string]struct {
		raw []byte
		ref *ObjectRef
	}{"release.json": {raw, &target.Release}, "compatibility.json": {side, &target.Sidecar}} {
		ref, e := c.Cache.PutBytes(ctx, prefix+name, v.raw)
		if e != nil {
			return Candidate{}, e
		}
		ref.URL = v.ref.URL
		*v.ref = ref
	}
	return target, nil
}
func (c Catalog) Revalidate(ctx context.Context, pin Candidate, b Binding) (Candidate, error) {
	doc, e := c.Document(ctx)
	if e != nil {
		return Candidate{}, e
	}
	for _, entry := range doc.Entries {
		if entry.BundleID == pin.Compatibility.BundleID {
			if entry.Withdrawn || entry.Release.SHA256 != pin.Release.SHA256 || entry.Worker.SHA256 != pin.Worker.SHA256 || entry.Sidecar.SHA256 != pin.Sidecar.SHA256 {
				return Candidate{}, errors.New("accepted release was withdrawn or its pins changed")
			}
			return c.Load(ctx, entry, b)
		}
	}
	return Candidate{}, errors.New("accepted release is no longer present in the qualified catalog")
}
func (c Cache) PutBytes(ctx context.Context, key string, raw []byte) (ObjectRef, error) {
	ref, _, e := c.putBytesVersion(ctx, key, raw)
	return ref, e
}

func (c Cache) putBytesVersion(ctx context.Context, key string, raw []byte) (ObjectRef, string, error) {
	sum := sha256.Sum256(raw)
	ref := ObjectRef{Key: key, SHA256: hex.EncodeToString(sum[:]), Bytes: int64(len(raw))}
	if c.KeyARN == "" || c.Bucket == "" || c.Account == "" {
		return ref, "", errors.New("independent encrypted cache is not configured")
	}
	out, e := c.API.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(c.Bucket), ExpectedBucketOwner: aws.String(c.Account), Key: aws.String(key), Body: bytes.NewReader(raw), IfNoneMatch: aws.String("*"), ServerSideEncryption: stypes.ServerSideEncryptionAwsKms, SSEKMSKeyId: aws.String(c.KeyARN), Metadata: map[string]string{"sha256": ref.SHA256}})
	if e != nil {
		got, version, read := c.readRefVersion(ctx, ref)
		if read != nil {
			// A successful read with bad integrity/provenance is permanent even
			// if the earlier PUT response was transient or lost.
			if transientPreparation(read) || missingObject(read) {
				return ref, "", fmt.Errorf("immutable lifecycle cache write could not be confirmed: %w", errors.Join(e, read))
			}
			return ref, "", read
		}
		if !bytes.Equal(raw, got) {
			return ref, "", errors.New("immutable lifecycle cache content differs")
		}
		return ref, version, nil
	}
	if out == nil {
		return ref, "", nil
	}
	return ref, aws.ToString(out.VersionId), nil
}
func (c Cache) ReadRef(ctx context.Context, ref ObjectRef) ([]byte, error) {
	raw, _, e := c.readRefVersion(ctx, ref)
	return raw, e
}

func (c Cache) readRefVersion(ctx context.Context, ref ObjectRef) ([]byte, string, error) {
	if ref.Key == "" || !hashPattern.MatchString(ref.SHA256) || ref.Bytes < 1 || ref.Bytes > 128<<20 {
		return nil, "", errors.New("lifecycle cache reference is invalid")
	}
	raw, version, e := c.readVersion(ctx, ref.Key, ref.Bytes)
	if e != nil {
		return nil, "", e
	}
	sum := sha256.Sum256(raw)
	if int64(len(raw)) != ref.Bytes || hex.EncodeToString(sum[:]) != ref.SHA256 {
		return nil, "", errors.New("immutable lifecycle cache reference failed integrity")
	}
	return raw, version, nil
}
func (c Catalog) Hydrate(ctx context.Context, pin Candidate) (Candidate, error) {
	raw, e := c.Cache.ReadRef(ctx, pin.Release)
	if e != nil {
		return Candidate{}, e
	}
	b, e := install.DecodeBundle(raw)
	if e != nil || b.ID() != pin.Compatibility.BundleID {
		return Candidate{}, errors.New("cached target bundle differs from accepted release")
	}
	pin.Bundle = b
	pin.ReleaseBytes = raw
	return pin, nil
}
func (c Catalog) CacheWorker(ctx context.Context, pin Candidate) (ObjectRef, error) {
	raw, e := c.fetch(ctx, pin.Worker, 128<<20)
	if e != nil {
		return ObjectRef{}, e
	}
	return c.Cache.PutBytes(ctx, "releases/"+pin.Compatibility.BundleID+"/worker", raw)
}

// ReviewTarget caches a verified offer in controller-only storage. A five-minute
// review cache never authorizes mutation: Apply revalidates the exact target.
func (a *AWS) ReviewTarget(ctx context.Context, b Binding) (Candidate, error) {
	type offer struct {
		Binding string
		Checked int64
		Target  Candidate
		Blocker string
	}
	key := "catalog-review"
	var old offer
	identity := fingerprint(struct{ Installed, Schema string }{b.Installed, b.Schema})
	e := a.Store.get(ctx, key, &old)
	if e == nil && old.Binding == identity && time.Now().Unix()-old.Checked < 300 {
		if old.Blocker != "" {
			return Candidate{}, errors.New(old.Blocker)
		}
		target, e := a.Catalog.Hydrate(ctx, old.Target)
		if e != nil {
			return Candidate{}, e
		}
		target.EvidenceVerified = true
		return target, target.Ready(b.Installed, b.Schema)
	}
	if e != nil && !errors.Is(e, ErrMissing) {
		return Candidate{}, e
	}
	lookup, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	target, read := a.Catalog.Latest(lookup, b)
	next := offer{Binding: identity, Checked: time.Now().Unix(), Target: target.Pinned()}
	if read != nil {
		next.Blocker = SafeDiagnostic(read)
	}
	var previous any
	if e == nil {
		previous = old
	}
	if save := a.Store.Record(ctx, key, next, previous); save != nil && !errors.Is(save, ErrStale) {
		return Candidate{}, save
	}
	return target, read
}
