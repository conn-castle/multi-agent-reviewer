package findings

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

var errTrailingJSON = errors.New("input must contain exactly one JSON value")

func decodeExactlyOneJSON(raw []byte, dest any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(dest); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return errTrailingJSON
	}
	return nil
}

func strictFindingJSON(raw []byte, dest any) error {
	if err := decodeExactlyOneJSON(raw, dest); err != nil {
		if err == errTrailingJSON {
			return classified(reviewer.InvalidOutput, "output", "trailing finding contract data")
		}
		return classified(reviewer.InvalidOutput, "output", "finding contract is invalid")
	}
	return nil
}

type duplicateField string

func (key duplicateField) Error() string {
	return fmt.Sprintf("invalid or duplicate field %q", string(key))
}

// walkObject follows the opening brace. Each visitor consumes one value,
// allowing nested objects to be checked on the same decoder.
func walkObject(d *json.Decoder, visit func(string) error) (map[string]bool, error) {
	seen := map[string]bool{}
	for d.More() {
		token, err := d.Token()
		if err != nil {
			return nil, err
		}
		key, ok := token.(string)
		if !ok {
			return nil, fmt.Errorf("invalid object key")
		}
		if seen[key] {
			return nil, duplicateField(key)
		}
		seen[key] = true
		if err := visit(key); err != nil {
			return nil, err
		}
	}
	// The decoder checks the closing delimiter against the opening brace.
	_, err := d.Token()
	return seen, err
}

func toolObject(raw []byte, label string, visit func(string, json.RawMessage) error) (map[string]bool, error) {
	d := json.NewDecoder(bytes.NewReader(raw))
	if token, err := d.Token(); err != nil || token != json.Delim('{') {
		if label == "stdin" {
			return nil, fmt.Errorf("stdin must be one JSON object; run reviewer findings --help for examples")
		}
		return nil, fmt.Errorf("%s must be an object", label)
	}
	seen, err := walkObject(d, func(key string) error {
		var value json.RawMessage
		if err := d.Decode(&value); err != nil {
			if label == "code source" {
				return fmt.Errorf("code source field %q is invalid: %w", key, err)
			}
			return fmt.Errorf("field %q is not valid JSON", key)
		}
		if string(value) == "null" {
			if label == "code source" {
				return fmt.Errorf("code source field %q must not be null", key)
			}
			return fmt.Errorf("field %q must not be null; omit optional fields instead", key)
		}
		return visit(key, value)
	})
	if key, ok := err.(duplicateField); ok {
		if label == "code source" {
			return nil, fmt.Errorf("code source field %q appears more than once", string(key))
		}
		return nil, fmt.Errorf("field %q appears more than once", string(key))
	}
	if _, syntax := err.(*json.SyntaxError); syntax || err == io.EOF {
		if label == "stdin" {
			return nil, fmt.Errorf("stdin must be one JSON object")
		}
		return nil, fmt.Errorf("code source object is incomplete")
	}
	if err != nil {
		return nil, err
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, fmt.Errorf("%s must contain exactly one JSON object; remove trailing data", label)
	}
	return seen, nil
}
