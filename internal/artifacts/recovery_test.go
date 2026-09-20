package artifacts

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

type unreliableS3 struct {
	*memoryS3
	mode                string
	putsAttempted, gets int
}

func (c *unreliableS3) PutObject(ctx context.Context, in *s3.PutObjectInput, opts ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	c.putsAttempted++
	if c.mode == "denied" {
		return nil, diagnosticAPIError{code: "AccessDenied", status: 403, request: "denied"}
	}
	if c.putsAttempted == 1 || c.mode == "exhausted" {
		switch c.mode {
		case "lost-response":
			if _, err := c.memoryS3.PutObject(ctx, in, opts...); err != nil {
				return nil, err
			}
		case "mismatch":
			c.objects[aws.ToString(in.Key)] = []byte("different")
		}
		// Consume part of the stream before failure to exercise rewind.
		_, _ = io.CopyN(io.Discard, in.Body, 2)
		return nil, diagnosticAPIError{code: "ServiceUnavailable", status: 503, request: "upload-123"}
	}
	return c.memoryS3.PutObject(ctx, in, opts...)
}
func (c *unreliableS3) GetObject(ctx context.Context, in *s3.GetObjectInput, opts ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	c.gets++
	if c.mode == "read-denied" {
		return nil, diagnosticAPIError{code: "AccessDenied", status: 403, request: "read-123"}
	}
	out, err := c.memoryS3.GetObject(ctx, in, opts...)
	if err == nil && (c.mode == "broken-download" && c.gets == 1 || c.mode == "broken-always") {
		out.Body = io.NopCloser(io.MultiReader(strings.NewReader("ab"), brokenReader{}))
	}
	if err == nil && c.mode == "oversized-interruption" && c.gets == 1 {
		out.Body = io.NopCloser(&oversizedInterruptedReader{})
	}
	return out, err
}

type oversizedInterruptedReader struct{}

func (*oversizedInterruptedReader) Read(p []byte) (int, error) {
	return copy(p, "abcdefg"), io.ErrUnexpectedEOF
}

type brokenReader struct{}

func (brokenReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func TestVerifiedUploadRecovery(t *testing.T) {
	for _, tc := range []struct {
		mode    string
		puts    int
		success bool
	}{
		{"lost-response", 1, true}, {"transient", 2, true}, {"exhausted", 3, false}, {"denied", 1, false}, {"mismatch", 1, false}, {"read-denied", 1, false},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			t.Parallel()
			c := &unreliableS3{memoryS3: &memoryS3{t: t, objects: map[string][]byte{}}, mode: tc.mode}
			body := []byte("abcdef")
			size, sum := HashBytes(body)
			key := "runs/abcdefghijklmnop/diff.patch"
			err := PutVerified(context.Background(), &S3{Client: c}, "mar-test", key, bytes.NewReader(body), size, sum, "text/plain")
			if (err == nil) != tc.success || c.putsAttempted != tc.puts {
				t.Fatalf("puts=%d err=%v", c.putsAttempted, err)
			}
			if tc.success && !bytes.Equal(c.objects[key], body) {
				t.Fatal("upload did not preserve bytes")
			}
			if tc.mode == "mismatch" && string(c.objects[key]) != "different" {
				t.Fatal("existing different object overwritten")
			}
		})
	}
}

func TestVerifiedDownloadRecovery(t *testing.T) {
	for _, mode := range []string{"broken-download", "oversized-interruption", "broken-always", "read-denied", "wrong-hash"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			body := []byte("abcdef")
			size, sum := HashBytes(body)
			key := "runs/abcdefghijklmnop/diff.patch"
			c := &unreliableS3{memoryS3: &memoryS3{t: t, objects: map[string][]byte{key: body}}, mode: mode}
			if mode == "wrong-hash" {
				_, sum = HashBytes([]byte("ghijkl"))
			}
			file, err := os.Create(filepath.Join(t.TempDir(), "output"))
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			err = ReadVerified(context.Background(), &S3{Client: c}, "mar-test", key, file, size, sum)
			want := 1
			if mode == "broken-download" || mode == "oversized-interruption" {
				want = 2
			}
			if mode == "broken-always" {
				want = 3
			}
			if c.gets != want || (err == nil) != (mode == "broken-download" || mode == "oversized-interruption") {
				t.Fatalf("gets=%d err=%v", c.gets, err)
			}
			if err == nil {
				file.Seek(0, io.SeekStart)
				got, _ := io.ReadAll(file)
				if !bytes.Equal(got, body) {
					t.Fatalf("duplicated/partial bytes %q", got)
				}
			}
		})
	}
}

func TestExactReadRecoversWithoutDuplicatingOutput(t *testing.T) {
	key := "runs/abcdefghijklmnop/run-manifest.json"
	body := []byte(`{"hello":"world"}`)
	c := &unreliableS3{memoryS3: &memoryS3{t: t, objects: map[string][]byte{key: body}}, mode: "broken-download"}
	var output bytes.Buffer
	size, sum, err := (&S3{Client: c}).GetExact(context.Background(), "mar-test", key, &output, 1024)
	wantSize, wantSum := HashBytes(body)
	if err != nil || c.gets != 2 || size != wantSize || sum != wantSum || !bytes.Equal(output.Bytes(), body) {
		t.Fatalf("gets=%d body=%q err=%v", c.gets, output.Bytes(), err)
	}
}

func TestCancelledUploadDoesNotWrite(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c := &unreliableS3{memoryS3: &memoryS3{t: t}}
	size, sum := HashBytes([]byte("a"))
	err := PutVerified(ctx, &S3{Client: c}, "mar-test", "runs/abcdefghijklmnop/diff.patch", strings.NewReader("a"), size, sum, "text/plain")
	if !errors.Is(err, context.Canceled) || c.putsAttempted != 0 {
		t.Fatalf("puts=%d err=%v", c.putsAttempted, err)
	}
}
