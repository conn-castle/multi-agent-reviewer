package normalize

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"regexp"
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

// Inspect quoted strings independently of the surrounding document: invalid or
// concatenated JSON is still retained model output. The standard JSON decoder
// handles string escapes; this does not accept or repair the model's schema.
var modelJSONString = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)

func credentialInModelJSON(raw []byte) bool {
	return credentialInModelJSONDepth(raw, 0)
}

// modelJSONMaxDepth bounds nested quoted-JSON inspection. Each decoded string
// is strictly shorter so inspection ends, but depth still grows with escaped
// quote nesting and each level holds its own match allocations: unbounded
// nesting can exhaust the stack or memory screening a bounded input.
// Past the bound the input is unverifiable, so it fails closed.
const modelJSONMaxDepth = 32

func credentialInModelJSONDepth(raw []byte, depth int) bool {
	if depth > modelJSONMaxDepth {
		return true
	}
	for _, quoted := range modelJSONString.FindAll(raw, -1) {
		var value string
		// A model input can quote a native review that itself quotes JSON.
		if json.Unmarshal(quoted, &value) == nil && (reviewer.ContainsCredential([]byte(value)) || credentialInModelJSONDepth([]byte(value), depth+1)) {
			return true
		}
	}
	return false
}

// screenModelInput identifies the actual withheld input bytes. No model
// output exists for this rejection; the hash belongs to the source/input.
func screenModelInput(body []byte, op Operation, label string) error {
	if reviewer.ContainsCredential(body) || credentialInModelJSON(body) {
		return &reviewer.Error{Provider: "normalizer", Classification: reviewer.CredentialDetected,
			Phase: string(op), Message: label + " withheld for credential safety",
			DiscardedSHA256: sha256Hex(body)}
	}
	return nil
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
