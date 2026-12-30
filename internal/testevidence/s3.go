package testevidence

import (
	"bytes"
	"context"
	"io"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
)

// ListKeys inventories the objects under a prefix in a test bucket.
func ListKeys(ctx context.Context, client *s3.Client, bucket, prefix string) ([]string, error) {
	pages := s3.NewListObjectsV2Paginator(client, &s3.ListObjectsV2Input{
		Bucket: aws.String(bucket), Prefix: aws.String(prefix),
	})
	var keys []string
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, object := range page.Contents {
			keys = append(keys, aws.ToString(object.Key))
		}
	}
	return keys, nil
}

// APIError carries allowlisted service metadata and private SDK text.
type APIError struct {
	Code      string
	Status    int
	RequestID string
}

func (e APIError) Error() string            { return e.ErrorMessage() }
func (e APIError) ErrorCode() string        { return e.Code }
func (e APIError) ErrorMessage() string     { return "sensitive PRIVATE_SDK_TEXT" }
func (e APIError) HTTPStatusCode() int      { return e.Status }
func (e APIError) ServiceRequestID() string { return e.RequestID }

func (e APIError) ErrorFault() smithy.ErrorFault {
	if e.Status >= 500 {
		return smithy.FaultServer
	}
	return smithy.FaultClient
}

// S3Objects models the SDK calls used by single-bucket tests with MaxKeys=1.
// Callers must serialize access to the map and its methods.
type S3Objects map[string][]byte

func (objects *S3Objects) PutObject(in *s3.PutObjectInput) (*s3.PutObjectOutput, error) {
	key := aws.ToString(in.Key)
	if _, exists := (*objects)[key]; exists && aws.ToString(in.IfNoneMatch) == "*" {
		return nil, APIError{Code: "PreconditionFailed", Status: 412}
	}
	body, err := io.ReadAll(in.Body)
	if err != nil {
		return nil, err
	}
	if *objects == nil {
		*objects = make(S3Objects)
	}
	(*objects)[key] = body
	return &s3.PutObjectOutput{}, nil
}

func (objects S3Objects) GetObject(in *s3.GetObjectInput) (*s3.GetObjectOutput, error) {
	body, ok := objects[aws.ToString(in.Key)]
	if !ok {
		return nil, APIError{Code: "NoSuchKey", Status: 404}
	}
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(body)), ContentLength: aws.Int64(int64(len(body)))}, nil
}

func (objects S3Objects) ListObjectsV2(in *s3.ListObjectsV2Input) (*s3.ListObjectsV2Output, error) {
	prefix := aws.ToString(in.Prefix)
	var first string
	for key := range objects {
		if strings.HasPrefix(key, prefix) && (first == "" || key < first) {
			first = key
		}
	}
	out := &s3.ListObjectsV2Output{}
	if first != "" {
		out.Contents = []types.Object{{Key: aws.String(first)}}
	}
	return out, nil
}
