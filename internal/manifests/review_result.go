package manifests

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"

	"github.com/conn-castle/multi-agent-reviewer/internal/agentoutput"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

const (
	ReviewResultSchema           = "review-result.v1"
	MaxReviewResultBytes         = 24 << 20
	MaxExpandedReviewResultBytes = 32 << 20
	ReviewResultFile             = "result.json.gz"
)

type ReviewResult struct {
	SchemaVersion string                   `json:"schema_version"`
	Manifest      ProviderAttempt          `json:"manifest"`
	Measurements  telemetry.Measurements   `json:"measurements"`
	NativeOutput  []byte                   `json:"native_output"`
	Capture       *reviewer.SealedEvidence `json:"capture"`
}

func ReviewPrefix(provider, reviewerKey, attemptID string) string {
	return "review/" + provider + "/" + reviewerKey + "/" + attemptID
}

func ReviewResultPath(provider, reviewerKey, attemptID string) string {
	return ReviewPrefix(provider, reviewerKey, attemptID) + "/" + ReviewResultFile
}

func ReviewAttemptID(path, provider, reviewerKey string) (string, bool) {
	for _, stem := range []struct{ prefix, suffix string }{
		{"providers/" + provider + "/review/", "/manifest.json"},
		{"review/" + provider + "/" + reviewerKey + "/", "/" + ReviewResultFile},
	} {
		id, ok := strings.CutPrefix(path, stem.prefix)
		if ok {
			id, ok = strings.CutSuffix(id, stem.suffix)
			if ok && artifacts.ValidID(id) {
				return id, true
			}
		}
	}
	return "", false
}

func NativeSourcePath(commitPath, provider, attemptID string) string {
	if strings.HasSuffix(commitPath, "/"+ReviewResultFile) {
		return commitPath
	}
	return ProviderOutputPath(provider, attemptID)
}

func EncodeReviewResult(result ReviewResult) ([]byte, error) {
	result.SchemaVersion = ReviewResultSchema
	result.Manifest.ExecutionEvidence = result.CaptureReference()
	if err := result.validate(); err != nil {
		return nil, err
	}
	// The manifest-only decoder has a smaller limit than the full result.
	// Its input includes the schema and manifest field names.
	header, err := json.Marshal(struct {
		SchemaVersion string          `json:"schema_version"`
		Manifest      ProviderAttempt `json:"manifest"`
	}{result.SchemaVersion, result.Manifest})
	if err != nil {
		return nil, err
	}
	if len(header)-1 > artifacts.MaxManifestBytes { // Exclude the closing envelope brace.
		return nil, errReviewManifestEncodingSize
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return nil, err
	}
	if len(raw) > MaxExpandedReviewResultBytes {
		return nil, fmt.Errorf("%w: expanded review result exceeds size limit", errReviewResultEncodingSize)
	}
	var out bytes.Buffer
	zw, err := gzip.NewWriterLevel(&out, gzip.BestSpeed)
	if err != nil {
		return nil, err
	}
	_, err = zw.Write(raw)
	if err := errors.Join(err, zw.Close()); err != nil {
		return nil, err
	}
	if out.Len() > MaxReviewResultBytes {
		return nil, fmt.Errorf("%w: compressed review result exceeds size limit", errReviewResultEncodingSize)
	}
	return out.Bytes(), nil
}

var (
	ErrReviewManifest             = errors.New("review result manifest is invalid")
	ErrReviewResult               = errors.New("review result is invalid")
	errReviewResultEncodingSize   = errors.New("review result is too large")
	errReviewManifestEncodingSize = errors.New("review result header exceeds the manifest size limit")
)

func DecodeReviewResult(body []byte) (ReviewResult, error) {
	if len(body) > MaxReviewResultBytes {
		return ReviewResult{}, fmt.Errorf("compressed review result exceeds size limit")
	}
	return decodeReviewResult(bytes.NewReader(body))
}

// ReadReviewResult streams the compressed object, retaining only typed fields.
// Decoding one member at a time avoids buffering a second copy of the JSON.
func ReadReviewResult(ctx context.Context, store artifacts.Store, bucket, key string) (result ReviewResult, size int64, sum string, err error) {
	var decodeErr error
	size, sum, err = artifacts.ReadExact(ctx, store, bucket, key, MaxReviewResultBytes, func(body io.Reader) {
		result, decodeErr = decodeReviewResult(body)
	})
	if err == nil && decodeErr != nil {
		err = fmt.Errorf("%w: %w", ErrReviewResult, decodeErr)
	}
	return
}

