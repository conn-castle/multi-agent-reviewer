package install

import (
	"bytes"
	"context"
	"errors"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"io"
	"strings"
	"testing"
)

type initialCache struct {
	body   []byte
	writes int
	owner  string
}

func (c *initialCache) PutObject(_ context.Context, in *s3.PutObjectInput, _ ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	c.writes++
	c.owner = aws.ToString(in.ExpectedBucketOwner)
	if aws.ToString(in.IfNoneMatch) != "*" {
		return nil, errors.New("mutable template write")
	}
	if c.body != nil {
		return nil, errors.New("already retained")
	}
	c.body, _ = io.ReadAll(in.Body)
	return nil, errors.New("synthetic lost upload response")
}
func (c *initialCache) GetObject(context.Context, *s3.GetObjectInput, ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(c.body))}, nil
}
func TestLargeInitialLifecycleTemplateUsesImmutableIndependentCacheAndReconcilesLostUpload(t *testing.T) {
	raw := []byte(strings.Repeat("x", 60000))
	cache := &initialCache{}
	url, e := retainInitialTemplate(context.Background(), cache, "owned-setup-cache", "111122223333", "us-east-1", strings.Repeat("a", 64), raw)
	if e != nil {
		t.Fatal(e)
	}
	if !strings.HasPrefix(url, "https://owned-setup-cache.s3.us-east-1.amazonaws.com/lifecycle/") || cache.owner != "111122223333" || !bytes.Equal(cache.body, raw) {
		t.Fatal("template escaped approved cache/account or lost immutable content")
	}
	if _, e = retainInitialTemplate(context.Background(), cache, "owned-setup-cache", "111122223333", "us-east-1", strings.Repeat("a", 64), []byte("changed template")); e == nil {
		t.Fatal("same immutable template key was reused for changed content")
	}
}
