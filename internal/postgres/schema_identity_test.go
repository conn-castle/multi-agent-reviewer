package postgres

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"testing"
)

// Release packaging publishes the SHA-256 of schema.sql as the release schema;
// the update compares it with the identity installed databases record.
func TestSchemaSourceIDIsTheSchemaFileHash(t *testing.T) {
	raw, err := os.ReadFile("schema.sql")
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	if SchemaSourceID() != hex.EncodeToString(sum[:]) {
		t.Fatal("installed schema identity differs from the packaged release schema")
	}
}