func decodeReviewResult(body io.Reader) (ReviewResult, error) {
	var result ReviewResult
	src := bufio.NewReader(body)
	gz, err := gzip.NewReader(src)
	if err != nil {
		return result, err
	}
	defer gz.Close()
	gz.Multistream(false)
	limited := &io.LimitedReader{R: gz, N: MaxExpandedReviewResultBytes + 1}
	dec := json.NewDecoder(limited)
	dec.DisallowUnknownFields()
	if token, err := dec.Token(); err != nil || token != json.Delim('{') {
		if limited.N == 0 {
			return result, fmt.Errorf("expanded object exceeds size limit")
		}
		return result, fmt.Errorf("review result JSON object is invalid")
	}
	fields := map[string]any{"schema_version": &result.SchemaVersion, "manifest": &result.Manifest,
		"measurements": &result.Measurements, "native_output": &result.NativeOutput, "capture": &result.Capture}
	for dec.More() {
		token, err := dec.Token()
		if err != nil {
			return ReviewResult{}, err
		}
		field, _ := token.(string)
		dest, ok := fields[field]
		if !ok {
			return ReviewResult{}, fmt.Errorf("unexpected review result field")
		}
		delete(fields, field)
		if err := dec.Decode(dest); err != nil {
			if limited.N == 0 {
				return ReviewResult{}, fmt.Errorf("expanded object exceeds size limit")
			}
			return ReviewResult{}, err
		}
	}
	if token, err := dec.Token(); err != nil || token != json.Delim('}') || len(fields) != 0 {
		return ReviewResult{}, fmt.Errorf("review result fields are incomplete")
	}
	_, err = dec.Token()
	if limited.N == 0 {
		return ReviewResult{}, fmt.Errorf("expanded object exceeds size limit")
	}
	if err != io.EOF {
		return ReviewResult{}, fmt.Errorf("review result contains trailing or corrupt gzip data")
	}
	if _, err := src.Peek(1); err != io.EOF {
		return ReviewResult{}, fmt.Errorf("review result contains trailing compressed data")
	}
	if err := result.validate(); err != nil {
		return ReviewResult{}, err
	}
	return result, nil
}

// ReadReviewManifest hashes the entire compressed result and decodes its header.
func ReadReviewManifest(ctx context.Context, store artifacts.Store, bucket, key string) (manifest ProviderAttempt, size int64, sum string, err error) {
	var decodeErr error
	size, sum, err = artifacts.ReadExact(ctx, store, bucket, key, MaxReviewResultBytes, func(body io.Reader) {
		manifest, decodeErr = DecodeReviewManifest(body)
	})
	if err == nil && decodeErr != nil {
		err = fmt.Errorf("%w: %w", ErrReviewManifest, decodeErr)
	}
	return
}

// DecodeReviewManifest reads only the version and leading manifest. The caller
// must independently bound and hash the compressed object for its identity.
func DecodeReviewManifest(body io.Reader) (ProviderAttempt, error) {
	var manifest ProviderAttempt
	gz, err := gzip.NewReader(body)
	if err != nil {
		return manifest, err
	}
	defer gz.Close()
	gz.Multistream(false)
	dec := json.NewDecoder(io.LimitReader(gz, artifacts.MaxManifestBytes))
	dec.DisallowUnknownFields()
	for _, want := range []json.Token{json.Delim('{'), "schema_version", ReviewResultSchema, "manifest"} {
		if token, err := dec.Token(); err != nil || token != want {
			return manifest, fmt.Errorf("review result header is invalid: expected %v", want)
		}
	}
	if err := dec.Decode(&manifest); err != nil {
		return ProviderAttempt{}, fmt.Errorf("decode review result manifest: %w", err)
	}
	if err := validateProviderAttempt(manifest, true); err != nil {
		return ProviderAttempt{}, err
	}
	return manifest, nil
}

// CaptureReference projects the status into the manifest for readers of the header.
func (r ReviewResult) CaptureReference() *reviewer.EvidenceReference {
	if r.Capture == nil {
		return nil
	}
	return &reviewer.EvidenceReference{
		Path:     ReviewResultPath(r.Manifest.Provider, r.Manifest.ReviewerKey(), r.Manifest.ProviderAttemptID),
		Complete: r.Capture.Metadata.Complete,
		Gap:      r.Capture.Metadata.Gap,
	}
}

func (r ReviewResult) validate() error {
	if r.SchemaVersion != ReviewResultSchema {
		return fmt.Errorf("review result schema is invalid")
	}
	if err := validateProviderAttempt(r.Manifest, true); err != nil {
		return err
	}
	if r.Manifest.NativeOutput != nil {
		size, sum := artifacts.HashBytes(r.NativeOutput)
		if size != r.Manifest.NativeOutput.SizeBytes || sum != r.Manifest.NativeOutput.SHA256 || size > reviewer.OutputLimitBytes || reviewer.InspectNativeBytes(r.Manifest.Provider, r.NativeOutput).Classification != reviewer.Success {
			return fmt.Errorf("review result native output identity is invalid")
		}
	} else if r.NativeOutput != nil {
		return fmt.Errorf("review result contains unlinked native output")
	}
	if err := r.Measurements.Validate(); err != nil {
		return err
	}
	return r.validateCapture()
}

