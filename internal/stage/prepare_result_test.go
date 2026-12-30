package stage

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
	"github.com/conn-castle/multi-agent-reviewer/internal/testevidence"
)

func TestLoadRunRejectsInvalidPrepareResults(t *testing.T) {
	compress := func(t *testing.T, body []byte) []byte {
		t.Helper()
		var buf bytes.Buffer
		writer := gzip.NewWriter(&buf)
		if _, err := writer.Write(body); err != nil {
			t.Fatal(err)
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	for _, tc := range []struct {
		name, message string
		change        func(*prepareResult)
		body          func(*testing.T, []byte) []byte

		cause error
	}{
		{name: "corrupt gzip", message: "gzip could not be verified", body: func(t *testing.T, valid []byte) []byte {
			valid[len(valid)-8] ^= 1
			return valid
		}},
		{name: "trailing gzip", message: "trailing data", body: func(t *testing.T, valid []byte) []byte {
			return append(valid, compress(t, nil)...)
		}},
		{name: "unknown manifest field", message: "run manifest was not valid JSON", change: func(r *prepareResult) {
			r.Manifest = bytes.Replace(r.Manifest, []byte("{"), []byte(`{"unknown":true,`), 1)
		}},
		{name: "wrong diff", message: "diff failed checksum", change: func(r *prepareResult) { r.Diff = []byte("changed diff") }, cause: artifacts.ErrIntegrity},
		{name: "large diff", message: "diff exceeds size limit", change: func(r *prepareResult) {
			r.Diff = make([]byte, findings.DiffLimitBytes+1)
		}, cause: artifacts.ErrSizeLimit},
		{name: "large manifest", message: "manifest exceeds size limit", change: func(r *prepareResult) {
			r.Manifest = make([]byte, artifacts.MaxManifestBytes+1)
		}, cause: artifacts.ErrSizeLimit},
		{name: "large compressed result", message: "exceeds size limit", body: func(t *testing.T, _ []byte) []byte {
			return make([]byte, MaxPrepareResultBytes+1)
		}, cause: artifacts.ErrSizeLimit},
		{name: "large decoded result", message: "decoded Prepare result exceeds size limit", body: func(t *testing.T, _ []byte) []byte {
			return compress(t, make([]byte, maxPrepareResultJSON+1))
		}, cause: artifacts.ErrSizeLimit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newMemStore()
			seedRun(t, store, nativeFixture{"codex", codexReview})
			loaded, err := LoadRunManifest(t.Context(), store, testBucket, testRun)
			if err != nil {
				t.Fatal(err)
			}
			result := prepareResult{Schema: prepareResultSchema, Manifest: loaded.Raw,
				Diff: []byte(testDiff), Measurements: telemetry.TaskMeasurements{Events: []telemetry.Event{}}}
			if tc.change != nil {
				tc.change(&result)
			}
			body, err := json.Marshal(result)
			if err != nil {
				t.Fatal(err)
			}
			body = compress(t, body)
			if tc.body != nil {
				body = tc.body(t, body)
			}
			store.put(t, artifacts.PrepareResultPath, body)
			_, err = LoadPreparedRun(t.Context(), store, "mar-dev-bucket", testRun)
			if err == nil || !strings.Contains(err.Error(), tc.message) || tc.cause != nil && !errors.Is(err, tc.cause) {
				t.Fatalf("got %v, want %q (%v)", err, tc.message, tc.cause)
			}
		})
	}
	if _, err := LoadPreparedRun(t.Context(), newMemStore(), "mar-dev-bucket", testRun); !errors.Is(err, ErrPreparationMissing) {
		t.Fatal(err)
	}
}

func TestStreamingPrepareResultEnforcesCompressedLimit(t *testing.T) {
	store := newMemStore()
	seedRun(t, store, nativeFixture{"codex", codexReview})
	body, err := json.Marshal(prepareResult{
		Schema: prepareResultSchema, Manifest: fixtureManifest(t, store),
		Diff: []byte(testDiff), Measurements: telemetry.TaskMeasurements{Events: []telemetry.Event{}},
	})
	if err != nil {
		t.Fatal(err)
	}
	body = append(body, bytes.Repeat([]byte(" "), maxPrepareResultJSON-len(body))...)
	compress := func(extra []byte) []byte {
		t.Helper()
		var buf bytes.Buffer
		writer, err := gzip.NewWriterLevel(&buf, gzip.NoCompression)
		if err != nil {
			t.Fatal(err)
		}
		writer.Extra = extra
		if _, err := writer.Write(body); err != nil {
			t.Fatal(err)
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	withoutExtra := len(compress(nil))
	for _, size := range []int{MaxPrepareResultBytes, MaxPrepareResultBytes + 1} {
		// The gzip extra field adds its two-byte length and the padding.
		raw := compress(make([]byte, size-withoutExtra-2))
		if len(raw) != size {
			t.Fatalf("compressed fixture has %d bytes, want %d", len(raw), size)
		}
		_, _, err := decodePrepareResult(bytes.NewReader(raw), testRun)
		if size == MaxPrepareResultBytes && err != nil || size > MaxPrepareResultBytes && !errors.Is(err, artifacts.ErrSizeLimit) {
			t.Fatalf("compressed size %d: %v", size, err)
		}
	}
	// A read that fails after the gzip member is not trailing data.
	reset := errors.New("connection reset")
	_, _, err = decodePrepareResult(io.MultiReader(bytes.NewReader(compress(nil)), iotest.ErrReader(reset)), testRun)
	if !errors.Is(err, reset) {
		t.Fatalf("read error after the result: %v", err)
	}
}

func TestManifestOnlyReadClassifiesDecodeAndTransportErrors(t *testing.T) {
	store := newMemStore()
	seedRun(t, store, nativeFixture{"codex", codexReview})
	raw := fixtureManifest(t, store)
	const field = `{"schema_version":"prepare-result.v1","run_manifest"`
	limit := base64.StdEncoding.EncodedLen(artifacts.MaxManifestBytes) + 256
	bundle := func(manifest []byte) string {
		return field + `:"` + base64.StdEncoding.EncodeToString(manifest) + `","measurements":{"events":[]},"diff":""}`
	}
	valid := bundle(raw)
	wrongID := bundle(bytes.Replace(raw, []byte(testRun), []byte("wrongidentity000"), 1))
	invalidJSON := bundle([]byte("{"))
	atLimit := func(prefix string) string { return strings.Repeat(" ", limit-len(prefix)) + prefix }
	reset := errors.New("connection reset")
	unavailable := &smithy.GenericAPIError{Code: "ServiceUnavailable", Message: "test service returned HTTP 503"}
	for _, tc := range []struct {
		name       string
		payload    string
		bodyErr    error
		class      reviewer.Classification
		cause      error
		sizeLimit  bool
		wantSyntax bool
		message    string
	}{
		{name: "valid", payload: valid, class: reviewer.Success},
		{name: "valid with read-ahead error", payload: valid, bodyErr: reset, class: reviewer.Success},
		{name: "valid at exhausted window", payload: atLimit(valid), class: reviewer.Success},
		{name: "transport on the read that drains the window", payload: atLimit(field), bodyErr: reset,
			class: reviewer.ArtifactTransfer, cause: io.EOF},
		{name: "deadline inside manifest", payload: field + `:"a`, bodyErr: context.DeadlineExceeded,
			class: reviewer.ArtifactTransfer, cause: context.DeadlineExceeded},
		{name: "cancellation inside schema key", payload: `{"schema_ver`, bodyErr: context.Canceled,
			class: reviewer.ArtifactTransfer, cause: context.Canceled},
		{name: "5xx before gzip header", bodyErr: unavailable, class: reviewer.ArtifactTransfer, cause: unavailable},
		{name: "non-transport download limit", payload: field, bodyErr: artifacts.ErrSizeLimit,
			class: reviewer.InvalidOutput, cause: artifacts.ErrSizeLimit, sizeLimit: true},
		{name: "limit exactly between tokens", payload: atLimit(field), class: reviewer.InvalidOutput, cause: io.EOF, sizeLimit: true},
		{name: "limit splits schema key", payload: atLimit(`{"schema_ver`), class: reviewer.InvalidOutput,
			cause: io.ErrUnexpectedEOF, sizeLimit: true},
		{name: "limit splits manifest value", payload: atLimit(field + `:"a`), class: reviewer.InvalidOutput,
			cause: io.ErrUnexpectedEOF, sizeLimit: true},
		{name: "short object", payload: field + `:"a`, class: reviewer.InvalidOutput, cause: io.ErrUnexpectedEOF},
		{name: "invalid identity at exhausted window", payload: atLimit(wrongID), class: reviewer.InvalidOutput,
			message: "run manifest identity is invalid"},
		{name: "invalid identity with read-ahead error", payload: wrongID, bodyErr: reset, class: reviewer.InvalidOutput,
			message: "run manifest identity is invalid"},
		{name: "invalid manifest JSON at exhausted window with read-ahead error", payload: atLimit(invalidJSON),
			bodyErr: reset, class: reviewer.InvalidOutput, wantSyntax: true, message: "run manifest was not valid JSON"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var compressed bytes.Buffer
			if tc.payload != "" {
				writer := gzip.NewWriter(&compressed)
				if _, err := io.WriteString(writer, tc.payload); err != nil {
					t.Fatal(err)
				}
				if err := writer.Close(); err != nil {
					t.Fatal(err)
				}
			}
			body := &terminalManifestBody{Reader: bytes.NewReader(compressed.Bytes()), terminal: tc.bodyErr}
			client := &prepareResultClient{key: store.key(artifacts.PrepareResultPath), body: body, size: int64(compressed.Len())}
			loaded, err := LoadRunManifest(t.Context(), &artifacts.S3{Client: client}, "mar-dev-bucket", testRun)
			if got := reviewer.Classify(err); got != tc.class || !body.closed || tc.bodyErr != nil && !body.delivered {
				t.Fatalf("classification=%s closed=%t read error delivered=%t err=%v", got, body.closed, body.delivered, err)
			}
			if tc.class == reviewer.Success {
				if !bytes.Equal(loaded.Raw, raw) {
					t.Fatal("manifest bytes changed")
				}
				return
			}
			var classified *reviewer.Error
			if !errors.As(err, &classified) || classified.Phase != "prepare_manifest" {
				t.Fatalf("failure phase: %v", err)
			}
			if errors.Is(err, artifacts.ErrSizeLimit) != tc.sizeLimit || tc.cause != nil && !errors.Is(err, tc.cause) {
				t.Fatalf("wanted size limit=%t and cause %v, got %v", tc.sizeLimit, tc.cause, err)
			}
			if tc.bodyErr != nil && errors.Is(err, tc.bodyErr) != (tc.class == reviewer.ArtifactTransfer || tc.sizeLimit) {
				t.Fatalf("unexpected transport error attribution: %v", err)
			}
			var syntax *json.SyntaxError
			if errors.As(err, &syntax) != tc.wantSyntax || !strings.Contains(err.Error(), tc.message) {
				t.Fatalf("wanted syntax error=%t and message %q, got %v", tc.wantSyntax, tc.message, err)
			}
		})
	}
}

type terminalManifestBody struct {
	*bytes.Reader
	terminal  error
	delivered bool
	closed    bool
}

func (b *terminalManifestBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if b.Len() == 0 && b.terminal != nil {
		b.delivered = true
		return n, b.terminal
	}
	return n, err
}

func (b *terminalManifestBody) Close() error {
	b.closed = true
	return nil
}

func TestManifestOnlyReadClassifiesOpenFailures(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cause error
		size  int64
		class reviewer.Classification
	}{
		{"service unavailable", testevidence.APIError{Code: "ServiceUnavailable", Status: 503, RequestID: "req-1"}, 0, reviewer.ArtifactTransfer},
		{"object exceeds compressed limit", artifacts.ErrSizeLimit, MaxPrepareResultBytes + 1, reviewer.InvalidOutput},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &prepareResultClient{key: "runs/" + testRun + "/" + artifacts.PrepareResultPath, size: tc.size}
			body := &terminalManifestBody{Reader: bytes.NewReader(nil)}
			if tc.size > 0 {
				client.body = body
			} else {
				client.getErr = tc.cause
			}
			_, err := LoadRunManifest(t.Context(), &artifacts.S3{Client: client}, "mar-dev-bucket", testRun)
			var classified *reviewer.Error
			if !errors.As(err, &classified) || classified.Classification != tc.class ||
				classified.Phase != "prepare_manifest" || !errors.Is(err, tc.cause) || tc.size > 0 && !body.closed {
				t.Fatalf("phase or class incorrect: closed=%t err=%v", body.closed, err)
			}
		})
	}
}

