package lifecycle

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	st "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

type encryptedObject struct {
	body     []byte
	metadata map[string]string
	key      string
}
type encryptedCache struct{ objects map[string]encryptedObject }

func (c *encryptedCache) PutObject(_ context.Context, in *s3.PutObjectInput, _ ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	key := aws.ToString(in.Key)
	if _, exists := c.objects[key]; exists {
		return nil, errors.New("immutable key already exists")
	}
	body, e := io.ReadAll(in.Body)
	if e != nil {
		return nil, e
	}
	c.objects[key] = encryptedObject{body, in.Metadata, aws.ToString(in.SSEKMSKeyId)}
	return &s3.PutObjectOutput{}, nil
}
func (c *encryptedCache) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	object, ok := c.objects[aws.ToString(in.Key)]
	if !ok {
		return nil, &st.NoSuchKey{}
	}
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(object.body)), Metadata: object.metadata, ServerSideEncryption: st.ServerSideEncryptionAwsKms, SSEKMSKeyId: aws.String(object.key)}, nil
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
	release := object("/release", target.ReleaseBytes)
	worker := object("/worker", []byte("synthetic bounded helper"))
	target.Compatibility.WorkerSHA = worker.SHA256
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
