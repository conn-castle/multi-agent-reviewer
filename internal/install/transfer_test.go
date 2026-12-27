package install

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

// These counters observe HTTP layer GET response bytes and upload request bodies,
// excluding config/manifests. They do not infer transfer from hashes or HEADs.
func TestDirectCopyLayerTransferBoundaryAndResume(t *testing.T) {
	ctx := context.Background()
	layer, err := random.Layer(4096, "application/vnd.docker.image.rootfs.diff.tar.gzip")
	if err != nil {
		t.Fatal(err)
	}
	base, err := mutate.AppendLayers(empty.Image, layer)
	if err != nil {
		t.Fatal(err)
	}
	base, err = mutate.ConfigFile(base, &v1.ConfigFile{OS: "linux", Architecture: "amd64"})
	if err != nil {
		t.Fatal(err)
	}
	layers := map[string]bool{}
	recordLayer := func(layer v1.Layer) { d, _ := layer.Digest(); layers[d.String()] = true }
	recordLayer(layer)
	var mu sync.Mutex
	var gets, uploads int64
	var outageResponses int
	outage, corrupt, failManifest, rateLimit := false, false, false, false
	sourceRegistry := registry.New(registry.Logger(log.New(io.Discard, "", 0)))
	destinationRegistry := registry.New(registry.Logger(log.New(io.Discard, "", 0)))
	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		down, bad, limited := outage, corrupt, rateLimit
		if limited {
			rateLimit = false
		}
		mu.Unlock()
		if down {
			mu.Lock()
			outageResponses++
			mu.Unlock()
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		if limited {
			http.Error(w, "quota", http.StatusTooManyRequests)
			return
		}
		if r.Method == "GET" && strings.Contains(r.URL.Path, "/blobs/") && layers[r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]] {
			rr := httptest.NewRecorder()
			sourceRegistry.ServeHTTP(rr, r)
			for k, v := range rr.Header() {
				w.Header()[k] = v
			}
			body := rr.Body.Bytes()
			if bad && len(body) > 0 {
				body = bytes.Repeat([]byte("x"), len(body))
			}
			mu.Lock()
			gets += int64(len(body))
			mu.Unlock()
			w.WriteHeader(rr.Code)
			w.Write(body)
			return
		}
		sourceRegistry.ServeHTTP(w, r)
	}))
	defer src.Close()
	dst := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if (r.Method == "PATCH" || r.Method == "PUT") && strings.Contains(r.URL.Path, "/blobs/uploads/") {
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
			sum := fmt.Sprintf("sha256:%x", sha256.Sum256(body))
			if layers[sum] {
				mu.Lock()
				uploads += int64(len(body))
				mu.Unlock()
			}
		}
		mu.Lock()
		fail := failManifest
		mu.Unlock()
		if fail && r.Method == "PUT" && strings.Contains(r.URL.Path, "/manifests/") {
			http.Error(w, "interrupted after layer upload", http.StatusForbidden)
			return
		}
		destinationRegistry.ServeHTTP(w, r)
	}))
	defer dst.Close()
	publish := func(target string, image v1.Image) string {
		t.Helper()
		ref, _ := name.NewTag(strings.TrimPrefix(src.URL, "http://") + "/mar/" + target + ":source")
		if err := remote.Write(ref, image); err != nil {
			t.Fatal(err)
		}
		digest, _ := image.Digest()
		return ref.Context().Digest(digest.String()).Name()
	}
	destination := func(target, tag string) string {
		return strings.TrimPrefix(dst.URL, "http://") + "/images:" + target + "-" + tag
	}
	copy := func(source, destination string) error {
		img, err := readImage(ctx, source, authn.Anonymous)
		if err != nil {
			return err
		}
		return copyImage(ctx, img, destination, authn.Anonymous)
	}
	refs := map[string]string{}
	for _, target := range Targets {
		refs[target] = publish(target, base)
	}
	for _, target := range Targets {
		if err := copy(refs[target], destination(target, "v1")); err != nil {
			t.Fatal(err)
		}
	}
	compressed, _ := layer.Compressed()
	blob, _ := io.ReadAll(compressed)
	compressed.Close()
	if gets != int64(len(blob)) || uploads != int64(len(blob)) {
		t.Fatalf("fresh shared layer copied repeatedly: GET=%d upload=%d want=%d", gets, uploads, len(blob))
	}
	gets, uploads = 0, 0
	for _, target := range Targets {
		if err := copy(refs[target], destination(target, "v1")); err != nil {
			t.Fatal(err)
		}
	}
	if gets != 0 || uploads != 0 {
		t.Fatalf("unchanged install transferred layer payloads GET=%d upload=%d", gets, uploads)
	}
	newLayer, _ := random.Layer(2048, "application/vnd.docker.image.rootfs.diff.tar.gzip")
	recordLayer(newLayer)
	changed, _ := mutate.AppendLayers(base, newLayer)
	source := publish("codex", changed)
	gets, uploads = 0, 0
	if err := copy(source, destination("codex", "v2")); err != nil {
		t.Fatal(err)
	}
	compressed, _ = newLayer.Compressed()
	newBlob, _ := io.ReadAll(compressed)
	compressed.Close()
	if gets != int64(len(newBlob)) || uploads != int64(len(newBlob)) {
		t.Fatalf("changed image must transfer only missing layer GET=%d upload=%d want=%d", gets, uploads, len(newBlob))
	}
	// Interrupt after blob upload and before manifest publication. Retrying must
	// use the orphaned-but-present layer without reading it from the source.
	interruptedLayer, _ := random.Layer(1024, "application/vnd.docker.image.rootfs.diff.tar.gzip")
	recordLayer(interruptedLayer)
	interrupted, _ := mutate.AppendLayers(base, interruptedLayer)
	source = publish("muse", interrupted)
	failManifest = true
	if err := copy(source, destination("muse", "resume")); err == nil {
		t.Fatal("interruption accepted")
	}
	failManifest = false
	gets, uploads = 0, 0
	if err := copy(source, destination("muse", "resume")); err != nil {
		t.Fatal(err)
	}
	if gets != 0 || uploads != 0 {
		t.Fatalf("resume repeated completed layer GET=%d upload=%d", gets, uploads)
	}
	// Refuse conflict before fetching any source layers.
	gets, uploads = 0, 0
	if err := copy(source, destination("codex", "v1")); err == nil {
		t.Fatal("conflicting tag overwritten")
	}
	if gets != 0 || uploads != 0 {
		t.Fatal("conflict transferred layers")
	}
	rateLimit = true
	if err := copy(refs["trusted"], destination("trusted", "after429")); err != nil {
		t.Fatalf("transient quota did not recover: %v", err)
	}
	// Failures stay explicit; no substitution or success from missing/corrupt data.
	if _, err := readImage(ctx, strings.TrimPrefix(src.URL, "http://")+"/mar/missing@sha256:"+strings.Repeat("a", 64), authn.Anonymous); err == nil {
		t.Fatal("missing source accepted")
	}
	wrongPlatform, _ := mutate.ConfigFile(base, &v1.ConfigFile{OS: "linux", Architecture: "arm64"})
	wrong := publish("arm", wrongPlatform)
	if _, err := readImage(ctx, wrong, authn.Anonymous); err == nil {
		t.Fatal("wrong architecture accepted")
	}
	// Use a never-copied layer so corruption reaches the blob verification path.
	damagedLayer, _ := random.Layer(3072, "application/vnd.docker.image.rootfs.diff.tar.gzip")
	recordLayer(damagedLayer)
	damaged, _ := mutate.AppendLayers(base, damagedLayer)
	badSource := publish("damaged", damaged)
	corrupt = true
	if err := copy(badSource, destination("damaged", "v1")); err == nil {
		t.Fatal("corrupt layer accepted")
	}
	corrupt = false
	mu.Lock()
	outage = true
	mu.Unlock()
	// Observe real 503 responses and the actionable registry classification.
	// This budget exceeds the production transport's three bounded retries.
	requestCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	_, outageErr := readImage(requestCtx, refs["trusted"], authn.Anonymous)
	cancel()
	var failure *Error
	if !errors.As(outageErr, &failure) || failure.Reason != "image_read_failed" || failure.Registry != "source" || failure.HTTPStatus != http.StatusServiceUnavailable {
		t.Fatalf("outage must report source HTTP 503 with an actionable error: %+v", outageErr)
	}
	mu.Lock()
	observed := outageResponses
	outage = false
	mu.Unlock()
	if observed == 0 {
		t.Fatal("outage test did not observe an HTTP 503 response")
	}
	if err := copy(refs["trusted"], destination("trusted", "after-outage")); err != nil {
		t.Fatalf("registry recovery could not resume: %v", err)
	}
	// Cancellation is separate from a registry outage and must stop locally.
	requestCtx, cancel = context.WithCancel(ctx)
	cancel()
	if _, err := readImage(requestCtx, refs["trusted"], authn.Anonymous); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled copy: %v", err)
	}
	if err := copy(badSource, destination("damaged", "v1")); err != nil {
		t.Fatalf("corrupt transfer could not resume: %v", err)
	}
}

