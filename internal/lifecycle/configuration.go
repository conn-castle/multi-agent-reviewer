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

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	stypes "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
)

type RecoveryObjects interface {
	PutObject(context.Context, *s3.PutObjectInput, ...func(*s3.Options)) (*s3.PutObjectOutput, error)
	GetObject(context.Context, *s3.GetObjectInput, ...func(*s3.Options)) (*s3.GetObjectOutput, error)
}
type Cache struct {
	API                     RecoveryObjects
	Bucket, Account, KeyARN string
}

func (c Cache) Write(ctx context.Context, key string, value any) (string, error) {
	body, e := json.Marshal(value)
	if e != nil {
		return "", e
	}
	sum := sha256.Sum256(body)
	hash := hex.EncodeToString(sum[:])
	if c.KeyARN == "" || c.Account == "" || c.Bucket == "" {
		return "", errors.New("independent encrypted lifecycle cache is not configured")
	}
	_, e = c.API.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(c.Bucket), ExpectedBucketOwner: aws.String(c.Account), Key: aws.String(key), Body: bytes.NewReader(body), ServerSideEncryption: stypes.ServerSideEncryptionAwsKms, SSEKMSKeyId: aws.String(c.KeyARN), IfNoneMatch: aws.String("*"), Metadata: map[string]string{"sha256": hash}, ContentType: aws.String("application/json")})
	if e != nil {
		// An ambiguous response is accepted only when the exact immutable bytes
		// were retained. Never overwrite independently recovered credentials.
		got, read := c.Read(ctx, key, int64(len(body)))
		if read != nil {
			return "", fmt.Errorf("encrypted recovery write could not be confirmed: %w", errors.Join(e, read))
		}
		if !bytes.Equal(got, body) {
			return "", errors.New("recovery object already exists with different content")
		}
	}
	return key, nil
}
func (c Cache) Read(ctx context.Context, key string, limit int64) ([]byte, error) {
	body, _, e := c.readVersion(ctx, key, limit)
	return body, e
}

func (c Cache) readVersion(ctx context.Context, key string, limit int64) ([]byte, string, error) {
	out, e := c.API.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(c.Bucket), ExpectedBucketOwner: aws.String(c.Account), Key: aws.String(key)})
	if e != nil {
		return nil, "", e
	}
	if out == nil || out.Body == nil {
		return nil, "", errors.New("recovery cache returned no object")
	}
	defer out.Body.Close()
	body, e := io.ReadAll(io.LimitReader(out.Body, limit+1))
	if e != nil {
		return nil, "", fmt.Errorf("recovery cache read failed: %w", e)
	}
	if int64(len(body)) > limit {
		return nil, "", errors.New("recovery cache read exceeded its bound")
	}
	sum := sha256.Sum256(body)
	if out.ServerSideEncryption != stypes.ServerSideEncryptionAwsKms || aws.ToString(out.SSEKMSKeyId) != c.KeyARN || out.Metadata["sha256"] != hex.EncodeToString(sum[:]) {
		return nil, "", errors.New("recovery cache encryption/content proof is invalid")
	}
	return body, aws.ToString(out.VersionId), nil
}

type ConfigurationAPI interface {
	GetParameterHistory(context.Context, *ssm.GetParameterHistoryInput, ...func(*ssm.Options)) (*ssm.GetParameterHistoryOutput, error)
}
type SecretsAPI interface {
	ListSecretVersionIds(context.Context, *secretsmanager.ListSecretVersionIdsInput, ...func(*secretsmanager.Options)) (*secretsmanager.ListSecretVersionIdsOutput, error)
	GetSecretValue(context.Context, *secretsmanager.GetSecretValueInput, ...func(*secretsmanager.Options)) (*secretsmanager.GetSecretValueOutput, error)
}

// CopyConfiguration runs only in the narrow backup task role. Values are kept
// transiently in memory and written directly to encrypted customer S3; no value
// appears in a return payload, workflow input, browser status or log.
func CopyConfiguration(ctx context.Context, parameters ConfigurationAPI, secrets SecretsAPI, cache Cache, operation string, names, arns []string, keys ...string) (string, error) {
	if len(names) == 0 || len(arns) == 0 || !hashPattern.MatchString(operation) {
		return "", errors.New("required configuration inventory is incomplete")
	}
	copies := map[string]any{}
	for _, name := range names {
		var versions []any
		in := &ssm.GetParameterHistoryInput{Name: aws.String(name), WithDecryption: aws.Bool(true)}
		for {
			out, e := parameters.GetParameterHistory(ctx, in)
			if e != nil {
				return "", errors.New("required parameter history could not be copied")
			}
			if out == nil || len(out.Parameters) == 0 {
				return "", errors.New("required parameter has no retained versions")
			}
			for _, v := range out.Parameters {
				versions = append(versions, v)
			}
			if aws.ToString(out.NextToken) == "" {
				break
			}
			in.NextToken = out.NextToken
		}
		copies[name] = versions
	}
	for _, arn := range arns {
		var versions []any
		in := &secretsmanager.ListSecretVersionIdsInput{SecretId: aws.String(arn), IncludeDeprecated: aws.Bool(true)}
		for {
			out, e := secrets.ListSecretVersionIds(ctx, in)
			if e != nil {
				return "", errors.New("required secret version inventory could not be copied")
			}
			if out == nil {
				return "", errors.New("required secret inventory is empty")
			}
			for _, v := range out.Versions {
				value, e := secrets.GetSecretValue(ctx, &secretsmanager.GetSecretValueInput{SecretId: aws.String(arn), VersionId: v.VersionId})
				if e != nil || value == nil {
					return "", errors.New("required secret version could not be copied")
				}
				versions = append(versions, map[string]any{"metadata": v, "value": value})
			}
			if aws.ToString(out.NextToken) == "" {
				break
			}
			in.NextToken = out.NextToken
		}
		if len(versions) == 0 {
			return "", errors.New("required secret has no recoverable versions")
		}
		copies[arn] = versions
	}
	key := "operations/" + operation + "/configuration.json"
	if len(keys) == 1 {
		key = keys[0]
	}
	return cache.Write(ctx, key, copies)
}
