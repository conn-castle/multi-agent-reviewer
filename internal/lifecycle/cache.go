package lifecycle

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	stypes "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/conn-castle/multi-agent-reviewer/internal/install"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
)

var errCacheUnconfigured = errors.New("the encrypted S3 bucket for update files is not configured")

type RecoveryObjects interface {
	PutObject(context.Context, *s3.PutObjectInput, ...func(*s3.Options)) (*s3.PutObjectOutput, error)
	GetObject(context.Context, *s3.GetObjectInput, ...func(*s3.Options)) (*s3.GetObjectOutput, error)
}

// Cache is the encrypted lifecycle bucket: schema receipts and update templates.
type Cache struct {
	API                     RecoveryObjects
	Bucket, Account, KeyARN string
}

func (c Cache) useAES256() bool {
	return c.KeyARN == "none"
}

func (c Cache) Write(ctx context.Context, key string, value any) (string, error) {
	body, e := json.Marshal(value)
	if e != nil {
		return "", e
	}
	sum := sha256.Sum256(body)
	hash := hex.EncodeToString(sum[:])
	if c.Account == "" || c.Bucket == "" || c.KeyARN == "" {
		return "", errCacheUnconfigured
	}
	in := &s3.PutObjectInput{Bucket: aws.String(c.Bucket), ExpectedBucketOwner: aws.String(c.Account), Key: aws.String(key), Body: bytes.NewReader(body), IfNoneMatch: aws.String("*"), Metadata: map[string]string{"sha256": hash}, ContentType: aws.String("application/json")}
	if c.useAES256() {
		in.ServerSideEncryption = stypes.ServerSideEncryptionAes256
	} else {
		in.ServerSideEncryption = stypes.ServerSideEncryptionAwsKms
		in.SSEKMSKeyId = aws.String(c.KeyARN)
	}
	_, e = c.API.PutObject(ctx, in)
	if e != nil {
		// An ambiguous response is accepted only when the exact immutable bytes
		// were retained. Never overwrite independently recovered credentials.
		got, read := c.Read(ctx, key, int64(len(body)))
		if read != nil {
			// Neither error's text is screened, so only the cause fields are logged.
			e = &install.Error{Message: "could not confirm that the update file was saved to S3; try again, and check the MAR logs if this repeats", Cause: errors.Join(e, read)}
			slog.ErrorContext(ctx, "lifecycle_cache_write_unconfirmed", logctx.CauseOf(e).Attr())
			return "", e
		}
		if !bytes.Equal(got, body) {
			return "", errors.New("an update file with the same name but different content already exists in S3")
		}
	}
	return key, nil
}

// PutTemplate stores a CloudFormation template for one update and returns the
// versioned HTTPS URL CloudFormation reads it from.
func (c Cache) PutTemplate(ctx context.Context, region, key string, raw []byte) (string, error) {
	if c.Account == "" || c.Bucket == "" || c.KeyARN == "" {
		return "", errCacheUnconfigured
	}
	in := &s3.PutObjectInput{Bucket: aws.String(c.Bucket), ExpectedBucketOwner: aws.String(c.Account), Key: aws.String(key), Body: bytes.NewReader(raw), ContentType: aws.String("application/json")}
	if c.useAES256() {
		in.ServerSideEncryption = stypes.ServerSideEncryptionAes256
	} else {
		in.ServerSideEncryption = stypes.ServerSideEncryptionAwsKms
		in.SSEKMSKeyId = aws.String(c.KeyARN)
	}
	out, e := c.API.PutObject(ctx, in)
	if e != nil {
		return "", fmt.Errorf("upload update template %s: %s", key, SafeDiagnostic(e))
	}
	if out == nil || aws.ToString(out.VersionId) == "" {
		return "", errors.New("update template upload returned no object version")
	}
	u := url.URL{Scheme: "https", Host: fmt.Sprintf("%s.s3.%s.amazonaws.com", c.Bucket, region), Path: "/" + key, RawQuery: url.Values{"versionId": {aws.ToString(out.VersionId)}}.Encode()}
	return u.String(), nil
}
func (c Cache) Read(ctx context.Context, key string, limit int64) ([]byte, error) {
	body, _, e := c.readVersion(ctx, key, limit)
	return body, e
}

func (c Cache) readVersion(ctx context.Context, key string, limit int64) ([]byte, string, error) {
	if c.Account == "" || c.Bucket == "" || c.KeyARN == "" {
		return nil, "", errCacheUnconfigured
	}
	out, e := c.API.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(c.Bucket), ExpectedBucketOwner: aws.String(c.Account), Key: aws.String(key)})
	if e != nil {
		return nil, "", e
	}
	if out == nil || out.Body == nil {
		return nil, "", errors.New("S3 returned an empty update file")
	}
	defer out.Body.Close()
	body, e := io.ReadAll(io.LimitReader(out.Body, limit+1))
	if e != nil {
		message := "could not read the update file from S3"
		if errors.Is(e, io.ErrUnexpectedEOF) {
			message += " because the download ended early"
		}
		e = &install.Error{Message: message + "; try again, and check the MAR logs if this repeats", Cause: e}
		slog.ErrorContext(ctx, "lifecycle_cache_read_failed", logctx.CauseOf(e).Attr())
		return nil, "", e
	}
	if int64(len(body)) > limit {
		return nil, "", errors.New("the update file in S3 is larger than allowed")
	}
	sum := sha256.Sum256(body)
	encryptionOK := out.ServerSideEncryption == stypes.ServerSideEncryptionAwsKms && aws.ToString(out.SSEKMSKeyId) == c.KeyARN
	if c.useAES256() {
		// Accept AES256 objects and retained same-account KMS-encrypted objects written before retiring RecoveryKey.
		encryptionOK = (out.ServerSideEncryption == stypes.ServerSideEncryptionAes256 && aws.ToString(out.SSEKMSKeyId) == "") ||
			(out.ServerSideEncryption == stypes.ServerSideEncryptionAwsKms && isSameAccountKMSKeyARN(aws.ToString(out.SSEKMSKeyId), c.Account))
	}
	if !encryptionOK || out.Metadata["sha256"] != hex.EncodeToString(sum[:]) {
		return nil, "", errors.New("the update file in S3 is not encrypted as expected or its content changed")
	}
	return body, aws.ToString(out.VersionId), nil
}

func isSameAccountKMSKeyARN(keyARN, account string) bool {
	if account == "" {
		return false
	}
	parts := strings.SplitN(keyARN, ":", 6)
	return len(parts) == 6 && parts[0] == "arn" && parts[1] != "" && parts[2] == "kms" && parts[3] != "" && parts[4] == account && strings.HasPrefix(parts[5], "key/") && len(parts[5]) > len("key/")
}
