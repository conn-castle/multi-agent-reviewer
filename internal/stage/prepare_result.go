package stage

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

const (
	LegacyManifestPath    = "run-manifest.json"
	prepareResultSchema   = "prepare-result.v1"
	maxPrepareResultJSON  = 16 << 20
	MaxPrepareResultBytes = maxPrepareResultJSON + (64 << 10)
)

var ErrPreparationMissing = failure.New("no committed preparation result or legacy run manifest")

// Keep the original manifest and diff bytes in JSON byte fields (base64).
// Later stages and SQL already bind the manifest's original size and digest.
// Field order is part of the format so manifest-only readers can stop early.
type prepareResult struct {
	Schema       string                     `json:"schema_version"`
	Manifest     []byte                     `json:"run_manifest"`
	Measurements telemetry.TaskMeasurements `json:"measurements"`
	Diff         []byte                     `json:"diff"`
}

func DecodePrepareResult(raw []byte, runID string) (LoadedRun, telemetry.TaskMeasurements, error) {
	var empty telemetry.TaskMeasurements
	if len(raw) > MaxPrepareResultBytes {
		return LoadedRun{}, empty, failure.Wrap("compressed Prepare result exceeds size limit", artifacts.ErrSizeLimit)
	}
	return decodePrepareResult(bytes.NewReader(raw), runID)
}

