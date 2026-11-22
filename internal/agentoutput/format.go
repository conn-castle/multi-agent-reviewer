// Package agentoutput reads screened output parts independently of stage records.
package agentoutput

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strconv"
	"strings"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
)

const (
	Folder         = "evidence/agent-output/"
	TerminalSchema = "agent-output.v1"
	MaxPlainBytes  = 4 << 20
	MaxObjectBytes = MaxPlainBytes + (64 << 10)
	MaxKeptBytes   = 128 << 20
	maxCounter     = 1<<53 - 1
)

// Record carries the original screened bytes and their stream identity.
// Call and invocation numbers retain their existing one-based meanings.
type Record struct {
	Stream     string        `json:"stream"`
	Data       screenedBytes `json:"data"`
	Call       int           `json:"call,omitempty"`
	Invocation int           `json:"invocation,omitempty"`
	Redacted   bool          `json:"redacted,omitempty"`
}

type screenedBytes []byte

func (b *screenedBytes) UnmarshalJSON(raw []byte) error {
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return errors.New("invalid screened bytes")
	}
	decoded, err := base64.StdEncoding.Strict().DecodeString(value)
	if err != nil || base64.StdEncoding.EncodeToString(decoded) != value {
		return errors.New("invalid screened bytes")
	}
	*b = decoded
	return nil
}

type Part struct {
	Number    int    `json:"number"`
	SHA256    string `json:"sha256"`
	SizeBytes int64  `json:"size_bytes"`
}

