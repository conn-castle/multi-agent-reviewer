package normalize

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"syscall"
	"unicode/utf8"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// InspectedRaw is the trusted-host inspection of one raw model output file.
type InspectedRaw struct {
	Classification     reviewer.Classification
	Message            string
	SHA256             string
	Body               []byte
	CredentialDetected bool
}

func inspectRawBytes(body []byte) InspectedRaw {
	if len(bytes.TrimSpace(body)) == 0 {
		return InspectedRaw{Classification: reviewer.InvalidOutput, Message: "normalized output is empty"}
	}
	if !utf8.Valid(body) {
		return InspectedRaw{Classification: reviewer.InvalidOutput, Message: "normalized output is not valid UTF-8"}
	}
	if len(body) > OutputLimitBytes {
		return InspectedRaw{Classification: reviewer.InvalidOutput, Message: "normalized output exceeds the size limit"}
	}
	digest := sha256Hex(body)
	if reviewer.ContainsCredential(body) || credentialInModelJSON(body) {
		return InspectedRaw{
			Classification:     reviewer.CredentialDetected,
			Message:            "normalized output contained a credential and was discarded",
			SHA256:             digest,
			CredentialDetected: true,
		}
	}
	return InspectedRaw{Classification: reviewer.Success, SHA256: digest, Body: body}
}

func credentialInModelJSON(raw []byte) bool {
	var value any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if decoder.Decode(&value) != nil {
		return false
	}
	return credentialInJSONValue(value)
}

func credentialInJSONValue(value any) bool {
	switch item := value.(type) {
	case string:
		return reviewer.ContainsCredential([]byte(item))
	case []any:
		for _, child := range item {
			if credentialInJSONValue(child) {
				return true
			}
		}
	case map[string]any:
		for key, child := range item {
			if reviewer.ContainsCredential([]byte(key)) || credentialInJSONValue(child) {
				return true
			}
		}
	}
	return false
}

func sha256Hex(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

func zero(buf []byte) {
	for i := range buf {
		buf[i] = 0
	}
}

// InspectRawFile opens path without following links and validates one bounded
// regular file. Credential-rejected bytes are zeroed and the file is deleted.
// Callers must zero Body after use.
func InspectRawFile(path string) (InspectedRaw, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if os.IsNotExist(err) {
			return InspectedRaw{Classification: reviewer.InvalidOutput, Message: "normalized output is missing"}, classified(reviewer.InvalidOutput, "output", "normalized output is missing")
		}
		return InspectedRaw{Classification: reviewer.InvalidOutput, Message: "normalized output could not be read"}, classified(reviewer.InvalidOutput, "output", "normalized output could not be read")
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		_ = file.Close()
		return InspectedRaw{Classification: reviewer.InvalidOutput, Message: "normalized output is not a regular file"}, classified(reviewer.InvalidOutput, "output", "normalized output is not a regular file")
	}
	if info.Size() > OutputLimitBytes {
		_ = file.Close()
		_ = os.Remove(path)
		return InspectedRaw{Classification: reviewer.InvalidOutput, Message: "normalized output exceeds the size limit"}, classified(reviewer.InvalidOutput, "output", "normalized output exceeds the size limit")
	}
	body := make([]byte, info.Size())
	n, err := io.ReadFull(file, body)
	_ = file.Close()
	if err != nil || int64(n) != info.Size() {
		zero(body)
		_ = os.Remove(path)
		return InspectedRaw{Classification: reviewer.InvalidOutput, Message: "normalized output could not be read"}, classified(reviewer.InvalidOutput, "output", "normalized output could not be read")
	}
	inspected := inspectRawBytes(body)
	if inspected.Classification != reviewer.Success {
		zero(body)
		inspected.Body = nil
		_ = os.Remove(path)
		return inspected, classified(inspected.Classification, "output", inspected.Message)
	}
	return inspected, nil
}
