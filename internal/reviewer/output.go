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

// InspectedOutput is the trusted-host revalidation of one native body.
type InspectedOutput struct {
	Classification     Classification
	Message            string
	Meta               OutputMeta
	Body               []byte
	CredentialDetected bool
}

func inspectBytes(provider string, body []byte) InspectedOutput {
	if len(bytesTrimSpace(body)) == 0 {
		return InspectedOutput{Classification: InvalidOutput, Message: "native output is empty"}
	}
	if !utf8.Valid(body) {
		return InspectedOutput{Classification: InvalidOutput, Message: "native output is not valid UTF-8"}
	}
	if len(body) > OutputLimitBytes {
		return InspectedOutput{Classification: InvalidOutput, Message: "native output exceeds the size limit"}
	}
	if class, message, terminal := classifyProviderBody(provider, body); terminal {
		return InspectedOutput{Classification: class, Message: message}
	}
	digest := OutputMeta{Size: int64(len(body)), SHA256: sha256Hex(body)}
	if containsCredential(body) {
		return InspectedOutput{
			Classification:     CredentialDetected,
			Message:            "native output contained a credential and was discarded",
			Meta:               OutputMeta{SHA256: digest.SHA256},
			CredentialDetected: true,
		}
	}
	return InspectedOutput{Classification: Success, Meta: digest, Body: body}
}

func sha256Hex(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// InspectNativeFile opens path without following links and validates one
// bounded regular file. Callers must zero Body after use.
func InspectNativeFile(provider, path string) (InspectedOutput, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if os.IsNotExist(err) {
			return InspectedOutput{Classification: InvalidOutput, Message: "native output is missing"}, classified(provider, "output", InvalidOutput, "native output is missing")
		}
		return InspectedOutput{Classification: InvalidOutput, Message: "native output could not be read"}, classified(provider, "output", InvalidOutput, "native output could not be read")
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		_ = file.Close()
		return InspectedOutput{Classification: InvalidOutput, Message: "native output is not a regular file"}, classified(provider, "output", InvalidOutput, "native output is not a regular file")
	}
	if info.Size() > OutputLimitBytes {
		_ = file.Close()
		_ = os.Remove(path)
		return InspectedOutput{Classification: InvalidOutput, Message: "native output exceeds the size limit"}, classified(provider, "output", InvalidOutput, "native output exceeds the size limit")
	}
	body := make([]byte, info.Size())
	n, err := io.ReadFull(file, body)
	_ = file.Close()
	if err != nil || int64(n) != info.Size() {
		zero(body)
		_ = os.Remove(path)
		return InspectedOutput{Classification: InvalidOutput, Message: "native output could not be read"}, classified(provider, "output", InvalidOutput, "native output could not be read")
	}
	inspected := inspectBytes(provider, body)
	if inspected.Classification != Success {
		zero(body)
		inspected.Body = nil
		_ = os.Remove(path)
		return inspected, classified(provider, "output", inspected.Classification, inspected.Message)
	}
	return inspected, nil
}

func writeAcceptedOutput(provider, path string, body []byte) (OutputMeta, error) {
	inspected := inspectBytes(provider, body)
	if inspected.Classification != Success {
		if inspected.CredentialDetected {
			zero(body)
		}
		return OutputMeta{}, classified(provider, "output", inspected.Classification, inspected.Message)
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
	return inspected.Meta, nil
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
