package resultframe

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// fieldReadAhead covers a member's name and delimiters.
const fieldReadAhead = 128

// Decoder reads JSON members in their declared order through a window that
// bounds the bytes available to json.Decoder, even if a token never ends.
type Decoder struct {
	*json.Decoder
	window io.LimitedReader
}

func NewDecoder(body io.Reader, window int64) *Decoder {
	d := &Decoder{window: io.LimitedReader{R: body, N: window}}
	d.Decoder = json.NewDecoder(&d.window)
	d.DisallowUnknownFields()
	return d
}

// OpenPrefix decodes the leading members of a result without checking the
// rest of it. The caller bounds body. Gzip reads ahead in body unless it
// implements io.ByteReader.
func OpenPrefix(body io.Reader, window int64) (*Decoder, error) {
	zr, err := gzip.NewReader(body)
	if err != nil {
		return nil, err
	}
	return NewDecoder(zr, window), nil
}

// Exhausted reports whether the decoder has read its entire window.
func (d *Decoder) Exhausted() bool { return d.window.N == 0 }

// TokenError reports the first token that Expect could not match. Err is nil
// if the decoder read a different token.
type TokenError struct {
	Want json.Token
	Err  error
}

func (e *TokenError) Error() string { return fmt.Sprintf("expected %v", e.Want) }
func (e *TokenError) Unwrap() error { return e.Err }

// Expect consumes exactly the given tokens.
func (d *Decoder) Expect(tokens ...json.Token) error {
	for _, want := range tokens {
		if got, err := d.Token(); err != nil || got != want {
			return &TokenError{Want: want, Err: err}
		}
	}
	return nil
}

// Field is a member whose encoded JSON value is limited to Limit bytes.
type Field struct {
	Name  string
	Dest  any
	Limit int64
}

// FieldSizeError reports a member that exceeds its limit.
type FieldSizeError struct {
	Name  string
	Limit int64
}

func (e *FieldSizeError) Error() string {
	return fmt.Sprintf("result member %q exceeds %d bytes", e.Name, e.Limit)
}

// CheckSize returns a FieldSizeError if an encoded value is too large.
func (f Field) CheckSize(size int64) error {
	if size > f.Limit {
		return &FieldSizeError{Name: f.Name, Limit: f.Limit}
	}
	return nil
}

// PrefixWindow is the most JSON that DecodeFields reads for fields.
func PrefixWindow(fields []Field) int64 {
	limit := int64(fieldReadAhead)
	for _, f := range fields {
		limit += f.Limit + fieldReadAhead
	}
	return limit
}

// DecodeFields reads the header and then fields in order. It rejects unknown
// and duplicate keys inside structured values. On success the window admits
// only the next member's name.
func (d *Decoder) DecodeFields(schema string, fields []Field) error {
	d.window.N = fieldReadAhead
	if err := d.Expect(json.Delim('{'), "schema_version", schema); err != nil {
		return fmt.Errorf("%s header is invalid", schema)
	}
	for _, f := range fields {
		d.window.N = f.Limit + fieldReadAhead
		if err := d.Expect(f.Name); err != nil {
			return fmt.Errorf("expected result field %q", f.Name)
		}
		start := d.InputOffset()
		dest := f.Dest
		if _, binary := dest.(*[]byte); !binary {
			dest = &uniqueKeys{dest}
		}
		if err := d.Decode(dest); err != nil {
			if d.Exhausted() && (errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF)) {
				return &FieldSizeError{Name: f.Name, Limit: f.Limit}
			}
			return fmt.Errorf("invalid result field %q: %w", f.Name, err)
		}
		// Check the consumed size separately from read-ahead, discounting the colon.
		if err := f.CheckSize(d.InputOffset() - start - 1); err != nil {
			return err
		}
	}
	d.window.N = fieldReadAhead
	return nil
}

// uniqueKeys inspects the decoder's buffered value before typed decoding,
// without retaining another copy of a potentially large capture.
type uniqueKeys struct{ dest any }

func (m uniqueKeys) UnmarshalJSON(raw []byte) error {
	keys := json.NewDecoder(bytes.NewReader(raw))
	keys.UseNumber()
	if err := checkKeys(keys); err != nil {
		return err
	}
	value := json.NewDecoder(bytes.NewReader(raw))
	value.DisallowUnknownFields()
	return value.Decode(m.dest)
}

// checkKeys checks decoded names per object, including objects inside arrays.
// The typed decoder alone accepts repeated keys and can overwrite earlier values.
func checkKeys(d *json.Decoder) error {
	token, err := d.Token()
	if err != nil {
		return err
	}
	if token != json.Delim('{') && token != json.Delim('[') {
		return nil
	}
	seen := make(map[string]bool)
	for d.More() {
		if token == json.Delim('{') {
			key, err := d.Token()
			if err != nil {
				return err
			}
			name := key.(string)
			if seen[name] {
				return fmt.Errorf("duplicate JSON key %q", name)
			}
			seen[name] = true
		}
		if err := checkKeys(d); err != nil {
			return err
		}
	}
	_, err = d.Token()
	return err
}