func TestSourceManifestDigestMismatchStopsBeforeLayers(t *testing.T) {
	image, err := mutate.ConfigFile(empty.Image, &v1.ConfigFile{OS: "linux", Architecture: "amd64"})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := image.RawManifest()
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/" {
			w.WriteHeader(200)
			return
		}
		requests++
		if !strings.Contains(r.URL.Path, "/manifests/") {
			t.Error("digest mismatch fetched image content before rejecting manifest")
		}
		w.Header().Set("Content-Type", "application/vnd.docker.distribution.manifest.v2+json")
		w.Write(raw)
	}))
	defer server.Close()
	_, err = readImage(context.Background(), strings.TrimPrefix(server.URL, "http://")+"/mar/codex@sha256:"+strings.Repeat("a", 64), authn.Anonymous)
	var failure *Error
	if !errors.As(err, &failure) || (failure.Reason != "image_platform" && failure.Reason != "image_read_failed") || requests == 0 {
		t.Fatalf("manifest digest mismatch accepted or unclassified: %v requests=%d", err, requests)
	}
}

// codeBucket is an artifacts bucket that honors If-None-Match. With lost set
// it stores an object but loses the response; with down set it stores nothing.
type codeBucket struct {
	objects    map[string]string // S3 checksum by key
	bytes      map[string]int64
	lost, down bool
	writes     int
}

