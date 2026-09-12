package artifacts

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"log"
	"os"
	"sort"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
)

func TestValidBucketAndPaths(t *testing.T) {
	if !ValidBucket("mar-dev-artifacts") || ValidBucket("AB") || ValidBucket("192.168.1.1") {
		t.Fatal("bucket validation")
	}
	if err := ValidRelativePath("context/README.md"); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"/abs", "a/../b", "../x", "a//b", "a/./b", "", "run-manifest.json/../x"} {
		if err := ValidRelativePath(bad); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
	if !ValidID("abcdefghijklmnop") || ValidID("short") || ValidID("ABCDEFGHIJKLMNOP") {
		t.Fatal("id validation")
	}
	prefix, err := NormalizationPrefix("abcdefghijklmnop", "normalize0000001")
	if err != nil {
		t.Fatal(err)
	}
	if prefix != "runs/abcdefghijklmnop/normalization/normalize0000001" {
		t.Fatalf("prefix=%s", prefix)
	}
	key, err := NormalizationKey("abcdefghijklmnop", "normalize0000001", "normalized-output")
	if err != nil {
		t.Fatal(err)
	}
	if key != "runs/abcdefghijklmnop/normalization/normalize0000001/normalized-output" {
		t.Fatalf("key=%s", key)
	}
	if _, err := NormalizationPrefix("abcdefghijklmnop", "bad"); err == nil {
		t.Fatal("invalid attempt id was accepted")
	}
}

func TestPutImmutableRequestContract(t *testing.T) {
	body := []byte("prepared input")
	sum := sha256.Sum256(body)
	hexSum := hex.EncodeToString(sum[:])
	fake := &memoryS3{t: t, objects: map[string][]byte{}}
	store := &S3{Client: fake}
	if err := store.PutImmutable(context.Background(), "mar-dev-bucket", "runs/abcdefghijklmnop/diff.patch", bytes.NewReader(body), int64(len(body)), hexSum, "text/plain; charset=utf-8"); err != nil {
		t.Fatal(err)
	}
	if len(fake.puts) != 1 {
		t.Fatalf("puts=%d", len(fake.puts))
	}
	in := fake.puts[0]
	if aws.ToString(in.IfNoneMatch) != "*" {
		t.Fatalf("IfNoneMatch=%q", aws.ToString(in.IfNoneMatch))
	}
	if in.ServerSideEncryption != types.ServerSideEncryptionAes256 {
		t.Fatalf("sse=%q", in.ServerSideEncryption)
	}
	if aws.ToString(in.ChecksumSHA256) != base64.StdEncoding.EncodeToString(sum[:]) {
		t.Fatalf("checksum=%q", aws.ToString(in.ChecksumSHA256))
	}
	if aws.ToString(in.ContentType) != "text/plain; charset=utf-8" {
		t.Fatalf("content-type=%q", aws.ToString(in.ContentType))
	}
	if aws.ToInt64(in.ContentLength) != int64(len(body)) {
		t.Fatalf("length=%d", aws.ToInt64(in.ContentLength))
	}
	if !fake.usedNopRetryer {
		t.Fatal("PutObject was allowed to retry")
	}
}

func TestPutImmutableCollisionIsExplicit(t *testing.T) {
	body := []byte("one")
	_, hexSum := HashBytes(body)
	fake := &memoryS3{t: t, objects: map[string][]byte{"runs/abcdefghijklmnop/diff.patch": body}}
	store := &S3{Client: fake}
	logs := captureLogs(t)
	err := store.PutImmutable(context.Background(), "mar-dev-bucket", "runs/abcdefghijklmnop/diff.patch", bytes.NewReader(body), int64(len(body)), hexSum, "text/plain")
	if err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("err=%v", err)
	}
	if strings.Contains(err.Error(), "PreconditionFailed") || strings.Contains(err.Error(), "AKIA") {
		t.Fatalf("leaked AWS detail: %v", err)
	}
	if strings.Contains(logs(), "failed:") {
		t.Fatalf("logged normal collision: %s", logs())
	}
}

type conflictClient struct{ *memoryS3 }

func (conflictClient) PutObject(context.Context, *s3.PutObjectInput, ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	return nil, &smithy.GenericAPIError{Code: "ConditionalRequestConflict", Message: "sensitive-detail-must-not-escape"}
}
func TestConditionalConflictHasSecretSafeTypedError(t *testing.T) {
	body := []byte("claim")
	size, sum := HashBytes(body)
	logs := captureLogs(t)
	err := (&S3{Client: conflictClient{}}).PutImmutable(context.Background(), "mar-dev-bucket", "review-heads/42/79/head.json", bytes.NewReader(body), size, sum, "application/json")
	if !errors.Is(err, ErrConditionalConflict) || strings.Contains(err.Error(), "sensitive-detail") {
		t.Fatalf("err=%v", err)
	}
	if strings.Contains(logs(), "failed:") {
		t.Fatalf("logged normal conflict: %s", logs())
	}
}

