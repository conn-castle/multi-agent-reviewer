package artifacts

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"syscall"

	"github.com/conn-castle/multi-agent-reviewer/internal/identifier"
)

// OpenRegular opens path without following links and requires a regular file.
func OpenRegular(path string) (*os.File, os.FileInfo, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, nil, err
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		_ = file.Close()
		return nil, nil, fmt.Errorf("path is not a regular file")
	}
	return file, info, nil
}

// ValidSHA256 reports whether value is a lowercase SHA-256 hex digest.
func ValidSHA256(value string) bool {
	return identifier.ValidLowerHex(value, 64)
}

// HashRegularFile streams SHA-256 from one opened regular file. The copied
// size must match the size observed at open.
func HashRegularFile(path string) (int64, string, error) {
	file, info, err := OpenRegular(path)
	if err != nil {
		return 0, "", err
	}
	defer file.Close()
	hasher := sha256.New()
	n, err := io.Copy(hasher, file)
	if err != nil {
		return 0, "", err
	}
	if n != info.Size() {
		return 0, "", fmt.Errorf("file changed while hashing")
	}
	return info.Size(), hex.EncodeToString(hasher.Sum(nil)), nil
}
