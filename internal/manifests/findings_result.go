package manifests

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"

	"github.com/conn-castle/multi-agent-reviewer/internal/agentoutput"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

const (
	NormalizeResultSchema          = "normalize-result.v1"
	ConsolidateResultSchema        = "consolidate-result.v1"
	FindingsResultFile             = ReviewResultFile
	MaxFindingsResultBytes         = 64 << 20
	maxExpandedFindingsResultBytes = 80 << 20
)

func NormalizePrefix(reviewerKey, attemptID string) string {
	return "normalize/" + reviewerKey + "/" + attemptID
}

func NormalizeResultPath(reviewerKey, attemptID string) string {
	return NormalizePrefix(reviewerKey, attemptID) + "/" + FindingsResultFile
}

func ConsolidatePrefix(attemptID string) string { return "consolidate/" + attemptID }

func ConsolidateResultPath(attemptID string) string {
	return ConsolidatePrefix(attemptID) + "/" + FindingsResultFile
}

// Keep the schema and manifest first. Progress reads stop after the manifest.
// The call log can reach 32 MiB before base64 encoding and always goes last.
type NormalizeResult struct {
	SchemaVersion string                   `json:"schema_version"`
	Manifest      NormalizationAttempt     `json:"manifest"`
	Measurements  telemetry.Measurements   `json:"measurements"`
	Instruction   []byte                   `json:"instruction"`
	Findings      []byte                   `json:"findings"`
	Capture       *reviewer.SealedEvidence `json:"capture"`
	CallLog       []byte                   `json:"call_log"`
}

type ConsolidateResult struct {
	SchemaVersion string                   `json:"schema_version"`
	Manifest      ConsolidationAttempt     `json:"manifest"`
	Warnings      []byte                   `json:"warnings"`
	Measurements  telemetry.Measurements   `json:"measurements"`
	Instruction   []byte                   `json:"instruction"`
	OutputSchema  []byte                   `json:"output_schema"`
	Output        []byte                   `json:"output"`
	Capture       *reviewer.SealedEvidence `json:"capture"`
	CallLog       []byte                   `json:"call_log"`
}

func EncodeNormalizeResult(r NormalizeResult) ([]byte, error) {
	r.SchemaVersion = NormalizeResultSchema
	return encodeFindingsResult(r.SchemaVersion, r.fields(), r.CallLog, r.validate)
}

func EncodeConsolidateResult(r ConsolidateResult) ([]byte, error) {
	r.SchemaVersion = ConsolidateResultSchema
	return encodeFindingsResult(r.SchemaVersion, r.fields(), r.CallLog, r.validate)
}

var (
	errFindingsResultEncodingSize   = errors.New("findings result exceeds size limit")
	errFindingsResultCompressedSize = errors.New("compressed object exceeds size limit")
)

type resultMemberSizeError struct {
	name  string
	limit int64
}

func (e *resultMemberSizeError) Error() string {
	return fmt.Sprintf("result member %q exceeds %d bytes", e.name, e.limit)
}

func (f resultField) checkSize(size int64) error {
	if size > f.limit {
		return &resultMemberSizeError{name: f.name, limit: f.limit}
	}
	return nil
}

