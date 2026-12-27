package lifecycle

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	stypes "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/logbudget/logbudgettest"
)

type memoryCacheObjects struct {
	puts   []*s3.PutObjectInput
	bodies map[string][]byte
	meta   map[string]map[string]string
	sse    map[string]stypes.ServerSideEncryption
	kmsID  map[string]string
}

func (m *memoryCacheObjects) PutObject(_ context.Context, in *s3.PutObjectInput, _ ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	if m.bodies == nil {
		m.bodies = map[string][]byte{}
		m.meta = map[string]map[string]string{}
		m.sse = map[string]stypes.ServerSideEncryption{}
		m.kmsID = map[string]string{}
	}
	raw, _ := io.ReadAll(in.Body)
	key := aws.ToString(in.Key)
	m.puts = append(m.puts, in)
	m.bodies[key] = raw
	m.meta[key] = in.Metadata
	m.sse[key] = in.ServerSideEncryption
	m.kmsID[key] = aws.ToString(in.SSEKMSKeyId)
	return &s3.PutObjectOutput{VersionId: aws.String("v1")}, nil
}

func (m *memoryCacheObjects) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	key := aws.ToString(in.Key)
	return &s3.GetObjectOutput{
		Body:                 io.NopCloser(bytes.NewReader(m.bodies[key])),
		Metadata:             m.meta[key],
		ServerSideEncryption: m.sse[key],
		SSEKMSKeyId:          aws.String(m.kmsID[key]),
		VersionId:            aws.String("v1"),
	}, nil
}

func TestCacheSupportsAES256AndKMSEncryptionModes(t *testing.T) {
	empty := Cache{API: &memoryCacheObjects{}, Bucket: "cache", Account: "111122223333", KeyARN: ""}
	if _, err := empty.Write(context.Background(), "initialization/r.json", map[string]string{"ok": "1"}); err == nil {
		t.Fatal("Write accepted empty KeyARN")
	}
	if _, err := empty.PutTemplate(context.Background(), "us-east-1", "operations/1/templates/app.json", []byte(`{}`)); err == nil {
		t.Fatal("PutTemplate accepted empty KeyARN")
	}
	if _, err := empty.Read(context.Background(), "initialization/r.json", 4096); err == nil {
		t.Fatal("Read accepted empty KeyARN")
	}

	for _, tc := range []struct {
		name    string
		keyARN  string
		wantSSE stypes.ServerSideEncryption
		wantKMS string
	}{
		{name: "none sentinel uses AES256", keyARN: "none", wantSSE: stypes.ServerSideEncryptionAes256},
		{name: "KMS key uses aws:kms", keyARN: "arn:aws:kms:us-east-1:111122223333:key/abc", wantSSE: stypes.ServerSideEncryptionAwsKms, wantKMS: "arn:aws:kms:us-east-1:111122223333:key/abc"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := &memoryCacheObjects{}
			c := Cache{API: api, Bucket: "cache", Account: "111122223333", KeyARN: tc.keyARN}
			if _, err := c.Write(context.Background(), "initialization/r.json", map[string]string{"ok": "1"}); err != nil {
				t.Fatalf("Write failed: %v", err)
			}
			if _, err := c.PutTemplate(context.Background(), "us-east-1", "operations/1/templates/app.json", []byte(`{}`)); err != nil {
				t.Fatalf("PutTemplate failed: %v", err)
			}
			if len(api.puts) != 2 {
				t.Fatalf("got %d PutObject calls, want 2", len(api.puts))
			}
			for i, put := range api.puts {
				if put.ServerSideEncryption != tc.wantSSE || aws.ToString(put.SSEKMSKeyId) != tc.wantKMS {
					t.Fatalf("put[%d] sse=%q kms=%q, want sse=%q kms=%q", i, put.ServerSideEncryption, aws.ToString(put.SSEKMSKeyId), tc.wantSSE, tc.wantKMS)
				}
			}
			got, err := c.Read(context.Background(), "initialization/r.json", 4096)
			if err != nil || !bytes.Contains(got, []byte(`"ok":"1"`)) {
				t.Fatalf("Read failed: got=%q err=%v", got, err)
			}

			if tc.keyARN == "none" {
				// Retained KMS-encrypted objects remain readable after switching to AES256 mode.
				api.sse["initialization/r.json"] = stypes.ServerSideEncryptionAwsKms
				api.kmsID["initialization/r.json"] = "arn:aws:kms:us-east-1:111122223333:key/retained-legacy"
				if retained, err := c.Read(context.Background(), "initialization/r.json", 4096); err != nil || !bytes.Contains(retained, []byte(`"ok":"1"`)) {
					t.Fatalf("Read failed on retained KMS object under none mode: got=%q err=%v", retained, err)
				}
				// External-account KMS keys, unencrypted, or empty-KMS-key objects must still fail closed.
				api.kmsID["initialization/r.json"] = "arn:aws:kms:us-east-1:999988887777:key/external-account"
				if _, err := c.Read(context.Background(), "initialization/r.json", 4096); err == nil {
					t.Fatal("Read accepted external-account aws:kms object in none mode")
				}
				api.kmsID["initialization/r.json"] = ""
				if _, err := c.Read(context.Background(), "initialization/r.json", 4096); err == nil {
					t.Fatal("Read accepted aws:kms object with empty SSEKMSKeyId")
				}
			} else {
				// Mismatched encryption mode or unexpected KMS key ID must fail closed.
				api.sse["initialization/r.json"] = stypes.ServerSideEncryptionAwsKms
				api.kmsID["initialization/r.json"] = "arn:aws:kms:us-east-1:111122223333:key/wrong"
				if _, err := c.Read(context.Background(), "initialization/r.json", 4096); err == nil {
					t.Fatal("Read accepted mismatched encryption proof")
				}
			}

			// Corrupt sha256 metadata must also fail closed.
			sum := sha256.Sum256([]byte("other"))
			api.sse["initialization/r.json"] = tc.wantSSE
			api.kmsID["initialization/r.json"] = tc.wantKMS
			api.meta["initialization/r.json"] = map[string]string{"sha256": hex.EncodeToString(sum[:])}
			if _, err := c.Read(context.Background(), "initialization/r.json", 4096); err == nil {
				t.Fatal("Read accepted mismatched sha256 metadata")
			}
		})
	}
}

