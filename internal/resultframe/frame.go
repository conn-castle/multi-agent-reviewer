// Package resultframe reads and writes the framing shared by the result
// objects that stages commit: one gzip member holding one JSON object whose
// schema_version comes first. Each result type owns its fields, size limits,
// validation, and error messages.
package resultframe

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
)

// ErrTrailingData means compressed bytes follow the gzip member.
var ErrTrailingData = errors.New("data follows the gzip member")

// Compress returns the gzip member produced by write.
func Compress(level int, write func(*gzip.Writer) error) ([]byte, error) {
	var out bytes.Buffer
	zw, err := gzip.NewWriterLevel(&out, level)
	if err != nil {
		return nil, err
	}
	err = write(zw)
	if err := errors.Join(err, zw.Close()); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// Stream bounds decompressed input even if a JSON token never ends.
// Callers may reset N between fields to limit read-ahead per value.
type Stream struct {
	io.LimitedReader
	io.Closer
}

// OpenStream limits expanded bytes and preserves any io.ByteReader on body.
// Prepare and findings prefixes allow multiple gzip members. Review prefixes
// and all full reads stop at the first member.
func OpenStream(body io.Reader, limit int64, multistream bool) (*Stream, error) {
	gz, err := gzip.NewReader(body)
	if err != nil {
		return nil, err
	}
	gz.Multistream(multistream)
	return &Stream{io.LimitedReader{R: gz, N: limit}, gz}, nil
}

// Reader checks both size limits and the end of a single gzip member.
// Reads stop one byte past either limit so callers can distinguish an
// oversized object from a truncated one.
type Reader struct {
	*Stream
	compressed *io.LimitedReader
	buffered   *bufio.Reader
}

// Open reads the gzip header. The caller closes the Reader, but still owns body.
func Open(body io.Reader, maxCompressed, maxExpanded int64) (*Reader, error) {
	compressed := &io.LimitedReader{R: body, N: maxCompressed + 1}
	buffered := bufio.NewReader(compressed)
	stream, err := OpenStream(buffered, maxExpanded+1, false)
	if err != nil {
		return nil, err
	}
	return &Reader{stream, compressed, buffered}, nil
}

func (r *Reader) CompressedExceeded() bool { return r.compressed.N == 0 }
func (r *Reader) ExpandedExceeded() bool   { return r.N == 0 }

// End checks that body ends with the gzip member. Call it after Read returns
// io.EOF. It returns ErrTrailingData or the error that prevented the check.
func (r *Reader) End() error {
	switch _, err := r.buffered.Peek(1); err {
	case io.EOF:
		return nil
	case nil:
		return ErrTrailingData
	default:
		return err
	}
}

// NewDecoder rejects unknown fields in typed result members.
func NewDecoder(body io.Reader) *json.Decoder {
	d := json.NewDecoder(body)
	d.DisallowUnknownFields()
	return d
}

// Expect consumes tokens in order and reports the first mismatch, retaining
// any read error for callers that distinguish truncation from invalid JSON.
func Expect(d *json.Decoder, tokens ...json.Token) error {
	for _, want := range tokens {
		if got, err := d.Token(); err != nil || got != want {
			return failure.Wrap(fmt.Sprintf("expected %v", want), err)
		}
	}
	return nil
}
