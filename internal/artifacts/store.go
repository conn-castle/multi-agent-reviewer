package artifacts

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
)

const (
	bucketMin = 3
	bucketMax = 63
)

var bucketPattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9.-]{1,61}[a-z0-9])$`)

// MaxManifestBytes is the maximum accepted run or attempt manifest object.
const MaxManifestBytes = 1 << 20

// ErrAlreadyExists is a failed conditional create, never an overwrite.
var ErrAlreadyExists = errors.New("object already exists")

// ErrConditionalConflict means S3 could not settle a concurrent conditional write.
var ErrConditionalConflict = errors.New("conditional write conflicted")

// ErrIntegrity means stored bytes do not match their expected size and SHA-256:
// the object is corrupt, tampered with, or different from the intended write.
var ErrIntegrity = errors.New("artifact integrity check failed")

// ErrSizeLimit means a stored object exceeds the caller's download bound.
var ErrSizeLimit = errors.New("artifact download size limit exceeded")

// Store is the immutable byte/file artifact boundary. The interfaces below
// extend it with optional capabilities. S3 implements all of them; callers
// assert these named interfaces and define what a store without one does.
type Store interface {
	HeadBucket(ctx context.Context, bucket string) error
	PutImmutable(ctx context.Context, bucket, key string, body io.Reader, size int64, sha256hex, contentType string) error
	GetVerified(ctx context.Context, bucket, key string, dest io.Writer, size int64, sha256hex string) error
	GetExact(ctx context.Context, bucket, key string, dest io.Writer, maxBytes int64) (size int64, sha256hex string, err error)
}

// ObjectOpener is the optional streaming read boundary. The caller closes the
// returned body. maxBytes limits the advertised length, and readers also bound
// how many bytes they consume.
type ObjectOpener interface {
	OpenObject(ctx context.Context, bucket, key string, maxBytes int64) (io.ReadCloser, error)
}

// ExactReader is the optional streaming form of GetExact. See ReadExact.
type ExactReader interface {
	ReadExact(ctx context.Context, bucket, key string, maxBytes int64, consume func(io.Reader)) (size int64, sha256hex string, err error)
}

// PrefixReader is the optional read that stops when read returns, without
// downloading the rest of the object. The size and digest are the ones S3
// recorded, not verified against the bytes. read may be called again on retry
// and must replace any state from the previous call.
type PrefixReader interface {
	ReadObjectPrefix(ctx context.Context, bucket, key string, maxBytes int64, read func(io.Reader) error) (size int64, sha256hex string, err error)
}

// ExistenceProber is the optional exact-key listing probe. It tells an absent
// object from a denied read. See ProbeExists.
type ExistenceProber interface {
	ExactObjectExists(ctx context.Context, bucket, key string) (bool, error)
}

// RetryingPutter is the optional immutable write that retries within ctx. The
// caller must reconcile ErrAlreadyExists, since an earlier attempt may have
// created the object.
type RetryingPutter interface {
	PutImmutableWithRetry(ctx context.Context, bucket, key string, body io.ReadSeeker, size int64, sha256hex, contentType string) error
}

// MutableObjectPutter is the optional overwriting write. It exists only for
// runs/*/license-status.json; every other object is immutable, and S3 rejects
// any other key.
type MutableObjectPutter interface {
	PutObject(ctx context.Context, bucket, key string, body []byte, contentType string) error
}

var _ interface {
	Store
	ObjectOpener
	ExactReader
	PrefixReader
	ExistenceProber
	RetryingPutter
	MutableObjectPutter
} = (*S3)(nil)

// ReadExact lets the consumer inspect a prefix of a bounded object while
// returning the size and digest of the entire object. The consumer may be
// called again on retry and must replace any state from the previous call.
func ReadExact(ctx context.Context, store Store, bucket, key string, maxBytes int64, consume func(io.Reader)) (int64, string, error) {
	if stream, ok := store.(ExactReader); ok {
		return stream.ReadExact(ctx, bucket, key, maxBytes, consume)
	}
	var buf bytes.Buffer
	size, sum, err := store.GetExact(ctx, bucket, key, &buf, maxBytes)
	if err == nil {
		consume(&buf)
	}
	return size, sum, err
}

// ValidBucket reports whether name is a usable S3 bucket identifier.
func ValidBucket(name string) bool {
	n := len(name)
	if n < bucketMin || n > bucketMax || !bucketPattern.MatchString(name) || strings.Contains(name, "..") {
		return false
	}
	return net.ParseIP(name) == nil
}

func validObjectKey(key string) error {
	if key == "" || len(key) > maxKeyLength || key[0] == '/' || !utf8.ValidString(key) {
		return failure.New("object key is invalid")
	}
	for _, r := range key {
		if unicode.Is(unicode.Cc, r) {
			return failure.New("object key is invalid")
		}
	}
	for _, segment := range strings.Split(key, "/") {
		if segment == "" || segment == "." || segment == ".." {
			return failure.New("object key is invalid")
		}
	}
	return nil
}

func validSHA256Hex(value string) bool {
	if len(value) != 64 {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if c >= '0' && c <= '9' || c >= 'a' && c <= 'f' {
			continue
		}
		return false
	}
	return true
}