type interruptedObjects struct{ getErr error }

func (interruptedObjects) PutObject(context.Context, *s3.PutObjectInput, ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	return nil, errors.New("private upload text")
}

func (o interruptedObjects) GetObject(context.Context, *s3.GetObjectInput, ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	return &s3.GetObjectOutput{Body: io.NopCloser(iotest.ErrReader(&net.OpError{Op: "read", Err: errors.New("private transport text")}))}, o.getErr
}

func TestInterruptedCacheCallsAreExplained(t *testing.T) {
	logs := logbudgettest.Capture(t, "lifecycle")
	c := Cache{API: interruptedObjects{}, Bucket: "cache", Account: "111122223333", KeyARN: "none"}
	const advice = "; try again, and check the MAR logs if this repeats"
	if _, err := c.Read(t.Context(), "initialization/r.json", 4096); SafeDiagnostic(err) != "could not read the update file from S3"+advice {
		t.Fatalf("read: %q", SafeDiagnostic(err))
	}
	for _, getErr := range []error{nil, errors.New("private download text")} {
		c.API = interruptedObjects{getErr}
		if _, err := c.Write(t.Context(), "initialization/r.json", "receipt"); SafeDiagnostic(err) != "could not confirm that the update file was saved to S3"+advice {
			t.Fatalf("write: %q", SafeDiagnostic(err))
		}
	}
	if got := logs.String(); !strings.Contains(got, `"*net.OpError"`) || strings.Count(got, "lifecycle_cache_read_failed") != 2 || strings.Count(got, "lifecycle_cache_write_unconfirmed") != 2 || strings.Contains(got, "private") {
		t.Fatalf("log: %s", got)
	}
}
