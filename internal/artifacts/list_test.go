package artifacts

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

type listPages struct {
	Client
	read func(*s3.ListObjectsV2Input) (*s3.ListObjectsV2Output, error)
}

func (l listPages) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	return l.read(in)
}

func TestListKeysReportsEveryPageOrAReadFailure(t *testing.T) {
	const prefix = "runs/abcdefghijklmnop/extraction/codex/normattempt00001/evidence/agent-output/"
	readDenied := errors.New("second page unavailable")
	for _, kind := range []string{"complete", "second page denied", "repeated token"} {
		t.Run(kind, func(t *testing.T) {
			var calls int
			client := listPages{read: func(in *s3.ListObjectsV2Input) (*s3.ListObjectsV2Output, error) {
				calls++
				if aws.ToString(in.Bucket) != "test-bucket" || aws.ToString(in.Prefix) != prefix {
					t.Fatalf("unexpected list request: %+v", in)
				}
				if calls == 1 && in.ContinuationToken == nil {
					return &s3.ListObjectsV2Output{IsTruncated: aws.Bool(true), NextContinuationToken: aws.String("next"),
						Contents: []types.Object{{Key: aws.String(prefix + "first")}}}, nil
				}
				if calls != 2 || aws.ToString(in.ContinuationToken) != "next" {
					t.Fatalf("unexpected page %d with token %q", calls, aws.ToString(in.ContinuationToken))
				}
				switch kind {
				case "second page denied":
					return nil, readDenied
				case "repeated token":
					return &s3.ListObjectsV2Output{IsTruncated: aws.Bool(true), NextContinuationToken: aws.String("next")}, nil
				}
				return &s3.ListObjectsV2Output{
					Contents: []types.Object{{Key: aws.String(prefix + "second")}},
				}, nil
			}}
			keys, err := (&S3{Client: client}).ListKeys(context.Background(), "test-bucket", prefix)
			if kind == "complete" {
				if err != nil || !reflect.DeepEqual(keys, []string{prefix + "first", prefix + "second"}) {
					t.Fatalf("keys = %v, err = %v", keys, err)
				}
			} else if keys != nil || err == nil || (kind == "second page denied" && !errors.Is(err, readDenied)) {
				t.Fatalf("partial listing reported as successful: keys = %v, err = %v", keys, err)
			}
		})
	}
}

func TestListKeysReturnsStrayKeysForTheCallerToClassify(t *testing.T) {
	const prefix = "runs/abcdefghijklmnop/extraction/codex/normattempt00001/evidence/agent-output/"
	listed := []string{prefix + "0/task/", prefix + "0/task/../x", prefix + "0/task/x\x01", prefix + "0/task/000001-part.gz"}
	client := listPages{read: func(*s3.ListObjectsV2Input) (*s3.ListObjectsV2Output, error) {
		var contents []types.Object
		for _, key := range listed {
			contents = append(contents, types.Object{Key: aws.String(key)})
		}
		return &s3.ListObjectsV2Output{Contents: contents}, nil
	}}
	keys, err := (&S3{Client: client}).ListKeys(context.Background(), "test-bucket", prefix)
	if err != nil || !reflect.DeepEqual(keys, listed) {
		t.Fatalf("keys = %q, err = %v", keys, err)
	}
	listed = append(listed, "runs/abcdefghijklmnop/elsewhere")
	if keys, err := (&S3{Client: client}).ListKeys(context.Background(), "test-bucket", prefix); keys != nil || err == nil {
		t.Fatalf("key outside the prefix accepted: keys = %q, err = %v", keys, err)
	}
}