func captureLogs(t *testing.T) func() string {
	t.Helper()
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return buf.String
}

func TestGetVerifiedRejectsCorruptAndMissing(t *testing.T) {
	body := []byte("snapshot")
	_, hexSum := HashBytes(body)
	fake := &memoryS3{t: t, objects: map[string][]byte{"runs/abcdefghijklmnop/diff.patch": []byte("corrupted")}}
	store := &S3{Client: fake}
	var buf bytes.Buffer
	err := store.GetVerified(context.Background(), "mar-dev-bucket", "runs/abcdefghijklmnop/diff.patch", &buf, int64(len(body)), hexSum)
	if err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("corrupt err=%v", err)
	}
	err = store.GetVerified(context.Background(), "mar-dev-bucket", "runs/abcdefghijklmnop/missing.patch", &buf, 1, hexSum)
	if err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("missing err=%v", err)
	}
}

func TestGetExactRejectsObjectsOverManifestLimit(t *testing.T) {
	body := bytes.Repeat([]byte("m"), MaxManifestBytes+1)
	fake := &memoryS3{t: t, objects: map[string][]byte{"runs/abcdefghijklmnop/run-manifest.json": body}}
	store := &S3{Client: fake}
	var buf bytes.Buffer
	_, _, err := store.GetExact(context.Background(), "mar-dev-bucket", "runs/abcdefghijklmnop/run-manifest.json", &buf, MaxManifestBytes)
	if err == nil || !strings.Contains(err.Error(), "exceeded the download limit") {
		t.Fatalf("oversize err=%v", err)
	}
	if buf.Len() > MaxManifestBytes {
		t.Fatalf("buffered %d bytes", buf.Len())
	}
}

func TestGetExactAcceptsManifestSizedObject(t *testing.T) {
	body := []byte(`{"schema_version":"run-manifest.v1"}`)
	fake := &memoryS3{t: t, objects: map[string][]byte{"runs/abcdefghijklmnop/run-manifest.json": body}}
	store := &S3{Client: fake}
	var buf bytes.Buffer
	size, sum, err := store.GetExact(context.Background(), "mar-dev-bucket", "runs/abcdefghijklmnop/run-manifest.json", &buf, MaxManifestBytes)
	if err != nil {
		t.Fatal(err)
	}
	wantSize, wantSum := HashBytes(body)
	if size != wantSize || sum != wantSum || !bytes.Equal(buf.Bytes(), body) {
		t.Fatalf("size=%d sum=%s body=%q", size, sum, buf.Bytes())
	}
}

func TestExactObjectExistsUsesOneExactPrefixResult(t *testing.T) {
	key := "runs/abcdefghijklmnop/providers/codex/review/codexattempt0001/manifest.json"
	fake := &memoryS3{t: t, objects: map[string][]byte{key + ".old": []byte("stale")}}
	store := &S3{Client: fake}
	found, err := store.ExactObjectExists(context.Background(), "mar-dev-bucket", key)
	if err != nil || found {
		t.Fatalf("prefix sibling became exact object: found=%v err=%v", found, err)
	}
	if len(fake.lists) != 1 || aws.ToString(fake.lists[0].Prefix) != key || aws.ToInt32(fake.lists[0].MaxKeys) != 1 {
		t.Fatalf("existence list was not exact and bounded: %+v", fake.lists)
	}
	fake.objects[key] = []byte("canonical")
	found, err = store.ExactObjectExists(context.Background(), "mar-dev-bucket", key)
	if err != nil || !found {
		t.Fatalf("exact object not found: found=%v err=%v", found, err)
	}
}

func TestExactObjectExistsPreservesListDenial(t *testing.T) {
	key := "runs/abcdefghijklmnop/providers/codex/review/codexattempt0001/manifest.json"
	fake := &memoryS3{t: t, listErr: diagnosticAPIError{code: "AccessDenied", status: 403, request: "list-request-1"}}
	_, err := (&S3{Client: fake}).ExactObjectExists(context.Background(), "mar-dev-bucket", key)
	if err == nil || !strings.Contains(err.Error(), "ListObjectsV2") || !strings.Contains(err.Error(), "code=AccessDenied") || !strings.Contains(err.Error(), "request_id=list-request-1") {
		t.Fatalf("list denial was hidden: %v", err)
	}
}

func TestGetVerifiedAcceptsExactObject(t *testing.T) {
	body := []byte("snapshot")
	size, hexSum := HashBytes(body)
	fake := &memoryS3{t: t, objects: map[string][]byte{"runs/abcdefghijklmnop/diff.patch": body}}
	store := &S3{Client: fake}
	var buf bytes.Buffer
	if err := store.GetVerified(context.Background(), "mar-dev-bucket", "runs/abcdefghijklmnop/diff.patch", &buf, size, hexSum); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(buf.Bytes(), body) {
		t.Fatalf("got %q", buf.Bytes())
	}
}

