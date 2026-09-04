package reviewer

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"strings"
	"syscall"
	"unicode/utf8"
)

const (
	// OutputLimitBytes is the maximum accepted native review body.
	OutputLimitBytes = 1 << 20
	// TransportLimitBytes bounds captured native stdout/stderr used only for
	// extraction. Captured bytes are never placed in errors or manifests.
	TransportLimitBytes = 32 << 20
)

// OutputMeta is secret-safe digest metadata for a retained native body.
type OutputMeta struct {
	Size   int64
	SHA256 string
}

func writeAcceptedOutput(provider, path string, body []byte) (OutputMeta, error) {
	if len(bytesTrimSpace(body)) == 0 {
		return OutputMeta{}, classified(provider, "output", InvalidOutput, "native output is empty")
	}
	if !utf8.Valid(body) {
		return OutputMeta{}, classified(provider, "output", InvalidOutput, "native output is not valid UTF-8")
	}
	if len(body) > OutputLimitBytes {
		return OutputMeta{}, classified(provider, "output", InvalidOutput, "native output exceeds the size limit")
	}
	if class, message, terminal := classifyProviderBody(provider, body); terminal {
		zero(body)
		return OutputMeta{}, classified(provider, "output", class, message)
	}
	if containsCredential(body) {
		zero(body)
		return OutputMeta{}, classified(provider, "output", CredentialDetected, "native output contained a credential and was discarded")
	}

	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if os.IsExist(err) {
			return OutputMeta{}, classified(provider, "output", InvalidOutput, "output path already exists")
		}
		return OutputMeta{}, classified(provider, "output", LaunchFailed, "native output could not be created")
	}
	success := false
	defer func() {
		_ = file.Close()
		if !success {
			_ = os.Remove(path)
		}
	}()
	if _, err := file.Write(body); err != nil {
		return OutputMeta{}, classified(provider, "output", LaunchFailed, "native output could not be written")
	}
	if err := file.Close(); err != nil {
		return OutputMeta{}, classified(provider, "output", LaunchFailed, "native output could not be closed")
	}
	success = true
	sum := sha256.Sum256(body)
	return OutputMeta{Size: int64(len(body)), SHA256: hex.EncodeToString(sum[:])}, nil
}

func classifyProviderBody(provider string, body []byte) (Classification, string, bool) {
	if isAuthenticationBody(body) {
		return AuthenticationRequired, "subscription authentication is required", true
	}
	if provider == Claude && isClaudeUsageLimitBody(body) {
		return InvalidOutput, "native output is a subscription usage-limit notice", true
	}
	return "", "", false
}

// isClaudeUsageLimitBody recognizes Claude returning a short usage-limit
// notice inside a nominally successful result envelope. A real review may
// discuss provider limits, so only known response prefixes are classified.
func isClaudeUsageLimitBody(body []byte) bool {
	trimmed := strings.ToLower(strings.TrimSpace(string(body)))
	if trimmed == "" || len(trimmed) > 512 {
		return false
	}
	for _, prefix := range []string{
		"hit your session limit",
		"you've hit your session limit",
	} {
		if strings.HasPrefix(trimmed, prefix) {
			return true
		}
	}
	return false
}

// isAuthenticationBody recognizes a native harness returning a short auth
// failure as its nominal final response. It deliberately does not scan long
// reviews, where discussing authentication defects is valid review content.
func isAuthenticationBody(body []byte) bool {
	trimmed := strings.ToLower(strings.TrimSpace(string(body)))
	if trimmed == "" || len(trimmed) > 512 {
		return false
	}
	for _, marker := range []string{
		"failed to authenticate",
		"oauth session expired",
		"authentication required",
		"not authenticated",
		"not logged in",
		"please log in",
		"please login",
		"please sign in",
	} {
		if strings.Contains(trimmed, marker) {
			return true
		}
	}
	return false
}

func promoteAcceptedOutput(provider, src, dest string) (OutputMeta, error) {
	file, err := os.OpenFile(src, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if os.IsNotExist(err) {
			return OutputMeta{}, classified(provider, "output", InvalidOutput, "native output is missing")
		}
		return OutputMeta{}, classified(provider, "output", InvalidOutput, "native output could not be read")
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		_ = file.Close()
		return OutputMeta{}, classified(provider, "output", InvalidOutput, "native output is not a regular file")
	}
	if info.Size() > OutputLimitBytes {
		_ = file.Close()
		_ = os.Remove(src)
		return OutputMeta{}, classified(provider, "output", InvalidOutput, "native output exceeds the size limit")
	}
	body := make([]byte, info.Size())
	n, err := io.ReadFull(file, body)
	_ = file.Close()
	_ = os.Remove(src)
	if err != nil || int64(n) != info.Size() {
		zero(body)
		return OutputMeta{}, classified(provider, "output", InvalidOutput, "native output could not be read")
	}
	meta, err := writeAcceptedOutput(provider, dest, body)
	zero(body)
	return meta, err
}

func bytesTrimSpace(body []byte) []byte {
	return bytes.TrimSpace(body)
}
