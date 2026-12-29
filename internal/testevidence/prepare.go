// Package testevidence builds synthetic stored review records for tests.
package testevidence

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"testing"
)

func Gzip(t testing.TB, value any) []byte {
	t.Helper()
	var buffer bytes.Buffer
	writer := gzip.NewWriter(&buffer)
	if err := json.NewEncoder(writer).Encode(value); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

// Preparation embeds the exact logical manifest and diff under the on-wire names.
func Preparation(t testing.TB, manifest, diff []byte) []byte {
	t.Helper()
	if diff == nil {
		diff = []byte{}
	}
	return Gzip(t, struct {
		Schema       string          `json:"schema_version"`
		Manifest     []byte          `json:"run_manifest"`
		Measurements json.RawMessage `json:"measurements"`
		Diff         []byte          `json:"diff"`
	}{"prepare-result.v1", manifest, json.RawMessage(`{"events":[]}`), diff})
}

// ManifestPrefix supplies a manifest for a test exercising a prefix reader.
func ManifestPrefix(t testing.TB, schema string, manifest any) []byte {
	t.Helper()
	return Gzip(t, struct {
		Schema   string `json:"schema_version"`
		Manifest any    `json:"manifest"`
	}{schema, manifest})
}

// ReadGzip reads a fixture for inspection or mutation, including call logs
// that the streaming result readers discard after verification.
func ReadGzip[T any](body []byte) (T, error) {
	var value T
	z, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		return value, err
	}
	defer z.Close()
	raw, err := io.ReadAll(z)
	if err != nil {
		return value, err
	}
	err = json.Unmarshal(raw, &value)
	return value, err
}

// IndentedJSON matches the stored review and call log format, including the final newline.
func IndentedJSON(t testing.TB, value any) []byte {
	t.Helper()
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetIndent("", "  ")
	if err := enc.Encode(value); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}
