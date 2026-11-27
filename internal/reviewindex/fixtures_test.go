package reviewindex_test

import (
	"crypto/sha256"
	"fmt"
)

func syntheticID(label string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(label)))[:16]
}