func decodePrepareResult(raw io.Reader, runID string) (LoadedRun, telemetry.TaskMeasurements, error) {
	var empty telemetry.TaskMeasurements
	compressed := &io.LimitedReader{R: raw, N: MaxPrepareResultBytes + 1}
	input := bufio.NewReader(compressed)
	reader, err := gzip.NewReader(input)
	if err != nil {
		return LoadedRun{}, empty, failure.Wrap("Prepare result gzip header is invalid", err)
	}
	defer reader.Close()
	reader.Multistream(false)
	body, err := io.ReadAll(io.LimitReader(reader, maxPrepareResultJSON+1))
	if err != nil {
		return LoadedRun{}, empty, failure.Wrap("Prepare result gzip could not be verified", err)
	}
	if len(body) > maxPrepareResultJSON {
		return LoadedRun{}, empty, failure.Wrap("decoded Prepare result exceeds size limit", artifacts.ErrSizeLimit)
	}
	_, err = input.Peek(1)
	if compressed.N == 0 {
		return LoadedRun{}, empty, failure.Wrap("compressed Prepare result exceeds size limit", artifacts.ErrSizeLimit)
	}
	if err != io.EOF {
		if err != nil {
			return LoadedRun{}, empty, failure.Wrap("Prepare result gzip could not be verified", err)
		}
		return LoadedRun{}, empty, failure.New("Prepare result gzip contains trailing data")
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	loaded, err := decodePrepareManifest(decoder, runID)
	if err != nil {
		return LoadedRun{}, empty, err
	}
	var measurements telemetry.TaskMeasurements
	var diff []byte
	for _, field := range []struct {
		key string
		dst any
	}{{"measurements", &measurements}, {"diff", &diff}} {
		if err := takeResultToken(decoder, field.key); err != nil {
			return LoadedRun{}, empty, err
		}
		if err := decoder.Decode(field.dst); err != nil {
			return LoadedRun{}, empty, failure.Wrap("Prepare result JSON is invalid", err)
		}
	}
	if err := takeResultToken(decoder, json.Delim('}')); err != nil {
		return LoadedRun{}, empty, err
	}
	if measurements.Events == nil || diff == nil || len(bytes.TrimSpace(body[decoder.InputOffset():])) != 0 {
		return LoadedRun{}, empty, failure.New("Prepare result JSON is invalid")
	}
	if err := verifyPreparedDiff(loaded.Manifest, diff); err != nil {
		return LoadedRun{}, empty, err
	}
	for _, event := range measurements.Events {
		if event.RunID != runID || event.Version != "stage-timing.v1" {
			return LoadedRun{}, empty, failure.New("Prepare result timing identity is invalid")
		}
	}
	if task := measurements.Task; task != nil && (task.Version != "task-timing.v1" || task.TaskARN == "") {
		return LoadedRun{}, empty, failure.New("Prepare result task timing identity is invalid")
	}
	loaded.diff = diff
	return loaded, measurements, nil
}

func takeResultToken(decoder *json.Decoder, want json.Token) error {
	token, err := decoder.Token()
	if err != nil {
		return failure.Wrap("Prepare result JSON is invalid", err)
	}
	if token != want {
		return failure.New("Prepare result JSON is invalid")
	}
	return nil
}

// decodePrepareManifest consumes the fixed prefix only. JSON stores the
// manifest as base64 so downstream identities can hash its original bytes.
func decodePrepareManifest(decoder *json.Decoder, runID string) (LoadedRun, error) {
	for _, want := range []json.Token{json.Delim('{'), "schema_version", prepareResultSchema, "run_manifest"} {
		if err := takeResultToken(decoder, want); err != nil {
			return LoadedRun{}, failure.Wrap("Prepare result schema or manifest field is invalid", err)
		}
	}
	token, err := decoder.Token()
	encoded, ok := token.(string)
	if err != nil || !ok {
		return LoadedRun{}, failure.Wrap("Prepare result manifest bytes are invalid", err)
	}
	if len(encoded) > base64.StdEncoding.EncodedLen(artifacts.MaxManifestBytes) {
		return LoadedRun{}, failure.Wrap("Prepare result manifest exceeds size limit", artifacts.ErrSizeLimit)
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return LoadedRun{}, failure.Wrap("Prepare result manifest encoding is invalid", err)
	}
	loaded, err := DecodeRunManifest(raw, runID)
	if err != nil {
		return LoadedRun{}, failure.Wrap("Prepare result: "+failure.Message(err), err)
	}
	if len(loaded.Manifest.Artifacts) != 2 {
		return LoadedRun{}, failure.New("Prepare result lists unexpected artifacts")
	}
	diff, _ := artifactByPath(loaded.Manifest.Artifacts, "diff.patch")
	if diff.SizeBytes > findings.DiffLimitBytes {
		return LoadedRun{}, failure.Wrap("Prepare result diff exceeds size limit", artifacts.ErrSizeLimit)
	}
	loaded.bundled = true
	return loaded, nil
}

// Record body errors before gzip and JSON can replace them with truncation.
type prepareManifestBody struct {
	io.Reader
	readErr error
}

func (b *prepareManifestBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if b.readErr == nil && err != nil && !errors.Is(err, io.EOF) {
		b.readErr = err
	}
	return n, err
}

func readPrepareManifest(body io.Reader, runID string) (LoadedRun, error) {
	source := &prepareManifestBody{Reader: body}
	reader, err := gzip.NewReader(io.LimitReader(source, MaxPrepareResultBytes))
	if err != nil {
		return LoadedRun{}, classifyPrepareManifestError(failure.Wrap("Prepare result gzip header is invalid", err), source.readErr, false)
	}
	defer reader.Close()

	// Bound the bytes available to Decoder even if a token never terminates.
	prefix := &io.LimitedReader{R: reader, N: int64(base64.StdEncoding.EncodedLen(artifacts.MaxManifestBytes) + 256)}
	loaded, err := decodePrepareManifest(json.NewDecoder(prefix), runID)
	if err != nil {
		return LoadedRun{}, classifyPrepareManifestError(err, source.readErr, prefix.N == 0)
	}
	return loaded, nil
}

func classifyPrepareManifestError(decodeErr, readErr error, exhausted bool) error {
	class := reviewer.InvalidOutput
	truncated := errors.Is(decodeErr, io.EOF) || errors.Is(decodeErr, io.ErrUnexpectedEOF)
	// A body error matters only if it stopped decoding. An independently
	// detected validation or syntax error still describes invalid evidence.
	switch {
	case readErr != nil && (truncated || errors.Is(decodeErr, readErr)):
		if errors.Is(readErr, artifacts.ErrSizeLimit) {
			decodeErr = failure.Wrap("Prepare result exceeds the download limit", errors.Join(decodeErr, readErr))
		} else {
			class = reviewer.ArtifactTransfer
			decodeErr = failure.Wrap("Prepare result manifest could not be read", errors.Join(decodeErr, readErr))
		}
	case exhausted && truncated:
		decodeErr = failure.Wrap("Prepare result manifest exceeds size limit", errors.Join(decodeErr, artifacts.ErrSizeLimit))
	}
	return &reviewer.Error{Classification: class, Phase: "prepare_manifest", Message: failure.Message(decodeErr), Cause: decodeErr}
}

func verifyPreparedDiff(manifest prepare.Manifest, diff []byte) error {
	if len(diff) > findings.DiffLimitBytes {
		return failure.Wrap("Prepare result diff exceeds size limit", artifacts.ErrSizeLimit)
	}
	pin, ok := artifactByPath(manifest.Artifacts, "diff.patch")
	size, sum := artifacts.HashBytes(diff)
	if !ok || size != pin.SizeBytes || sum != pin.SHA256 {
		return failure.Wrap("Prepare result diff failed checksum or size verification", artifacts.ErrIntegrity)
	}
	return nil
}

func DecodeRunManifest(raw []byte, runID string) (LoadedRun, error) {
	if len(raw) > artifacts.MaxManifestBytes {
		return LoadedRun{}, failure.Wrap("run manifest exceeds size limit", artifacts.ErrSizeLimit)
	}
	var manifest prepare.Manifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return LoadedRun{}, failure.Wrap("run manifest was not valid JSON", err)
	}
	if err := prepare.ValidateStandaloneManifest(manifest); err != nil {
		return LoadedRun{}, err
	}
	if manifest.RunID != runID {
		return LoadedRun{}, failure.New("run manifest identity is invalid")
	}
	size, sum := artifacts.HashBytes(raw)
	return LoadedRun{Manifest: manifest, Size: size, SHA256: sum, Raw: raw}, nil
}