// UnmarshalJSON requires every member, because zero is a valid size for the
// terminal-only entry and must not stand in for an omitted one.
func (p *Part) UnmarshalJSON(raw []byte) error {
	var fields struct {
		Number    *int    `json:"number"`
		SHA256    *string `json:"sha256"`
		SizeBytes *int64  `json:"size_bytes"`
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(&fields) != nil || fields.Number == nil || fields.SHA256 == nil || fields.SizeBytes == nil {
		return errors.New("agent output part entry invalid")
	}
	*p = Part{Number: *fields.Number, SHA256: *fields.SHA256, SizeBytes: *fields.SizeBytes}
	return nil
}

// Terminal attests the compressed objects before it and the uncompressed
// record lines in its own part. The last object's full digest is in its key.
type Terminal struct {
	SchemaVersion string `json:"schema_version"`
	Parts         []Part `json:"parts"`
	KeptBytes     *int64 `json:"kept_bytes"`
	DroppedBytes  *int64 `json:"dropped_bytes"`
}

type partKey struct {
	key, task, sha256 string
	ordinal, number   int
}

var taskARN = regexp.MustCompile(`^arn:[a-z0-9-]+:ecs:[a-z0-9-]+:[0-9]{12}:task/[a-zA-Z0-9_-]{1,255}/[0-9a-f]{32}$`)
var partName = regexp.MustCompile(`^([0-9]{6})-([0-9a-f]{64})\.gz$`)
var streamName = regexp.MustCompile(`^[a-z][a-z0-9.-]{0,63}$`)

// parseLaunch identifies the launch sequence a key belongs to and returns the
// rest of the key, which need not be a valid part name.
func parseLaunch(prefix, key string) (partKey, string, bool) {
	relative, ok := strings.CutPrefix(key, prefix)
	fields := strings.SplitN(relative, "/", 3)
	if !ok || len(fields) != 3 || len(fields[0]) != 1 || fields[0][0] < '0' || fields[0][0] > '2' {
		return partKey{}, "", false
	}
	task, err := base64.RawURLEncoding.DecodeString(fields[1])
	if err != nil || base64.RawURLEncoding.EncodeToString(task) != fields[1] || !taskARN.Match(task) {
		return partKey{}, "", false
	}
	return partKey{key: key, task: string(task), ordinal: int(fields[0][0] - '0')}, fields[2], true
}

func parseKey(prefix, key string) (partKey, error) {
	invalid := errors.New("agent output part key invalid")
	part, file, ok := parseLaunch(prefix, key)
	if !ok || artifacts.ValidRelativePath(strings.TrimSuffix(strings.TrimPrefix(key, prefix), "/")) != nil {
		return partKey{}, invalid
	}
	if file == "" {
		return part, nil // A reference to the launch folder.
	}
	match := partName.FindStringSubmatch(file)
	if match == nil || match[1] == "000000" {
		return partKey{}, invalid
	}
	part.number, _ = strconv.Atoi(match[1])
	part.sha256 = match[2]
	return part, nil
}

// ValidateReference recognizes a terminal part or a launch folder for an
// incomplete capture. Callers still validate the separate legacy reference.
func ValidateReference(step, path, digest string, size int64, complete bool, gap string) (bool, error) {
	prefix := step + "/" + Folder
	if !strings.HasPrefix(path, prefix) {
		return false, nil
	}
	invalid := errors.New("agent output reference invalid")
	key, err := parseKey(prefix, path)
	if err != nil || artifacts.ValidRelativePath(strings.TrimSuffix(path, "/")) != nil {
		return true, invalid
	}
	if key.number == 0 {
		if complete || gap == "" || digest != "" || size != 0 {
			return true, invalid
		}
		return true, nil
	}
	if digest != key.sha256 || size < 1 || size > MaxObjectBytes || complete == (gap != "") {
		return true, invalid
	}
	return true, nil
}

type decodedPart struct {
	records  []Record
	terminal *Terminal
	kept     int64
}

// VerifyTerminal attests the referenced part after the caller's exact object
// read. Discovery via Read checks every part, including the predecessors.
func VerifyTerminal(path string, body []byte, complete bool) error {
	last := path[strings.LastIndexByte(path, '/')+1:]
	match := partName.FindStringSubmatch(last)
	if match == nil {
		return errors.New("agent output terminal key invalid")
	}
	n, _ := strconv.Atoi(match[1])
	_, digest := artifacts.HashBytes(body)
	if digest != match[2] {
		return artifacts.ErrIntegrity
	}
	part, err := decodePart(n, body)
	if err != nil {
		return err
	}
	if part.terminal == nil {
		return errors.New("agent output terminal line missing")
	}
	if complete && *part.terminal.DroppedBytes != 0 {
		return errors.New("agent output with dropped bytes marked complete")
	}
	return nil
}

func decodePart(n int, body []byte) (decodedPart, error) {
	invalid := errors.New("agent output part invalid")
	if len(body) > MaxObjectBytes {
		return decodedPart{}, invalid
	}
	z, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		return decodedPart{}, invalid
	}
	defer z.Close()
	raw, err := io.ReadAll(io.LimitReader(z, MaxPlainBytes+1))
	if err != nil || len(raw) == 0 || len(raw) > MaxPlainBytes || raw[len(raw)-1] != '\n' {
		return decodedPart{}, invalid
	}
	var result decodedPart
	for offset := 0; offset < len(raw); {
		line, rest, _ := bytes.Cut(raw[offset:], []byte{'\n'})
		var header struct {
			SchemaVersion json.RawMessage `json:"schema_version"`
		}
		if json.Unmarshal(line, &header) != nil {
			return decodedPart{}, invalid
		}
		if header.SchemaVersion != nil {
			var terminal Terminal
			if artifacts.DecodeRecord(line, &terminal) != nil || len(rest) != 0 {
				return decodedPart{}, errors.New("agent output terminal line invalid")
			}
			if err := terminal.validate(n, raw[:offset], result.kept); err != nil {
				return decodedPart{}, err
			}
			result.terminal = &terminal
			return result, nil
		}
		var record Record
		if artifacts.DecodeRecord(line, &record) != nil || !streamName.MatchString(record.Stream) ||
			len(record.Data) == 0 || record.Call < 0 || int64(record.Call) > maxCounter || record.Invocation < 0 || int64(record.Invocation) > maxCounter {
			return decodedPart{}, errors.New("agent output record invalid")
		}
		result.records = append(result.records, record)
		result.kept += int64(len(record.Data))
		offset += len(line) + 1
	}
	return result, nil
}

func (t Terminal) validate(number int, lastRecords []byte, lastKept int64) error {
	if t.SchemaVersion != TerminalSchema {
		return errors.New("agent output terminal schema unsupported")
	}
	invalid := errors.New("agent output terminal part table or byte counts invalid")
	if number < 1 || len(t.Parts) != number || t.KeptBytes == nil || t.DroppedBytes == nil ||
		*t.KeptBytes < lastKept || *t.KeptBytes > MaxKeptBytes || *t.DroppedBytes < 0 || *t.DroppedBytes > maxCounter ||
		(number == 1 && *t.KeptBytes != lastKept) {
		return invalid
	}
	for i, part := range t.Parts[:number-1] {
		if part.Number != i+1 || !artifacts.ValidSHA256(part.SHA256) || part.SizeBytes < 1 || part.SizeBytes > MaxObjectBytes {
			return invalid
		}
	}
	last := t.Parts[number-1]
	size, digest := artifacts.HashBytes(lastRecords)
	if last.Number != number || last.SizeBytes != size || last.SHA256 != digest {
		return invalid
	}
	return nil
}
