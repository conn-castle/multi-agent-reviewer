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
	field := label + " field"
	expected := label + " must be an object"
	incomplete := label + " object is incomplete"
	nullHint := ""
	stdin := label == "stdin"
	if stdin {
		field = "field"
		incomplete = "stdin must be one JSON object"
		expected = incomplete + "; run reviewer findings --help for examples"
		nullHint = "; omit optional fields instead"
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	if token, err := d.Token(); err != nil || token != json.Delim('{') {
		return nil, errors.New(expected)
	}
	seen, err := walkObject(d, func(key string) error {
		var value json.RawMessage
		if err := d.Decode(&value); err != nil {
			if stdin {
				return fmt.Errorf("field %q is not valid JSON", key)
			}
			return fmt.Errorf("%s %q is invalid: %w", field, key, err)
		}
		if string(value) == "null" {
			return fmt.Errorf("%s %q must not be null%s", field, key, nullHint)
		}
		return visit(key, value)
	})
	if key, ok := err.(duplicateField); ok {
		return nil, fmt.Errorf("%s %q appears more than once", field, string(key))
	}
	if _, syntax := err.(*json.SyntaxError); syntax || err == io.EOF || err == io.ErrUnexpectedEOF {
		return nil, errors.New(incomplete)
	}
	if err != nil {
		return nil, err
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, fmt.Errorf("%s must contain exactly one JSON object; remove trailing data", label)
	}
	return seen, nil
}
