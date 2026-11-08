package lifecycle

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	st "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type encryptedObject struct {
	body     []byte
	metadata map[string]string
	key      string
	version  string
}
type encryptedCache struct {
	objects  map[string]encryptedObject
	versions map[string]map[string]encryptedObject
}

func (c *encryptedCache) PutObject(_ context.Context, in *s3.PutObjectInput, _ ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	key := aws.ToString(in.Key)
	if _, exists := c.objects[key]; exists && aws.ToString(in.IfNoneMatch) == "*" {
		return nil, errors.New("immutable key already exists")
	}
	body, e := io.ReadAll(in.Body)
	if e != nil {
		return nil, e
	}
	if c.versions == nil {
		c.versions = map[string]map[string]encryptedObject{}
	}
	if c.versions[key] == nil {
		c.versions[key] = map[string]encryptedObject{}
	}
	version := fmt.Sprintf("version/%d+?=&", len(c.versions[key])+1)
	object := encryptedObject{body, in.Metadata, aws.ToString(in.SSEKMSKeyId), version}
	c.objects[key] = object
	c.versions[key][version] = object
	return &s3.PutObjectOutput{VersionId: aws.String(version)}, nil
}
func (c *encryptedCache) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	object, ok := c.objects[aws.ToString(in.Key)]
	if in.VersionId != nil {
		object, ok = c.versions[aws.ToString(in.Key)][aws.ToString(in.VersionId)]
	}
	if !ok {
		return nil, &st.NoSuchKey{}
	}
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(object.body)), Metadata: object.metadata, ServerSideEncryption: st.ServerSideEncryptionAwsKms, SSEKMSKeyId: aws.String(object.key), VersionId: aws.String(object.version)}, nil
}

