package install

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/conn-castle/multi-agent-reviewer/internal/testevidence"
)

type initialCache struct {
	objects testevidence.S3Objects
	owner   string
}

func (c *initialCache) PutObject(_ context.Context, in *s3.PutObjectInput, _ ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	c.owner = aws.ToString(in.ExpectedBucketOwner)
	if aws.ToString(in.IfNoneMatch) != "*" {
		return nil, errors.New("mutable template write")
	}
	if _, err := c.objects.PutObject(in); err != nil {
		return nil, err
	}
	return nil, errors.New("synthetic lost upload response")
}
func (c *initialCache) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	return c.objects.GetObject(in)
}

func TestLargeInitialLifecycleTemplateUsesImmutableIndependentCacheAndReconcilesLostUpload(t *testing.T) {
	raw := []byte(strings.Repeat("x", 60000))
	cache := &initialCache{}
	const baseURL = "https://owned-setup-cache.s3.us-east-1.amazonaws.com/"
	url, e := retainInitialTemplate(context.Background(), cache, "owned-setup-cache", "111122223333", "us-east-1", strings.Repeat("a", 64), raw)
	if e != nil {
		t.Fatal(e)
	}
	if !strings.HasPrefix(url, baseURL+"lifecycle/") || cache.owner != "111122223333" || !bytes.Equal(cache.objects[strings.TrimPrefix(url, baseURL)], raw) {
		t.Fatal("template escaped approved cache/account or lost immutable content")
	}
	if _, e = retainInitialTemplate(context.Background(), cache, "owned-setup-cache", "111122223333", "us-east-1", strings.Repeat("a", 64), []byte("changed template")); e == nil {
		t.Fatal("same immutable template key was reused for changed content")
	}
}
