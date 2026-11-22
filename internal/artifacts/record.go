package artifacts

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"unicode/utf8"
)

// DecodeRecord reads one strict JSON record. Record keys are lowercase and
// missing facts are represented by omission, so nulls and aliases are invalid.
func DecodeRecord(body []byte, dest any) error {
	invalid := errors.New("invalid JSON record")
	if !utf8.Valid(body) {
		return invalid
	}
	d := json.NewDecoder(bytes.NewReader(body))
	d.UseNumber()
	if err := recordValue(d, 0); err != nil {
		return invalid
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return invalid
	}
	d = json.NewDecoder(bytes.NewReader(body))
	d.DisallowUnknownFields()
	if err := d.Decode(dest); err != nil {
		return invalid
	}
	return nil
}

func recordValue(d *json.Decoder, depth int) error {
	invalid := errors.New("invalid JSON value")
	if depth > 8 {
		return invalid
	}
	token, err := d.Token()
	if err != nil || token == nil {
		return invalid
	}
	switch token {
	case json.Delim('{'):
		seen := map[string]bool{}
		for d.More() {
			key, err := d.Token()
			name, ok := key.(string)
			if err != nil || !ok || name != strings.ToLower(name) || seen[name] {
				return invalid
			}
			seen[name] = true
			if err := recordValue(d, depth+1); err != nil {
				return err
			}
		}
	case json.Delim('['):
		for d.More() {
			if err := recordValue(d, depth+1); err != nil {
				return err
			}
		}
	default:
		return nil
	}
	_, err = d.Token()
	return err
}