func (r ReviewResult) validateCapture() error {
	if r.Capture != nil {
		if err := r.Capture.Validate(); err != nil {
			return err
		}
		if r.captureTaskMismatch() {
			return fmt.Errorf("review result capture task differs from task metadata")
		}
		index := r.Capture.Metadata
		if index.Provider != r.Manifest.Provider || index.Operation != "review" || index.Model != r.Manifest.Model || index.Reasoning != r.Manifest.Reasoning {
			return fmt.Errorf("review result capture belongs to another invocation")
		}
		want := r.CaptureReference()
		if r.Manifest.ExecutionEvidence == nil || *r.Manifest.ExecutionEvidence != *want {
			return fmt.Errorf("review result capture identity is invalid")
		}
	} else if r.Manifest.ExecutionEvidence != nil {
		return fmt.Errorf("review result capture is missing")
	}
	return nil
}

func (r ReviewResult) measurementTaskARN() string {
	if r.Measurements.Task == nil {
		return ""
	}
	return logctx.ECSTaskARN(r.Measurements.Task.TaskARN)
}

func (r ReviewResult) captureTaskMismatch() bool {
	task := r.measurementTaskARN()
	return task != "" && r.Capture.Identity.ECS != "" && r.Capture.Identity.ECS != task
}

// EncodeCommit degrades unusable diagnostics while keeping the manifest and
// inspected native output authoritative.
func (r *ReviewResult) EncodeCommit(ctx context.Context) ([]byte, error) {
	r.Manifest.ExecutionEvidence = r.CaptureReference()
	if err := r.validateCapture(); err != nil {
		slog.WarnContext(ctx, "review_capture_incomplete", "reason", err.Error())
		r.replaceCapture(ctx, "review capture validation failed")
	}
	measurementsReplaced := false
	if err := r.Measurements.Validate(); err != nil {
		slog.WarnContext(ctx, "review_measurements_incomplete", "reason", err.Error())
		r.Measurements = telemetry.UnavailableMeasurements("review_measurements_invalid")
		measurementsReplaced = true
	}
	body, err := EncodeReviewResult(*r)
	if r.Capture != nil && (errors.Is(err, errReviewManifestEncodingSize) ||
		isDiagnosticEncodingError(err) && captureMemberEncodingInvalid(r.Capture)) {
		r.replaceUnencodableCapture(ctx)
		body, err = EncodeReviewResult(*r)
	}
	if !measurementsReplaced && isDiagnosticEncodingError(err) {
		slog.WarnContext(ctx, "review_measurements_incomplete", "reason", "review diagnostic encoding failed")
		r.Measurements = telemetry.UnavailableMeasurements("review_diagnostic_encoding_failed")
		body, err = EncodeReviewResult(*r)
	}
	if isDiagnosticEncodingError(err) && r.Capture != nil {
		r.replaceUnencodableCapture(ctx)
		return EncodeReviewResult(*r)
	}
	return body, err
}

func isDiagnosticEncodingError(err error) bool {
	var marshalErr *json.MarshalerError
	var unsupported *json.UnsupportedValueError
	return errors.Is(err, errReviewResultEncodingSize) || errors.As(err, &marshalErr) || errors.As(err, &unsupported)
}

func captureMemberEncodingInvalid(c *reviewer.SealedEvidence) bool {
	raw, err := json.Marshal(c)
	return err != nil || len(raw) > MaxExpandedReviewResultBytes
}

func (r *ReviewResult) replaceUnencodableCapture(ctx context.Context) {
	const gap = "review diagnostic encoding failed"
	slog.WarnContext(ctx, "review_capture_incomplete", "reason", gap)
	r.replaceCapture(ctx, gap)
}

func (r *ReviewResult) replaceCapture(ctx context.Context, gap string) {
	identity := r.Capture.Identity
	if !identity.Valid() || r.captureTaskMismatch() {
		task := r.measurementTaskARN()
		if task == "" {
			task = telemetry.MeasurementTaskARN(ctx)
		}
		identity = agentoutput.Invocation{ECS: task}
		if task == "" {
			identity.Local = r.Manifest.ProviderAttemptID
		}
	}
	r.Capture = &reviewer.SealedEvidence{Identity: identity, Parts: []agentoutput.PartInfo{},
		Metadata: reviewer.EvidenceIndex{Version: "execution-evidence.v1", Provider: r.Manifest.Provider,
			Model: r.Manifest.Model, Reasoning: r.Manifest.Reasoning, Operation: "review",
			Gap: gap, Gaps: []reviewer.EvidenceGap{{Reason: gap}}}}
	r.Manifest.ExecutionEvidence = r.CaptureReference()
}
