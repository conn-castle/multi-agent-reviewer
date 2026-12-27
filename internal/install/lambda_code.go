package install

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// LambdaPackages are MAR's Lambda deployment packages, each built from the
// command of the same name. It mirrors LAMBDA_PACKAGES in
// infrastructure/lib/lambda-code.ts.
var LambdaPackages = []string{"management", "webhook", "review-status", "review-recorder"}

// CodeIdentity pins one Lambda deployment package.
type CodeIdentity struct {
	SHA256 string `json:"sha256"`
	Bytes  int64  `json:"bytes"`
}

// LambdaArchives are the deployment packages a release worker carries, by name.
type LambdaArchives map[string][]byte

func IdentifyCode(raw []byte) CodeIdentity {
	sum := sha256.Sum256(raw)
	return CodeIdentity{SHA256: hex.EncodeToString(sum[:]), Bytes: int64(len(raw))}
}

// maxLambdaCodeBytes is far above a real package and within a single PutObject.
const maxLambdaCodeBytes = 64 << 20

func (b Bundle) validateLambdaCode() error {
	if len(b.LambdaCode) != len(LambdaPackages) {
		return fail("release_invalid", fmt.Sprintf("release must have exactly %d Lambda packages", len(LambdaPackages)), nil)
	}
	for _, name := range LambdaPackages {
		if pin := b.LambdaCode[name]; !digestPattern.MatchString("sha256:"+pin.SHA256) || pin.Bytes < 1 || pin.Bytes > maxLambdaCodeBytes {
			return fail("release_invalid", fmt.Sprintf("release Lambda package %s has no valid SHA-256 and size", name), nil)
		}
	}
	return nil
}

// ControllerDigest identifies the code of the management and updater Lambdas.
func (b Bundle) ControllerDigest() string {
	return "sha256:" + b.LambdaCode["management"].SHA256
}

func lambdaCodeKey(name, sha string) string { return "lambda-code/" + sha + "/" + name + ".zip" }

type codeStore interface {
	PutObject(context.Context, *s3.PutObjectInput, ...func(*s3.Options)) (*s3.PutObjectOutput, error)
	HeadObject(context.Context, *s3.HeadObjectInput, ...func(*s3.Options)) (*s3.HeadObjectOutput, error)
}

// StageLambdaCode copies the release's Lambda packages into the installation's
// artifacts bucket, where CloudFormation reads them. Every archive is checked
// against the release before the first write, and an object that already exists
// is reused only when S3's own checksum of it matches.
func StageLambdaCode(ctx context.Context, store codeStore, bucket, account string, b Bundle, archives LambdaArchives) error {
	if bucket == "" || !accountPattern.MatchString(account) {
		return fail("lambda_code_binding", "Lambda package destination is invalid", nil)
	}
	for _, name := range LambdaPackages {
		if IdentifyCode(archives[name]) != b.LambdaCode[name] {
			return fail("lambda_code_mismatch", fmt.Sprintf("the worker's %s Lambda package differs from the accepted release", name), nil)
		}
	}
	for _, name := range LambdaPackages {
		pin := b.LambdaCode[name]
		sum, _ := hex.DecodeString(pin.SHA256)
		checksum, key := base64.StdEncoding.EncodeToString(sum), lambdaCodeKey(name, pin.SHA256)
		_, err := store.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(key), ExpectedBucketOwner: aws.String(account),
			Body: bytes.NewReader(archives[name]), ContentType: aws.String("application/zip"), IfNoneMatch: aws.String("*"),
			ChecksumAlgorithm: s3types.ChecksumAlgorithmSha256, ChecksumSHA256: aws.String(checksum)})
		if err == nil {
			continue
		}
		// The key exists, or the response to a completed write was lost.
		head, read := store.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(key), ExpectedBucketOwner: aws.String(account), ChecksumMode: s3types.ChecksumModeEnabled})
		if read != nil || head == nil {
			return awsFailure(ctx, "lambda_code_upload_failed", fmt.Sprintf("store the %s Lambda package", name), "S3", "PutObject", key, err)
		}
		if aws.ToString(head.ChecksumSHA256) != checksum || aws.ToInt64(head.ContentLength) != pin.Bytes {
			return fail("lambda_code_conflict", fmt.Sprintf("the stored %s Lambda package differs from its content address; refusing to use it", name), nil)
		}
	}
	return nil
}
