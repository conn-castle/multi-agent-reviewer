package artifacts

import (
	"context"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
)

// ListKeys lists an artifact folder, including every page. It is separate
// from Store because callers that attest an exact object never list folders.
// Every listed key is returned for the caller to classify, so one stray key
// cannot hide the others; a failed or inconsistent listing is an error. Only
// the prefix is checked: a returned key is untrusted and may hold control
// characters or empty, "." or ".." segments, so callers validate each key
// before reading it, logging it or building a path from it.
func (s *S3) ListKeys(ctx context.Context, bucket, prefix string) ([]string, error) {
	invalid := failure.New("S3 artifact folder listing invalid")
	if s == nil || !ValidBucket(bucket) || !strings.HasSuffix(prefix, "/") ||
		validObjectKey(strings.TrimSuffix(prefix, "/")) != nil {
		return nil, invalid
	}
	client, ok := s.Client.(listClient)
	if !ok {
		return nil, failure.New("S3 artifact folder listing unavailable")
	}
	ctx, observe := observeS3(ctx)
	var keys []string
	var token *string
	seen := map[string]bool{}
	for {
		out, err := client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
			Bucket: aws.String(bucket), Prefix: aws.String(prefix), ContinuationToken: token,
		}, observe)
		if err != nil {
			return nil, storageFailure(ctx, "ListObjectsV2", prefix, err)
		}
		if out == nil {
			return nil, invalid
		}
		for _, item := range out.Contents {
			key := aws.ToString(item.Key)
			if !strings.HasPrefix(key, prefix) {
				return nil, invalid
			}
			keys = append(keys, key)
		}
		if !aws.ToBool(out.IsTruncated) {
			return keys, nil
		}
		token = out.NextContinuationToken
		if value := aws.ToString(token); value == "" || seen[value] {
			return nil, invalid
		} else {
			seen[value] = true
		}
	}
}