func (b *codeBucket) PutObject(_ context.Context, in *s3.PutObjectInput, _ ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	key := aws.ToString(in.Key)
	if _, exists := b.objects[key]; b.down || exists && aws.ToString(in.IfNoneMatch) == "*" {
		return nil, errors.New("refused")
	}
	body, _ := io.ReadAll(in.Body)
	b.objects[key], b.bytes[key] = aws.ToString(in.ChecksumSHA256), int64(len(body))
	b.writes++
	if b.lost {
		return nil, errors.New("connection reset")
	}
	return &s3.PutObjectOutput{}, nil
}
func (b *codeBucket) HeadObject(_ context.Context, in *s3.HeadObjectInput, _ ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	key := aws.ToString(in.Key)
	if _, exists := b.objects[key]; !exists {
		return nil, errors.New("not found")
	}
	return &s3.HeadObjectOutput{ChecksumSHA256: aws.String(b.objects[key]), ContentLength: aws.Int64(b.bytes[key])}, nil
}

func TestLambdaCodeIsStagedOnceAndOnlyWhenItMatchesTheRelease(t *testing.T) {
	archives, release := LambdaArchives{}, Bundle{LambdaCode: map[string]CodeIdentity{}}
	for _, name := range LambdaPackages {
		archives[name] = []byte("code of " + name)
		release.LambdaCode[name] = IdentifyCode(archives[name])
	}
	webhook := "lambda-code/" + release.LambdaCode["webhook"].SHA256 + "/webhook.zip"
	other := maps.Clone(archives)
	other["webhook"] = []byte("another build")
	for _, c := range []struct {
		name     string
		bucket   codeBucket
		archives LambdaArchives
		existing map[string]string
		reason   string
		writes   int
	}{
		{name: "new release", archives: archives, writes: 4},
		{name: "write response lost", bucket: codeBucket{lost: true}, archives: archives, writes: 4},
		{name: "another build", archives: other, reason: "lambda_code_mismatch"},
		{name: "stored object differs", archives: archives, existing: map[string]string{webhook: "other"}, reason: "lambda_code_conflict", writes: 1},
		{name: "bucket unavailable", bucket: codeBucket{down: true}, archives: archives, reason: "lambda_code_upload_failed"},
	} {
		t.Run(c.name, func(t *testing.T) {
			b := c.bucket
			b.objects, b.bytes = map[string]string{}, map[string]int64{}
			maps.Copy(b.objects, c.existing)
			err := StageLambdaCode(t.Context(), &b, "bucket", "111122223333", release, c.archives)
			var typed *Error
			if errors.As(err, &typed); (err == nil) != (c.reason == "") || err != nil && typed.Reason != c.reason || b.writes != c.writes {
				t.Fatalf("staging: %v, %d writes", err, b.writes)
			}
			if err != nil {
				return
			}
			if err = StageLambdaCode(t.Context(), &b, "bucket", "111122223333", release, c.archives); err != nil || b.writes != c.writes {
				t.Fatalf("staging again: %v, %d writes", err, b.writes)
			}
		})
	}
}