func TestHeadBucketHidesAWSDetails(t *testing.T) {
	store := &S3{Client: &memoryS3{t: t, headErr: errors.New("AccessDenied: AKIAIOSFODNN7EXAMPLE")}}
	err := store.HeadBucket(context.Background(), "mar-dev-bucket")
	if err == nil || !strings.Contains(err.Error(), "S3 HeadBucket mar-dev-bucket failed") {
		t.Fatalf("err=%v", err)
	}
	if strings.Contains(err.Error(), "AKIA") || strings.Contains(err.Error(), "AccessDenied") {
		t.Fatalf("leaked AWS detail: %v", err)
	}
}

func TestHashRegularFileStreamsAndRejectsSymlinks(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/blob"
	body := []byte("prepared checkout bytes")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	size, sum, err := HashRegularFile(path)
	if err != nil {
		t.Fatal(err)
	}
	wantSize, wantSum := HashBytes(body)
	if size != wantSize || sum != wantSum {
		t.Fatalf("size=%d sum=%s", size, sum)
	}
	link := dir + "/link"
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if _, _, err := HashRegularFile(link); err == nil {
		t.Fatal("symlink was hashed")
	}
}

func TestGetVerifiedStopsAfterExpectedSize(t *testing.T) {
	huge := bytes.Repeat([]byte("x"), 1<<20)
	_, hexSum := HashBytes([]byte("want"))
	fake := &memoryS3{t: t, objects: map[string][]byte{"runs/abcdefghijklmnop/diff.patch": huge}}
	store := &S3{Client: fake}
	var buf bytes.Buffer
	err := store.GetVerified(context.Background(), "mar-dev-bucket", "runs/abcdefghijklmnop/diff.patch", &buf, 4, hexSum)
	if err == nil {
		t.Fatal("oversize object was accepted")
	}
	if buf.Len() > 5 {
		t.Fatalf("wrote %d unbounded bytes", buf.Len())
	}
}

func TestNewIDHasFixedAlphabetAndLength(t *testing.T) {
	seen := map[string]struct{}{}
	for i := 0; i < 8; i++ {
		id, err := NewID()
		if err != nil || !ValidID(id) {
			t.Fatalf("id=%q err=%v", id, err)
		}
		seen[id] = struct{}{}
	}
	if len(seen) < 2 {
		t.Fatal("ids were not random")
	}
}

type memoryS3 struct {
	t              *testing.T
	objects        map[string][]byte
	puts           []*s3.PutObjectInput
	lists          []*s3.ListObjectsV2Input
	usedNopRetryer bool
	headErr        error
	listErr        error
}

type diagnosticAPIError struct {
	code, request string
	status        int
}

func (e diagnosticAPIError) Error() string                 { return e.code }
func (e diagnosticAPIError) ErrorCode() string             { return e.code }
func (e diagnosticAPIError) ErrorMessage() string          { return "sensitive" }
func (e diagnosticAPIError) ErrorFault() smithy.ErrorFault { return smithy.FaultClient }
func (e diagnosticAPIError) HTTPStatusCode() int           { return e.status }
func (e diagnosticAPIError) ServiceRequestID() string      { return e.request }

func (m *memoryS3) HeadBucket(context.Context, *s3.HeadBucketInput, ...func(*s3.Options)) (*s3.HeadBucketOutput, error) {
	if m.headErr != nil {
		return nil, m.headErr
	}
	return &s3.HeadBucketOutput{}, nil
}

func (m *memoryS3) PutObject(_ context.Context, in *s3.PutObjectInput, optFns ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	opts := s3.Options{}
	for _, fn := range optFns {
		fn(&opts)
	}
	if _, ok := opts.Retryer.(aws.NopRetryer); ok {
		m.usedNopRetryer = true
	}
	m.puts = append(m.puts, in)
	key := aws.ToString(in.Key)
	if _, exists := m.objects[key]; exists && aws.ToString(in.IfNoneMatch) == "*" {
		return nil, &smithy.GenericAPIError{Code: "PreconditionFailed", Message: "conflict"}
	}
	body, err := io.ReadAll(in.Body)
	if err != nil {
		return nil, err
	}
	if m.objects == nil {
		m.objects = map[string][]byte{}
	}
	m.objects[key] = body
	return &s3.PutObjectOutput{}, nil
}

func (m *memoryS3) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	body, ok := m.objects[aws.ToString(in.Key)]
	if !ok {
		return nil, &smithy.GenericAPIError{Code: "NoSuchKey", Message: "missing"}
	}
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(body))}, nil
}

func (m *memoryS3) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	m.lists = append(m.lists, in)
	if m.listErr != nil {
		return nil, m.listErr
	}
	prefix := aws.ToString(in.Prefix)
	keys := make([]string, 0, len(m.objects))
	for key := range m.objects {
		if strings.HasPrefix(key, prefix) {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	out := &s3.ListObjectsV2Output{}
	if len(keys) > 0 {
		out.Contents = []types.Object{{Key: aws.String(keys[0])}}
	}
	return out, nil
}