// ReadRunCommit selects the layout by committed keys and reads only the run
// manifest. open returns nil only for authoritative absence.
func ReadRunCommit(runID string, open func(string) (io.ReadCloser, error)) (LoadedRun, error) {
	return readRunCommit(runID, open, false)
}

func readRunCommit(runID string, open func(string) (io.ReadCloser, error), full bool) (LoadedRun, error) {
	current, err := open(artifacts.PrepareResultPath)
	if err != nil {
		if !full {
			if errors.Is(err, artifacts.ErrSizeLimit) {
				return LoadedRun{}, classifyPrepareManifestError(failure.Wrap("Prepare result exceeds the download limit", err), nil, false)
			}
			_, service := artifacts.ServiceDetails(err)
			if !artifacts.IsNotFound(err) && (service || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)) {
				return LoadedRun{}, classifyPrepareManifestError(err, err, false)
			}
		}
		return LoadedRun{}, err
	}
	if current != nil {
		defer current.Close()
	}
	legacy, err := open(LegacyManifestPath)
	if err != nil {
		return LoadedRun{}, err
	}
	if legacy != nil {
		defer legacy.Close()
	}
	switch {
	case current != nil && legacy != nil:
		return LoadedRun{}, failure.New("both Prepare result and legacy run manifest are committed")
	case current != nil && !full:
		return readPrepareManifest(current, runID)
	case current != nil:
		loaded, _, err := decodePrepareResult(current, runID)
		return loaded, err
	case legacy != nil:
		raw, err := io.ReadAll(io.LimitReader(legacy, artifacts.MaxManifestBytes+1))
		if err != nil {
			return LoadedRun{}, err
		}
		return DecodeRunManifest(raw, runID)
	default:
		return LoadedRun{}, ErrPreparationMissing
	}
}

// LoadRunManifest loads the manifest and its original byte identity.
func LoadRunManifest(ctx context.Context, store artifacts.Store, bucket, runID string) (LoadedRun, error) {
	return loadRun(ctx, store, bucket, runID, false)
}

// LoadPreparedRun also verifies the embedded diff and the complete result.
func LoadPreparedRun(ctx context.Context, store artifacts.Store, bucket, runID string) (LoadedRun, error) {
	return loadRun(ctx, store, bucket, runID, true)
}

func loadRun(ctx context.Context, store artifacts.Store, bucket, runID string, full bool) (LoadedRun, error) {
	return readRunCommit(runID, func(path string) (io.ReadCloser, error) {
		key, err := artifacts.RunKey(runID, path)
		if err != nil {
			return nil, err
		}
		present, probed, err := artifacts.ProbeExists(ctx, store, bucket, key)
		if err != nil || probed && !present {
			return nil, err
		}
		limit := int64(artifacts.MaxManifestBytes)
		if path == artifacts.PrepareResultPath {
			limit = MaxPrepareResultBytes
		}
		var body io.ReadCloser
		stream, canStream := store.(artifacts.ObjectOpener)
		if canStream && path == artifacts.PrepareResultPath && !full {
			body, err = stream.OpenObject(ctx, bucket, key, limit)
		} else {
			var buf bytes.Buffer
			_, _, err = store.GetExact(ctx, bucket, key, &buf, limit)
			body = io.NopCloser(&buf)
		}
		if err != nil {
			if !probed && artifacts.IsNotFound(err) {
				return nil, nil
			}
			if errors.Is(err, artifacts.ErrSizeLimit) {
				return nil, failure.Wrap(fmt.Sprintf("prepared input %s exceeds size limit", key), err)
			}
			return nil, failure.Wrap(fmt.Sprintf("prepared input %s could not be read", key), err)
		}
		return body, nil
	}, full)
}