// Synthetic HTTPS receipts test the contract; these are never published or
// evidence that any real AWS component restore has been qualified.
func TestCatalogFetchesEveryPinnedFixtureArtifactAndRejectsTamperWithdrawalAndUnknownSource(t *testing.T) {
	documents := map[string][]byte{}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := documents[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(body)
	}))
	defer server.Close()
	object := func(path string, raw []byte) ObjectRef {
		sum := sha256.Sum256(raw)
		documents[path] = raw
		return ObjectRef{URL: server.URL + path, SHA256: hex.EncodeToString(sum[:]), Bytes: int64(len(raw))}
	}
	target := fixtureCandidate()
	worker := object("/worker", []byte("synthetic bounded helper"))
	target.Compatibility.WorkerSHA = worker.SHA256
	target.Bundle.NativeWorkerSHA = worker.SHA256
	target.ReleaseBytes = mustJSON(target.Bundle)
	release := object("/release", target.ReleaseBytes)
	target.Compatibility.ReleaseSHA = release.SHA256
	target.Compatibility.BundleID = target.Bundle.ID()
	for index := range target.Compatibility.Restore {
		q := &target.Compatibility.Restore[index]
		artifact := object("/fixture/"+q.Component, []byte("synthetic fixture reads of history, artifact provenance, settings and revoked-session handling for "+q.Component))
		proof := EvidenceManifest{Protocol: Protocol, Component: q.Component, BundleID: target.Bundle.ID(), ReleaseSHA: release.SHA256, WorkerSHA: worker.SHA256, SourceSchema: "schema1", RealAWS: true, AllVersions: true, FixtureReads: true, Completed: q.QualifiedAt, Artifacts: []ObjectRef{artifact}}
		ref := object("/proof/"+q.Component, mustJSON(proof))
		q.EvidenceURL = ref.URL
		q.EvidenceSHA = ref.SHA256
		q.EvidenceBytes = ref.Bytes
	}
	side := object("/sidecar", mustJSON(target.Compatibility))
	entry := CatalogEntry{Version: target.Bundle.Version, BundleID: target.Bundle.ID(), Release: release, Worker: worker, Sidecar: side}
	doc := CatalogDocument{Protocol: Protocol, Entries: []CatalogEntry{entry}}
	documents["/catalog"] = mustJSON(doc)
	cache := Cache{API: &encryptedCache{objects: map[string]encryptedObject{}}, Bucket: "owned-cache", Account: "111122223333", KeyARN: "owned-key"}
	catalog := Catalog{HTTP: server.Client(), URL: server.URL + "/catalog", Cache: cache}
	binding := Binding{Installed: target.Compatibility.Sources[0], Schema: "schema1"}
	loaded, e := catalog.Latest(context.Background(), binding)
	if e != nil {
		t.Fatal(e)
	}
	if loaded.Release.Key == "" || loaded.Sidecar.Key == "" || loaded.Release.SHA256 != release.SHA256 {
		t.Fatal("offered release was not pinned and retained")
	}
	hydrated, e := catalog.Hydrate(context.Background(), loaded.Pinned())
	if e != nil || hydrated.Bundle.ID() != target.Bundle.ID() {
		t.Fatalf("pinned bundle hydration: %v", e)
	}
	t.Run("native plan authority", func(t *testing.T) { checkPlanAuthority(t, catalog, loaded, binding) })
	// Exercise the actual catalog identity gate with the historical projection
	// that omits mandatory native inputs. An old worker computes this different ID.
	var projection struct {
		Version     string            `json:"version"`
		Images      map[string]string `json:"images"`
		Assets      json.RawMessage   `json:"assets_template"`
		Application json.RawMessage   `json:"application_template"`
		Bootstrap   json.RawMessage   `json:"bootstrap_template,omitempty"`
		Lifecycle   json.RawMessage   `json:"lifecycle_template,omitempty"`
	}
	if err := json.Unmarshal(target.ReleaseBytes, &projection); err != nil {
		t.Fatal(err)
	}
	projected := entry
	projected.BundleID = fingerprint(projection)
	if _, err := catalog.Load(context.Background(), projected, binding); err == nil || !strings.Contains(err.Error(), "catalog release identity differs") {
		t.Fatalf("catalog accepted old bundle projection: %v", err)
	}
	unpinned := entry
	unpinned.Sidecar.SHA256 = ""
	if _, e = catalog.Load(context.Background(), unpinned, binding); e == nil {
		t.Fatal("unpinned sidecar offered")
	}
	binding.Installed = "unknown"
	if _, e = catalog.Load(context.Background(), entry, binding); e == nil {
		t.Fatal("unknown installed source offered")
	}
	binding.Installed = target.Compatibility.Sources[0]
	documents["/fixture/s3"] = []byte("tampered restore fixture")
	if _, e = catalog.Load(context.Background(), entry, binding); e == nil {
		t.Fatal("changed qualification artifact accepted")
	}
	doc.Entries[0].Withdrawn = true
	documents["/catalog"] = mustJSON(doc)
	if _, e = catalog.Revalidate(context.Background(), loaded.Pinned(), binding); e == nil {
		t.Fatal("withdrawn accepted target remained executable")
	}
	raw, _ := json.Marshal(loaded.Pinned())
	if bytes.Contains(raw, []byte("application_template")) {
		t.Fatal("durable target embedded release templates")
	}
}

func TestNativePlanAndApplyRejectReleaseWithdrawnAfterPreparation(t *testing.T) {
	for _, phase := range []string{"plan", "apply"} {
		t.Run(phase, func(t *testing.T) {
			target := fixtureCandidate().Pinned()
			requests := 0
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				if r.URL.Path != "/catalog" {
					t.Errorf("withdrawn release requested another input: %s", r.URL.Path)
					http.NotFound(w, r)
					return
				}
				_ = json.NewEncoder(w).Encode(CatalogDocument{Protocol: Protocol, Entries: []CatalogEntry{{BundleID: target.Compatibility.BundleID, Withdrawn: true}}})
			}))
			defer server.Close()
			native := &AWS{Catalog: Catalog{URL: server.URL + "/catalog", HTTP: server.Client()}}
			operation := &Operation{Target: target, Phase: phase, Hold: true, Native: map[string]string{}}
			var done bool
			var err error
			if phase == "plan" {
				done, err = native.Plan(context.Background(), operation)
			} else {
				done, err = native.Apply(context.Background(), operation)
			}
			if done || err == nil || !strings.Contains(err.Error(), "withdrawn") {
				t.Fatalf("withdrawn update proceeded after preparation: done=%v err=%v", done, err)
			}
			if requests != 1 || operation.ApplyStarted || len(operation.Native) != 0 || !operation.Hold {
				t.Fatal("withdrawal check changed apply ownership or discarded recovery protection")
			}
		})
	}
}
