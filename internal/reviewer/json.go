package reviewer

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
)

func decodeExactlyOneJSON(provider, phase string, data []byte, dest any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	if err := decoder.Decode(dest); err != nil {
		return classified(provider, phase, InvalidOutput, "review envelope is not JSON")
	}
	var extra json.RawMessage
	err := decoder.Decode(&extra)
	switch {
	case errors.Is(err, io.EOF):
		return nil
	case err == nil:
		return classified(provider, phase, InvalidOutput, "review envelope is not exactly one JSON document")
	default:
		return classified(provider, phase, InvalidOutput, "review envelope is not exactly one JSON document")
	}
}
