// Package resultframe reads and writes the framing shared by the result
// objects that stages commit: one gzip member holding one JSON object whose
// schema_version comes first. Each result type owns its fields, size limits,
// validation, and error messages.
package resultframe

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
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

// Reader streams the JSON of a single gzip member. Reads end one byte past
// either limit, so callers must check the Exceeded methods before accepting
// the contents or treating an early end as truncation.
type Reader struct {
	compressed, expanded io.LimitedReader
	buffered             *bufio.Reader
	gzip                 *gzip.Reader
}

// Open reads the gzip header. The caller closes the Reader, but still owns body.
func Open(body io.Reader, maxCompressed, maxExpanded int64) (*Reader, error) {
	r := &Reader{compressed: io.LimitedReader{R: body, N: maxCompressed + 1}}
	r.buffered = bufio.NewReader(&r.compressed)
	var err error
	if r.gzip, err = gzip.NewReader(r.buffered); err != nil {
		return nil, err
	}
	r.gzip.Multistream(false)
	r.expanded = io.LimitedReader{R: r.gzip, N: maxExpanded + 1}
	return r, nil
}

func (r *Reader) Read(p []byte) (int, error) { return r.expanded.Read(p) }

func (r *Reader) Close() error { return r.gzip.Close() }

// CompressedExceeded reports whether body holds more than maxCompressed bytes,
// as far as it has been read.
func (r *Reader) CompressedExceeded() bool { return r.compressed.N == 0 }

// ExpandedExceeded reports whether the JSON holds more than maxExpanded bytes,
// as far as it has been read.
func (r *Reader) ExpandedExceeded() bool { return r.expanded.N == 0 }

// End checks that body ends with the gzip member. Call it after Read returns
// io.EOF. It returns ErrTrailingData or the error that prevented the check.
func (r *Reader) End() error {
	switch _, err := r.buffered.Peek(1); err {
	case nil:
		return ErrTrailingData
	case io.EOF:
		return nil
	default:
		return err
	}
}