func encodeFindingsResult(schema string, fields []resultField, callLog []byte, validate func() error) ([]byte, error) {
	var out bytes.Buffer
	zw, err := gzip.NewWriterLevel(&out, gzip.BestSpeed)
	if err != nil {
		return nil, err
	}
	err = writeFindingsResult(zw, schema, fields, callLog)
	if err := errors.Join(err, zw.Close()); err != nil {
		return nil, err
	}
	if out.Len() > MaxFindingsResultBytes {
		return nil, fmt.Errorf("compressed: %w", errFindingsResultEncodingSize)
	}
	// Check call references after the capture size, so EncodeCommit can
	// replace oversized diagnostics before validating references to them.
	if err := validate(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func writeFindingsResult(zw *gzip.Writer, schema string, fields []resultField, callLog []byte) error {
	header := `{"schema_version":"` + schema + `"`
	expanded := len(header) + 1 // Include the closing brace.
	if _, err := io.WriteString(zw, header); err != nil {
		return err
	}
	fields = append(fields, resultField{"call_log", callLog, encodedMemberLimit(findings.CallLogLimitBytes)})
	for _, f := range fields {
		key := `,"` + f.name + `":`
		value, err := json.Marshal(f.dest)
		if err != nil {
			return err
		}
		if err := f.checkSize(int64(len(value))); err != nil {
			return err
		}
		expanded += len(key) + len(value)
		if expanded > maxExpandedFindingsResultBytes {
			return fmt.Errorf("expanded: %w", errFindingsResultEncodingSize)
		}
		if _, err := io.WriteString(zw, key); err != nil {
			return err
		}
		if _, err := zw.Write(value); err != nil {
			return err
		}
		// End each prefix at a deflate boundary to avoid pulling payload bytes.
		if f.name == "manifest" || f.name == "warnings" {
			if err := zw.Flush(); err != nil {
				return err
			}
		}
	}
	_, err := io.WriteString(zw, "}")
	return err
}

func DecodeNormalizeResult(body []byte) (NormalizeResult, error) {
	if len(body) > MaxFindingsResultBytes {
		return NormalizeResult{}, errFindingsResultCompressedSize
	}
	return readNormalizeResult(bytes.NewReader(body), true)
}

func DecodeConsolidateResult(body []byte) (ConsolidateResult, error) {
	if len(body) > MaxFindingsResultBytes {
		return ConsolidateResult{}, errFindingsResultCompressedSize
	}
	return readConsolidateResult(bytes.NewReader(body), nil, true)
}

func ReadNormalizeManifest(body io.Reader) (NormalizationAttempt, error) {
	var m NormalizationAttempt
	if err := readFindingsPrefix(body, NormalizeResultSchema, manifestResultField(&m)); err != nil {
		return NormalizationAttempt{}, err
	}
	return m, validateNormalizationAttempt(m)
}

func ReadConsolidateManifest(body io.Reader) (ConsolidationAttempt, error) {
	var m ConsolidationAttempt
	if err := readFindingsPrefix(body, ConsolidateResultSchema, manifestResultField(&m)); err != nil {
		return ConsolidationAttempt{}, err
	}
	return m, validateConsolidationAttempt(m)
}

func ReadConsolidateWarnings(body io.Reader) (ConsolidationAttempt, []byte, error) {
	var m ConsolidationAttempt
	var raw []byte
	err := readFindingsPrefix(body, ConsolidateResultSchema, manifestResultField(&m), warningsResultField(&raw))
	if err == nil {
		err = errors.Join(validateConsolidationAttempt(m), verifyEmbedded("warnings", m.Warnings, raw, MaxWarningsBytes))
	}
	return m, raw, err
}

func readFindingsPrefix(body io.Reader, schema string, fields ...resultField) error {
	limit := int64(resultFieldReadAhead)
	for _, f := range fields {
		limit += f.limit + resultFieldReadAhead
	}
	z, err := gzip.NewReader(&prefixReader{Reader: io.LimitReader(body, 2*limit)})
	if err != nil {
		return fmt.Errorf("open %s: %w", schema, err)
	}
	defer z.Close()
	member := &io.LimitedReader{R: z}
	_, err = readResultFields(member, schema, fields)
	return err
}

// Implement io.ByteReader so gzip does not buffer compressed payload beyond
// the current deflate block when fetching the small manifest prefix.
type prefixReader struct {
	io.Reader
	byte [1]byte
}

func (r *prefixReader) ReadByte() (byte, error) {
	_, err := io.ReadFull(r.Reader, r.byte[:])
	return r.byte[0], err
}

func (r NormalizeResult) validate() error {
	return r.validateMembers(func(spec resultCalls) error { return spec.verifyBytes(r.CallLog) })
}

func (r NormalizeResult) validateMembers(calls func(resultCalls) error) error {
	m := r.Manifest
	if r.SchemaVersion != NormalizeResultSchema {
		return fmt.Errorf("normalize result schema is invalid")
	}
	if err := validateNormalizationAttempt(m); err != nil {
		return err
	}
	step := NormalizeResultPath(m.ReviewerKey(), m.ConsolidationAttemptID)
	if err := r.Measurements.ValidateForStage("normalize"); err != nil {
		return err
	}
	if err := validateResultCapture(r.Capture, m.ExecutionEvidence, r.Measurements, step, m.Agent, m.Model, m.Reasoning, findings.OpNormalize); err != nil {
		return err
	}
	return errors.Join(
		verifyEmbedded("instruction", retainedVersion(m.Instruction), r.Instruction, artifacts.MaxManifestBytes),
		verifyEmbedded("findings", m.NormalizationOutput, r.Findings, findings.OutputLimitBytes),
		calls(resultCalls{m.CallLog, r.Capture, step, m.Agent, findings.OpNormalize}),
	)
}

func (r ConsolidateResult) validate() error {
	return r.validateMembers(func(spec resultCalls) error { return spec.verifyBytes(r.CallLog) })
}

func (r ConsolidateResult) validateMembers(calls func(resultCalls) error) error {
	m := r.Manifest
	if r.SchemaVersion != ConsolidateResultSchema {
		return fmt.Errorf("consolidate result schema is invalid")
	}
	if err := validateConsolidationAttempt(m); err != nil {
		return err
	}
	if err := r.Measurements.ValidateForStage("consolidate"); err != nil {
		return err
	}
	if err := validateResultCapture(r.Capture, m.ExecutionEvidence, r.Measurements, ConsolidateResultPath(m.ConsolidationAttemptID), m.Agent, m.Model, m.Reasoning, findings.OpConsolidate); err != nil {
		return err
	}
	return errors.Join(
		verifyEmbedded("instruction", retainedVersion(m.Instruction), r.Instruction, artifacts.MaxManifestBytes),
		verifyEmbedded("output schema", retainedVersion(m.OutputSchema), r.OutputSchema, artifacts.MaxManifestBytes),
		verifyEmbedded("warnings", m.Warnings, r.Warnings, MaxWarningsBytes),
		verifyEmbedded("output", m.ConsolidatedOutput, r.Output, findings.OutputLimitBytes),
		calls(resultCalls{m.CallLog, r.Capture, ConsolidateResultPath(m.ConsolidationAttemptID), m.Agent, findings.OpConsolidate}),
	)
}

type resultCalls struct {
	pin         *RetainedObject
	capture     *reviewer.SealedEvidence
	path, agent string
	operation   findings.Operation
}

func (s resultCalls) verifyBytes(raw []byte) error {
	if err := verifyEmbedded("call log", s.pin, raw, findings.CallLogLimitBytes); err != nil || raw == nil {
		return err
	}
	return s.verify(bytes.NewReader(raw), nil)
}

func (s resultCalls) verify(raw io.Reader, visit func(findings.CallRecord) error) error {
	captured := map[int]reviewer.EvidenceReference{}
	if s.capture != nil {
		for _, c := range s.capture.Calls {
			captured[c.Call] = c.Reference(s.path)
		}
	}
	return findings.ReadCallLog(raw, func(c findings.CallRecord, i int) error {
		inputHash := sha256.Sum256([]byte(c.Input))
		outputHash := sha256.Sum256([]byte(c.Output))
		if c.Input == "" || hex.EncodeToString(inputHash[:]) != c.InputSHA256 ||
			c.Output != "" && hex.EncodeToString(outputHash[:]) != c.OutputSHA256 ||
			c.DiscardedSHA256 != "" && (!artifacts.ValidSHA256(c.DiscardedSHA256) || c.Output != "" || c.DiscardedSHA256 != c.OutputSHA256) {
			return fmt.Errorf("embedded call input or output identity is invalid")
		}
		if c.Sequence != i || c.Operation != string(s.operation) || c.Agent != s.agent {
			return fmt.Errorf("embedded call is out of order or has incompatible provenance")
		}
		if c.ExecutionEvidence != nil {
			if s.capture != nil && captureWasOmitted(s.capture) {
				if !validResultEvidence(s.path, c.ExecutionEvidence) {
					return fmt.Errorf("embedded call evidence reference is invalid")
				}
			} else if ref, ok := captured[c.Sequence]; !ok || *c.ExecutionEvidence != ref {
				return fmt.Errorf("embedded call evidence reference is invalid")
			}
		}
		if visit != nil {
			return visit(c)
		}
		return nil
	})
}

func retainedVersion(obj *VersionedObject) *RetainedObject {
	if obj == nil {
		return nil
	}
	return &RetainedObject{Path: obj.Path, SizeBytes: obj.SizeBytes, SHA256: obj.SHA256}
}

func verifyEmbedded(name string, pin *RetainedObject, body []byte, limit int64) error {
	if pin == nil && body == nil {
		return nil
	}
	size, sum := artifacts.HashBytes(body)
	if pin == nil || size != pin.SizeBytes || sum != pin.SHA256 || size > limit {
		return fmt.Errorf("embedded %s failed size or checksum verification", name)
	}
	return nil
}

func ResultCaptureReference(c *reviewer.SealedEvidence, path string) *reviewer.EvidenceReference {
	if c == nil {
		return nil
	}
	return &reviewer.EvidenceReference{Path: path, Complete: c.Metadata.Complete, Gap: c.Metadata.Gap}
}

func validateResultCapture(c *reviewer.SealedEvidence, ref *reviewer.EvidenceReference, measurements telemetry.Measurements, path, agent, model, reasoning string, operation findings.Operation) error {
	if c == nil {
		if ref != nil {
			return fmt.Errorf("findings result capture is missing")
		}
		return nil
	}
	if err := c.Validate(); err != nil {
		return err
	}
	// Local Docker captures use a local ID even when the runner records ECS
	// task telemetry. The released result format permits this pairing.
	if c.Identity.ECS != "" && measurements.Task != nil && c.Identity.ECS != measurements.Task.TaskARN {
		return fmt.Errorf("findings result capture task differs from task metadata")
	}
	m := c.Metadata
	if m.Provider != agent || m.Model != model || m.Reasoning != reasoning || m.Operation != string(operation) {
		return fmt.Errorf("findings result capture belongs to another invocation")
	}
	if err := c.ValidateCalls(agent, model, reasoning, string(operation)); err != nil {
		return err
	}
	want := ResultCaptureReference(c, path)
	if ref == nil || *want != *ref {
		return fmt.Errorf("findings result capture identity is invalid")
	}
	return nil
}

func validResultEvidence(path string, e *reviewer.EvidenceReference) bool {
	return e.Path == path && e.SHA256 == "" && e.SizeBytes == 0 &&
		e.Complete == (e.Gap == "") && !strings.ContainsAny(e.Gap, "\r\n") && reviewer.SafeDiagnostic([]byte(e.Gap))
}

// ReadNormalizeResult verifies the entire envelope without retaining its call log.
func ReadNormalizeResult(body io.Reader) (NormalizeResult, error) {
	return readNormalizeResult(body, false)
}

func readNormalizeResult(body io.Reader, retainCalls bool) (NormalizeResult, error) {
	var r NormalizeResult
	var callLog *[]byte
	if retainCalls {
		callLog = &r.CallLog
	}
	err := readFindingsResult(body, NormalizeResultSchema, r.fields(), callLog, nil, func(read func(resultCalls) error) error {
		r.SchemaVersion = NormalizeResultSchema
		return r.validateMembers(read)
	})
	return r, err
}

// ReadConsolidateResult verifies the full envelope and optionally visits each
// verified call. The caller must discard visitor state if the object fails.
func ReadConsolidateResult(body io.Reader, visit func(findings.CallRecord) error) (ConsolidateResult, error) {
	return readConsolidateResult(body, visit, false)
}

func readConsolidateResult(body io.Reader, visit func(findings.CallRecord) error, retainCalls bool) (ConsolidateResult, error) {
	var r ConsolidateResult
	var callLog *[]byte
	if retainCalls {
		callLog = &r.CallLog
	}
	err := readFindingsResult(body, ConsolidateResultSchema, r.fields(), callLog, visit, func(read func(resultCalls) error) error {
		r.SchemaVersion = ConsolidateResultSchema
		return r.validateMembers(read)
	})
	return r, err
}

type resultField struct {
	name  string
	dest  any
	limit int64
}

const (
	resultFieldReadAhead       = 128
	maxResultMeasurementsBytes = artifacts.MaxManifestBytes
)

var maxResultCaptureBytes = encodedMemberLimit(agentoutput.MaxPartBytes) + artifacts.MaxManifestBytes

func manifestResultField(m any) resultField {
	return resultField{"manifest", m, artifacts.MaxManifestBytes}
}

func warningsResultField(warnings *[]byte) resultField {
	return resultField{"warnings", warnings, encodedMemberLimit(MaxWarningsBytes)}
}

func (r *NormalizeResult) fields() []resultField {
	return []resultField{
		manifestResultField(&r.Manifest),
		{"measurements", &r.Measurements, maxResultMeasurementsBytes},
		{"instruction", &r.Instruction, encodedMemberLimit(artifacts.MaxManifestBytes)},
		{"findings", &r.Findings, encodedMemberLimit(findings.OutputLimitBytes)},
		{"capture", &r.Capture, maxResultCaptureBytes},
	}
}

func (r *ConsolidateResult) fields() []resultField {
	return []resultField{
		manifestResultField(&r.Manifest),
		warningsResultField(&r.Warnings),
		{"measurements", &r.Measurements, maxResultMeasurementsBytes},
		{"instruction", &r.Instruction, encodedMemberLimit(artifacts.MaxManifestBytes)},
		{"output_schema", &r.OutputSchema, encodedMemberLimit(artifacts.MaxManifestBytes)},
		{"output", &r.Output, encodedMemberLimit(findings.OutputLimitBytes)},
		{"capture", &r.Capture, maxResultCaptureBytes},
	}
}

func encodedMemberLimit(raw int) int64 {
	return int64(base64.StdEncoding.EncodedLen(raw)) + 2 // Include JSON quotes.
}

// Inspect the decoder's buffered value before typed decoding, without
// retaining another copy of a potentially large capture.
type structuredResultMember struct{ dest any }

func (m structuredResultMember) UnmarshalJSON(raw []byte) error {
	keys := json.NewDecoder(bytes.NewReader(raw))
	keys.UseNumber()
	if err := checkResultKeys(keys); err != nil {
		return err
	}
	value := json.NewDecoder(bytes.NewReader(raw))
	value.DisallowUnknownFields()
	return value.Decode(m.dest)
}

// Check decoded names per object, including objects inside arrays. The typed
// decoder alone accepts repeated keys and can overwrite earlier values.
func checkResultKeys(d *json.Decoder) error {
	token, err := d.Token()
	if err != nil {
		return err
	}
	if token != json.Delim('{') && token != json.Delim('[') {
		return nil
	}
	seen := make(map[string]bool)
	for d.More() {
		if token == json.Delim('{') {
			key, err := d.Token()
			if err != nil {
				return err
			}
			name := key.(string)
			if seen[name] {
				return fmt.Errorf("duplicate JSON key %q", name)
			}
			seen[name] = true
		}
		if err := checkResultKeys(d); err != nil {
			return err
		}
	}
	_, err = d.Token()
	return err
}

func readResultFields(member *io.LimitedReader, schema string, fields []resultField) (*json.Decoder, error) {
	member.N = resultFieldReadAhead
	d := json.NewDecoder(member)
	d.DisallowUnknownFields()
	for _, want := range []json.Token{json.Delim('{'), "schema_version", schema} {
		if tok, err := d.Token(); err != nil || tok != want {
			return nil, fmt.Errorf("%s header is invalid", schema)
		}
	}
	for _, f := range fields {
		member.N = f.limit + resultFieldReadAhead
		if tok, err := d.Token(); err != nil || tok != f.name {
			return nil, fmt.Errorf("expected result field %q", f.name)
		}
		start := d.InputOffset()
		dest := f.dest
		if _, binary := dest.(*[]byte); !binary {
			dest = &structuredResultMember{dest}
		}
		if err := d.Decode(dest); err != nil {
			if member.N == 0 && (errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF)) {
				return nil, &resultMemberSizeError{name: f.name, limit: f.limit}
			}
			return nil, fmt.Errorf("invalid result field %q: %w", f.name, err)
		}
		// Check the consumed size separately from read-ahead, discounting the colon.
		if err := f.checkSize(d.InputOffset() - start - 1); err != nil {
			return nil, err
		}
	}
	return d, nil
}

func readFindingsResult(body io.Reader, schema string, fields []resultField, callLog *[]byte, visit func(findings.CallRecord) error,
	verify func(func(resultCalls) error) error) error {
	bounded := &io.LimitedReader{R: body, N: MaxFindingsResultBytes + 1}
	err := decodeFindingsResult(bounded, schema, fields, callLog, visit, verify)
	if bounded.N == 0 {
		return errFindingsResultCompressedSize
	}
	return err
}

func decodeFindingsResult(body io.Reader, schema string, fields []resultField, callLog *[]byte, visit func(findings.CallRecord) error,
	verify func(func(resultCalls) error) error) error {
	compressed := bufio.NewReader(body)
	gz, err := gzip.NewReader(compressed)
	if err != nil {
		return err
	}
	defer gz.Close()
	gz.Multistream(false)
	expanded := &io.LimitedReader{R: gz, N: maxExpandedFindingsResultBytes + 1}
	member := &io.LimitedReader{R: expanded}
	d, err := readResultFields(member, schema, fields)
	if err != nil {
		return err
	}
	member.N = resultFieldReadAhead
	if tok, err := d.Token(); err != nil || tok != "call_log" {
		return fmt.Errorf("expected final call_log field")
	}
	// JSON's decoder buffers a string as a single token. Continue from its
	// short read-ahead buffer and decode this final base64 member incrementally.
	tail := bufio.NewReader(io.MultiReader(d.Buffered(), expanded))
	if err := resultDelimiter(tail, ':'); err != nil {
		return err
	}
	if err := verify(func(s resultCalls) error { return readResultCalls(tail, s, callLog, visit) }); err != nil {
		return err
	}
	if err := resultDelimiter(tail, '}'); err != nil {
		return err
	}
	if _, err := resultNonSpace(tail); err != io.EOF {
		return fmt.Errorf("findings result contains trailing or corrupt gzip data")
	}
	if expanded.N == 0 {
		return fmt.Errorf("expanded: %w", errFindingsResultEncodingSize)
	}
	if _, err := compressed.Peek(1); err != io.EOF {
		return fmt.Errorf("findings result contains trailing compressed data")
	}
	return nil
}

func resultNonSpace(r *bufio.Reader) (byte, error) {
	for {
		b, err := r.ReadByte()
		if err != nil || b != ' ' && b != '\t' && b != '\r' && b != '\n' {
			return b, err
		}
	}
}

func resultDelimiter(r *bufio.Reader, want byte) error {
	if b, err := resultNonSpace(r); err != nil || b != want {
		return fmt.Errorf("invalid result delimiter %q", want)
	}
	return nil
}

func readResultCalls(r *bufio.Reader, s resultCalls, callLog *[]byte, visit func(findings.CallRecord) error) error {
	if s.pin == nil {
		if err := resultDelimiter(r, 'n'); err != nil {
			return fmt.Errorf("unlinked result call log: %w", err)
		}
		var rest [3]byte
		if _, err := io.ReadFull(r, rest[:]); err != nil || string(rest[:]) != "ull" {
			return fmt.Errorf("unlinked result call log")
		}
		return nil
	}
	if s.pin.SizeBytes < 1 || s.pin.SizeBytes > findings.CallLogLimitBytes {
		return fmt.Errorf("embedded call log size exceeds limit")
	}
	if err := resultDelimiter(r, '"'); err != nil {
		return err
	}
	quoted := &base64ResultMember{body: r}
	h := sha256.New()
	raw := &io.LimitedReader{R: io.TeeReader(base64.NewDecoder(base64.StdEncoding.Strict(), quoted), h), N: s.pin.SizeBytes + 1}
	var retained bytes.Buffer
	var calls io.Reader = raw
	if callLog != nil {
		calls = io.TeeReader(raw, &retained)
	}
	if err := s.verify(calls, visit); err != nil {
		return err
	}
	if !quoted.closed || raw.N != 1 || hex.EncodeToString(h.Sum(nil)) != s.pin.SHA256 {
		return fmt.Errorf("embedded call log failed size or checksum verification")
	}
	if callLog != nil {
		*callLog = retained.Bytes()
	}
	return nil
}

// base64ResultMember exposes the unescaped bytes of the writer's base64
// string and consumes its closing quote. ReadSlice keeps scanning bounded.
type base64ResultMember struct {
	body    *bufio.Reader
	pending []byte
	closed  bool
	padded  bool
}

func (r *base64ResultMember) Read(p []byte) (int, error) {
	if len(r.pending) == 0 {
		if r.closed {
			return 0, io.EOF
		}
		b, err := r.body.ReadSlice('"')
		switch err {
		case nil:
			r.closed = true
			b = b[:len(b)-1]
		case bufio.ErrBufferFull:
		default:
			return 0, io.ErrUnexpectedEOF
		}
		if r.padded && len(b) > 0 {
			return 0, fmt.Errorf("data after base64 padding in result call log")
		}
		if padding := bytes.IndexByte(b, '='); padding >= 0 {
			if padding < len(b)-2 || b[len(b)-1] != '=' {
				return 0, fmt.Errorf("data after base64 padding in result call log")
			}
			r.padded = true
		}
		if bytes.IndexAny(b, "\r\n") >= 0 {
			return 0, fmt.Errorf("unescaped line break in result call log")
		}
		r.pending = b
		if len(b) == 0 {
			return 0, io.EOF
		}
	}
	n := copy(p, r.pending)
	r.pending = r.pending[n:]
	return n, nil
}

const findingsCaptureOmitted = "findings capture could not be retained"

func captureWasOmitted(c *reviewer.SealedEvidence) bool {
	return c.Metadata.Gap == findingsCaptureOmitted && len(c.Calls) == 0 && len(c.Parts) == 0 && c.FinalPart == nil
}

type findingsDiagnostics struct {
	stage, path, attempt, agent, model, reasoning string
	operation                                     findings.Operation
	measurements                                  *telemetry.Measurements
	capture                                       **reviewer.SealedEvidence
	ref                                           **reviewer.EvidenceReference
}

func (d findingsDiagnostics) prepare(ctx context.Context, captureRequired bool) {
	if err := d.measurements.ValidateForStage(d.stage); err != nil {
		slog.WarnContext(ctx, d.stage+"_measurements_incomplete", "reason", err.Error())
		*d.measurements = telemetry.UnavailableMeasurements(d.stage + "_measurements_invalid")
	}
	*d.ref = ResultCaptureReference(*d.capture, d.path)
	if err := validateResultCapture(*d.capture, *d.ref, *d.measurements, d.path, d.agent, d.model, d.reasoning, d.operation); err != nil {
		d.replaceCapture(ctx, err.Error())
	} else if captureRequired && *d.capture == nil {
		d.replaceCapture(ctx, "capture is missing")
	}
}

func (d findingsDiagnostics) replaceCapture(ctx context.Context, reason string) {
	slog.WarnContext(ctx, d.stage+"_capture_incomplete", "reason", reason)
	identity := agentoutput.Invocation{Local: d.attempt}
	if d.measurements.Task != nil {
		identity = agentoutput.Invocation{ECS: d.measurements.Task.TaskARN}
	}
	*d.capture = &reviewer.SealedEvidence{Identity: identity, Parts: []agentoutput.PartInfo{},
		Metadata: reviewer.EvidenceIndex{Version: "execution-evidence.v1", Provider: d.agent, Model: d.model, Reasoning: d.reasoning,
			Operation: string(d.operation), Gap: findingsCaptureOmitted, Gaps: []reviewer.EvidenceGap{{Reason: findingsCaptureOmitted}}}}
	*d.ref = ResultCaptureReference(*d.capture, d.path)
}

// finalizeCallLog binds provisional call references to the drained inventory.
func (d findingsDiagnostics) finalizeCallLog(ctx context.Context, raw *[]byte, pin *RetainedObject) error {
	capture := *d.capture
	if capture == nil || capture.StorageDiscardedBytes == 0 || pin == nil || len(*raw) == 0 {
		return nil
	}
	incomplete := make(map[int]reviewer.EvidenceReference)
	for _, call := range capture.Calls {
		if !call.Metadata.Complete {
			incomplete[call.Call] = call.Reference(d.path)
		}
	}
	if len(incomplete) == 0 {
		return nil
	}
	if err := verifyEmbedded("call log", pin, *raw, findings.CallLogLimitBytes); err != nil {
		return err
	}
	var calls []findings.CallRecord
	var revised []int
	if err := findings.ReadCallLog(bytes.NewReader(*raw), func(call findings.CallRecord, _ int) error {
		if ref, ok := incomplete[call.Sequence]; ok && call.ExecutionEvidence != nil &&
			call.ExecutionEvidence.Complete && validResultEvidence(d.path, call.ExecutionEvidence) {
			call.ExecutionEvidence = &ref
			revised = append(revised, len(calls))
		}
		calls = append(calls, call)
		return nil
	}); err != nil {
		return err
	}
	if len(revised) == 0 {
		return nil
	}
	// Use compact JSON so the drained gaps can use the original log's
	// formatting space without changing the wire format or its size limit.
	log, err := json.Marshal(calls)
	if err != nil {
		return err
	}
	if len(log) > findings.CallLogLimitBytes {
		// The capture inventory still records the affected calls and their
		// gaps. Omit the duplicate references if the log has no room for them.
		for _, i := range revised {
			calls[i].ExecutionEvidence = nil
		}
		log, err = json.Marshal(calls)
		if err != nil {
			return err
		}
		slog.WarnContext(ctx, d.stage+"_call_log_references_omitted", "calls", len(revised))
	}
	*raw = log
	pin.SizeBytes, pin.SHA256 = artifacts.HashBytes(log)
	return nil
}

func (d findingsDiagnostics) encode(ctx context.Context, encode func() ([]byte, error)) ([]byte, error) {
	for {
		body, err := encode()
		var oversized *resultMemberSizeError
		var marshalErr *json.MarshalerError
		switch {
		case errors.As(err, &oversized) && oversized.name == "measurements":
			slog.WarnContext(ctx, d.stage+"_measurements_incomplete", "reason", oversized.Error())
			*d.measurements = telemetry.UnavailableMeasurements(d.stage + "_measurements_oversized")
		case errors.As(err, &oversized) && oversized.name == "capture":
			d.replaceCapture(ctx, oversized.Error())
		case errors.Is(err, errFindingsResultEncodingSize) || errors.As(err, &marshalErr):
			return d.encodeWithoutDiagnostics(ctx, encode)
		default:
			return body, err
		}
	}
}

func (d findingsDiagnostics) encodeWithoutDiagnostics(ctx context.Context, encode func() ([]byte, error)) ([]byte, error) {
	slog.WarnContext(ctx, d.stage+"_measurements_incomplete", "reason", "diagnostic encoding failed")
	*d.measurements = telemetry.UnavailableMeasurements(d.stage + "_diagnostic_encoding_failed")
	if *d.capture != nil {
		d.replaceCapture(ctx, "diagnostic encoding failed")
	}
	return encode()
}

func (r *NormalizeResult) EncodeCommit(ctx context.Context) ([]byte, error) {
	m := &r.Manifest
	d := findingsDiagnostics{"normalize", NormalizeResultPath(m.ReviewerKey(), m.ConsolidationAttemptID), m.ConsolidationAttemptID,
		m.Agent, m.Model, m.Reasoning, findings.OpNormalize, &r.Measurements, &r.Capture, &m.ExecutionEvidence}
	d.prepare(ctx, m.Outcome == "success")
	if err := d.finalizeCallLog(ctx, &r.CallLog, m.CallLog); err != nil {
		return nil, err
	}
	return d.encode(ctx, func() ([]byte, error) { return EncodeNormalizeResult(*r) })
}

func (r *ConsolidateResult) EncodeCommit(ctx context.Context) ([]byte, error) {
	m := &r.Manifest
	d := findingsDiagnostics{"consolidate", ConsolidateResultPath(m.ConsolidationAttemptID), m.ConsolidationAttemptID,
		m.Agent, m.Model, m.Reasoning, findings.OpConsolidate, &r.Measurements, &r.Capture, &m.ExecutionEvidence}
	d.prepare(ctx, false)
	if err := d.finalizeCallLog(ctx, &r.CallLog, m.CallLog); err != nil {
		return nil, err
	}
	return d.encode(ctx, func() ([]byte, error) { return EncodeConsolidateResult(*r) })
}