// Use the production writer and S3 opener with a body that rejects reads past
// a small prefix of a result whose diff is near the allowed maximum.
func TestLoadRunManifestClosesNearLimitResultWithoutReadingDiff(t *testing.T) {
	store := newMemStore()
	seedRun(t, store, nativeFixture{"codex", codexReview})
	seed, err := DecodeRunManifest(fixtureManifest(t, store), testRun)
	if err != nil {
		t.Fatal(err)
	}
	diff := make([]byte, findings.DiffLimitBytes-1)
	if _, err := rand.New(rand.NewSource(1)).Read(diff); err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()
	contents := map[string][]byte{"checkout.tar.gz": []byte("checkout"), "diff.patch": diff}
	for i, pin := range seed.Manifest.Artifacts {
		body := contents[pin.Path]
		if err := os.WriteFile(filepath.Join(work, pin.Path), body, 0600); err != nil {
			t.Fatal(err)
		}
		size, hash := artifacts.HashBytes(body)
		seed.Manifest.Artifacts[i].SizeBytes, seed.Manifest.Artifacts[i].SHA256 = size, hash
	}
	raw, err := json.Marshal(seed.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	size, hash := artifacts.HashBytes(raw)
	result := prepare.Result{Manifest: seed.Manifest, ManifestBytes: raw, ManifestSize: size, ManifestSHA256: hash}
	delete(store.Objects, store.key(artifacts.PrepareResultPath))
	if err := UploadRun(t.Context(), store, "mar-dev-bucket", result, work); err != nil {
		t.Fatal(err)
	}
	key := store.key(artifacts.PrepareResultPath)
	archived := store.Objects[key]
	const maxPrefix = 64 << 10
	if len(archived) < 4<<20 {
		t.Fatalf("test result too compressible: %d bytes", len(archived))
	}
	probe := &guardedResultBody{reader: bytes.NewReader(archived), remaining: maxPrefix}
	client := &prepareResultClient{key: key, body: probe, size: int64(len(archived))}
	loaded, err := LoadRunManifest(t.Context(), &artifacts.S3{Client: client}, "mar-dev-bucket", testRun)
	if err != nil || loaded.Size != size || loaded.SHA256 != hash || !bytes.Equal(loaded.Raw, raw) {
		t.Fatalf("manifest-only read: size=%d digest=%s err=%v", loaded.Size, loaded.SHA256, err)
	}
	if !probe.closed || probe.remaining == 0 || probe.remaining == maxPrefix {
		t.Fatalf("body closed=%t, response bytes read=%d", probe.closed, maxPrefix-probe.remaining)
	}

	probe = &guardedResultBody{reader: bytes.NewReader(archived), remaining: maxPrefix}
	client.body, client.size = probe, MaxPrepareResultBytes+1
	if _, err := LoadRunManifest(t.Context(), &artifacts.S3{Client: client}, "mar-dev-bucket", testRun); !errors.Is(err, artifacts.ErrSizeLimit) {
		t.Fatalf("oversized S3 object: %v", err)
	}
	if !probe.closed || probe.remaining != maxPrefix {
		t.Fatal("oversized S3 object reached the decoder")
	}
}

type guardedResultBody struct {
	reader    *bytes.Reader
	remaining int
	closed    bool
}

func (b *guardedResultBody) Read(p []byte) (int, error) {
	if b.remaining <= 0 {
		return 0, errors.New("manifest-only reader requested the diff")
	}
	n, err := b.reader.Read(p[:min(len(p), b.remaining)])
	b.remaining -= n
	return n, err
}

func (b *guardedResultBody) Close() error {
	b.closed = true
	return nil
}

type prepareResultClient struct {
	artifacts.Client
	key    string
	body   io.ReadCloser
	size   int64
	getErr error
}

func (c *prepareResultClient) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	out := &s3.ListObjectsV2Output{}
	if aws.ToString(in.Prefix) == c.key {
		out.Contents = []types.Object{{Key: aws.String(c.key)}}
	}
	return out, nil
}

func (c *prepareResultClient) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	if aws.ToString(in.Key) != c.key {
		return nil, errors.New("unexpected result key")
	}
	if c.getErr != nil {
		return nil, c.getErr
	}
	return &s3.GetObjectOutput{Body: c.body, ContentLength: &c.size}, nil
}

func fixtureManifest(t *testing.T, store *memStore) []byte {
	t.Helper()
	loaded, err := LoadRunManifest(t.Context(), store, testBucket, testRun)
	if err != nil {
		t.Fatal(err)
	}
	return loaded.Raw
}