// PrepareResultCommitError identifies a failure after the checkout upload.
type PrepareResultCommitError struct{ error }

func (e *PrepareResultCommitError) Unwrap() error { return e.error }

// UploadRun writes the verified checkout before committing the complete result.
func UploadRun(ctx context.Context, store artifacts.Store, bucket string, result prepare.Result, workDir string) (retErr error) {
	runID := result.Manifest.RunID
	loaded, err := DecodeRunManifest(result.ManifestBytes, runID)
	if err != nil {
		return err
	}
	if loaded.Size != result.ManifestSize || loaded.SHA256 != result.ManifestSHA256 {
		return failure.Wrap("prepared manifest changed before upload", artifacts.ErrIntegrity)
	}
	if len(loaded.Manifest.Artifacts) != 2 {
		return failure.New("prepared manifest lists unexpected artifacts")
	}
	diff, err := readPreparedDiff(workDir)
	if err != nil {
		return err
	}
	if err := verifyPreparedDiff(loaded.Manifest, diff); err != nil {
		return err
	}
	finish := telemetry.StartStage(ctx, "commit_snapshot")
	err = uploadCheckout(ctx, store, bucket, loaded, workDir)
	finish(err)
	if err != nil {
		return err
	}
	finish = telemetry.StartStage(ctx, "commit_result")
	defer func() {
		finish(retErr)
		if retErr != nil {
			retErr = &PrepareResultCommitError{retErr}
		}
	}()
	body, err := json.Marshal(prepareResult{Schema: prepareResultSchema, Manifest: loaded.Raw, Measurements: telemetry.Collected(ctx), Diff: diff})
	if err != nil {
		return failure.Wrap("Prepare result could not be encoded", err)
	}
	if len(body) > maxPrepareResultJSON {
		return failure.Wrap("decoded Prepare result exceeds size limit", artifacts.ErrSizeLimit)
	}
	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	_, err = writer.Write(body)
	if err = errors.Join(err, writer.Close()); err != nil {
		return failure.Wrap("Prepare result could not be compressed", err)
	}
	if compressed.Len() > MaxPrepareResultBytes {
		return failure.Wrap("compressed Prepare result exceeds size limit", artifacts.ErrSizeLimit)
	}
	key, err := artifacts.RunKey(runID, artifacts.PrepareResultPath)
	if err != nil {
		return err
	}
	size, sum := artifacts.HashBytes(compressed.Bytes())
	return artifacts.PutVerified(ctx, store, bucket, key, bytes.NewReader(compressed.Bytes()), size, sum, "application/gzip")
}

func readPreparedDiff(workDir string) ([]byte, error) {
	file, info, err := artifacts.OpenRegular(filepath.Join(workDir, "diff.patch"))
	if err != nil {
		return nil, failure.Wrap("prepared diff could not be opened", err)
	}
	defer file.Close()
	if info.Size() > findings.DiffLimitBytes {
		return nil, failure.Wrap("prepared diff exceeds size limit", artifacts.ErrSizeLimit)
	}
	diff, err := io.ReadAll(io.LimitReader(file, findings.DiffLimitBytes+1))
	if err != nil {
		return nil, failure.Wrap("prepared diff could not be read", err)
	}
	return diff, nil
}

func uploadCheckout(ctx context.Context, store artifacts.Store, bucket string, run LoadedRun, workDir string) error {
	const path = "checkout.tar.gz"
	pin, _ := artifactByPath(run.Manifest.Artifacts, path)
	key, err := artifacts.SnapshotKey(run.Manifest.RunID, pin.SHA256)
	if err != nil {
		return err
	}
	file, info, err := artifacts.OpenRegular(filepath.Join(workDir, path))
	if err != nil {
		return failure.Wrap("prepared checkout could not be opened", err)
	}
	defer file.Close()
	if info.Size() != pin.SizeBytes {
		return failure.Wrap("prepared checkout size changed before upload", artifacts.ErrIntegrity)
	}
	return artifacts.PutVerified(ctx, store, bucket, key, file, pin.SizeBytes, pin.SHA256, "application/gzip")
}
