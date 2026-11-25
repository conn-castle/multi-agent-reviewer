package manifests

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math/rand/v2"
	"os"
	"reflect"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/agentoutput"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

func TestConsolidateManifestStopsAtFirstDeflateBoundary(t *testing.T) {
	input := make([]byte, 512<<10)
	random := rand.New(rand.NewPCG(10, 11))
	for i := range input {
		input[i] = byte('a' + random.IntN(26))
	}
	_, inputHash := artifacts.HashBytes(input)
	log, err := findings.EncodeCallLog([]findings.CallRecord{{
		Agent: "codex", Operation: string(findings.OpConsolidate), Sequence: 1, Input: string(input), InputSHA256: inputHash,
	}})
	if err != nil {
		t.Fatal(err)
	}
	m := failedConsolidation()
	size, sum := artifacts.HashBytes(log)
	m.CallLog = &RetainedObject{Path: "call-log", SizeBytes: size, SHA256: sum}
	raw, err := EncodeConsolidateResult(ConsolidateResult{Manifest: m, CallLog: log, Measurements: telemetry.UnstartedMeasurements()})
	if err != nil {
		t.Fatal(err)
	}
	end := bytes.Index(raw, []byte{0, 0, 255, 255}) + 4
	if end <= 4 || end > 4096 || len(raw) < 100<<10 {
		t.Fatalf("manifest boundary=%d for a %d-byte result", end, len(raw))
	}
	// The stream ends at the first deflate boundary. Reading any required
	// payload byte would encounter EOF with no gzip footer.
	got, err := ReadConsolidateManifest(bytes.NewReader(raw[:end]))
	if err != nil || got.CallLog == nil || *got.CallLog != *m.CallLog {
		t.Fatalf("prefix manifest=%+v err=%v", got, err)
	}
	if _, err := DecodeConsolidateResult(raw[:end]); err == nil {
		t.Fatal("full decoder accepted a truncated payload")
	}
	if full, err := DecodeConsolidateResult(raw); err != nil || !bytes.Equal(full.CallLog, log) {
		t.Fatalf("full result lost the call log: %v", err)
	}
}

func TestFindingsResultRejectsOversizedAndCorruptObjects(t *testing.T) {
	if _, err := DecodeConsolidateResult(make([]byte, MaxFindingsResultBytes+1)); err == nil || !strings.Contains(err.Error(), "compressed object exceeds") {
		t.Fatalf("oversized result error=%v", err)
	}
	var compressed bytes.Buffer
	z := gzip.NewWriter(&compressed)
	doc := ConsolidateResult{SchemaVersion: ConsolidateResultSchema, Manifest: failedConsolidation(), CallLog: []byte("unlinked call log"), Measurements: telemetry.UnstartedMeasurements()}
	if err := json.NewEncoder(z).Encode(doc); err != nil {
		t.Fatal(err)
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeConsolidateResult(compressed.Bytes()); err == nil || !strings.Contains(err.Error(), "unlinked result call log") {
		t.Fatalf("corrupt embedded object error=%v", err)
	}
}

func failedConsolidation() ConsolidationAttempt {
	return ConsolidationAttempt{
		SchemaVersion: ConsolidationAttemptSchema, RunID: "testrun000000001", ConsolidationAttemptID: "testnorm00000001",
		Agent: "codex", Model: "test", Reasoning: "low", Outcome: "failed", Classification: "native_failed",
		StartedAt: "2026-09-07T00:00:00Z", CompletedAt: "2026-09-07T00:00:00Z",
	}
}

func maximumMeasurements(stage string) telemetry.Measurements {
	m := telemetry.UnstartedMeasurements()
	duration := int64(1234)
	// Each failed request carries the maximum authored message and error code.
	event := telemetry.Event{
		Version: "stage-timing.v1", Name: "s3_read_exact", Phase: "completed", Time: time.Unix(1788739200, 0).UTC(),
		ElapsedMS: 123456, DurationMS: &duration, Outcome: "failed", RunID: "testrun000000001", Stage: stage,
		Operation: "GetObject", Resource: "runs/testrun000000001/normalize/codex-reviewer/testnorm00000001/result.json.gz",
		RequestID: "ABCDEFGHIJKLMNOP", HTTPStatus: 503, ErrorType: "ServiceUnavailable", ErrorCode: strings.Repeat("e", 128),
		Message: strings.Repeat("m", 2048), Provider: "codex", ReviewerID: "codex-reviewer", AttemptID: "testnorm00000001",
	}
	for range 2048 {
		m.Events = append(m.Events, event)
	}
	return m
}

func requireMemberSizeError(t *testing.T, err error, field string) {
	t.Helper()
	var sizeErr *resultMemberSizeError
	if !errors.As(err, &sizeErr) || sizeErr.name != field {
		t.Fatalf("%s: expected member size error, got %v", field, err)
	}
}

func TestNormalizeCommitDropsOversizedMeasurements(t *testing.T) {
	r := NormalizeResult{
		Manifest: validNormalization(), Measurements: maximumMeasurements("normalize"),
		Instruction: []byte("extract findings"), Findings: []byte(`{"findings":[]}`), CallLog: []byte("[]"),
	}
	m := &r.Manifest
	m.Instruction.SizeBytes, m.Instruction.SHA256 = artifacts.HashBytes(r.Instruction)
	m.NormalizationOutput.SizeBytes, m.NormalizationOutput.SHA256 = artifacts.HashBytes(r.Findings)
	m.CallLog.SizeBytes, m.CallLog.SHA256 = artifacts.HashBytes(r.CallLog)
	r.Capture = &reviewer.SealedEvidence{
		Identity: agentoutput.Invocation{Local: m.ConsolidationAttemptID},
		Metadata: reviewer.EvidenceIndex{Version: "execution-evidence.v1", Provider: m.Agent, Model: m.Model,
			Reasoning: m.Reasoning, Operation: string(findings.OpNormalize), Gap: "fixture gap"},
	}
	m.ExecutionEvidence = ResultCaptureReference(r.Capture, NormalizeResultPath(m.ReviewerKey(), m.ConsolidationAttemptID))
	_, err := EncodeNormalizeResult(r)
	requireMemberSizeError(t, err, "measurements")

	raw, err := r.EncodeCommit(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	streamed, err := ReadNormalizeResult(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	indexed, err := DecodeNormalizeResult(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(indexed.CallLog, r.CallLog) || streamed.CallLog != nil {
		t.Fatal("only the in-memory decoder should retain the call log")
	}
	streamed.CallLog = indexed.CallLog
	if !reflect.DeepEqual(streamed, indexed) || !bytes.Equal(indexed.Findings, r.Findings) ||
		!reflect.DeepEqual(indexed.Measurements, telemetry.UnavailableMeasurements("normalize_measurements_oversized")) ||
		indexed.Manifest.ExecutionEvidence.Gap != "fixture gap" {
		t.Fatal("Normalize did not preserve findings and capture while substituting unavailable measurements")
	}
}

func TestConsolidateCommitDropsOversizedCapture(t *testing.T) {
	r := ConsolidateResult{Manifest: failedConsolidation(), Measurements: maximumMeasurements("consolidate"),
		Instruction: []byte("consolidate findings"), OutputSchema: []byte("{}"), Output: []byte(`{"overall_markdown":"Review","inline_comments":[]}`),
		Warnings: []byte("[]"),
	}
	m := &r.Manifest
	m.Outcome, m.Classification = "success", "success"
	sum := strings.Repeat("a", 64)
	m.Input = &ConsolidationInput{
		RunManifest: LinkedObject{Path: "run-manifest.json", SizeBytes: 1, SHA256: sum},
		Diff:        LinkedObject{Path: "diff.patch", SizeBytes: 1, SHA256: sum},
		Providers: []ConsolidationProviderInput{{Provider: "codex", ProviderAttemptID: "testprovider0001",
			AttemptManifest: LinkedObject{Path: ReviewResultPath("codex", "codex", "testprovider0001"), SizeBytes: 1, SHA256: sum}}},
	}
	m.Instruction = &VersionedObject{Path: "instruction", Version: findings.ConsolidationInstructionVersion}
	m.OutputSchema = &VersionedObject{Path: findings.SchemaObjectName, Version: findings.SchemaVersion}
	m.ConsolidatedOutput = &RetainedObject{Path: findings.OutputFileName}
	m.Warnings = &RetainedObject{Path: ConsolidationWarningsName}
	m.Instruction.SizeBytes, m.Instruction.SHA256 = artifacts.HashBytes(r.Instruction)
	m.OutputSchema.SizeBytes, m.OutputSchema.SHA256 = artifacts.HashBytes(r.OutputSchema)
	m.ConsolidatedOutput.SizeBytes, m.ConsolidatedOutput.SHA256 = artifacts.HashBytes(r.Output)
	m.Warnings.SizeBytes, m.Warnings.SHA256 = artifacts.HashBytes(r.Warnings)

	metadata := reviewer.EvidenceIndex{Version: "execution-evidence.v1", Provider: m.Agent, Model: m.Model,
		Reasoning: m.Reasoning, Operation: string(findings.OpConsolidate), Gap: "fixture gap"}
	call := reviewer.CallCaptureMetadata{Call: 1, Metadata: metadata}
	// HTML escaping expands this diagnostic string beyond the wire limit.
	call.Metadata.NativeVersion = strings.Repeat("&", int(maxResultCaptureBytes)/6+1)
	r.Capture = &reviewer.SealedEvidence{Identity: agentoutput.Invocation{Local: m.ConsolidationAttemptID},
		Metadata: metadata, Calls: []reviewer.CallCaptureMetadata{call}}
	path := ConsolidateResultPath(m.ConsolidationAttemptID)
	m.ExecutionEvidence = ResultCaptureReference(r.Capture, path)
	ref := call.Reference(path)
	_, inputHash := artifacts.HashBytes([]byte("model input"))
	var err error
	r.CallLog, err = findings.EncodeCallLog([]findings.CallRecord{{Agent: m.Agent, Operation: string(findings.OpConsolidate),
		Sequence: 1, ExecutionEvidence: &ref, Input: "model input", InputSHA256: inputHash}})
	if err != nil {
		t.Fatal(err)
	}
	m.CallLog = &RetainedObject{Path: findings.CallLogFileName}
	m.CallLog.SizeBytes, m.CallLog.SHA256 = artifacts.HashBytes(r.CallLog)

	oversized := r
	oversized.SchemaVersion = ConsolidateResultSchema
	_, err = EncodeConsolidateResult(oversized)
	requireMemberSizeError(t, err, "measurements")
	oversized.Measurements = telemetry.UnstartedMeasurements()
	_, err = EncodeConsolidateResult(oversized)
	requireMemberSizeError(t, err, "capture")
	rejectOversizedConsolidate(t, oversized, "capture")
	oversized.Measurements, oversized.Capture = r.Measurements, nil
	rejectOversizedConsolidate(t, oversized, "measurements")

	raw, err := r.EncodeCommit(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	visits := 0
	streamed, err := ReadConsolidateResult(bytes.NewReader(raw), func(c findings.CallRecord) error {
		visits++
		if c.ExecutionEvidence == nil || *c.ExecutionEvidence != ref {
			t.Error("capture fallback lost the call's evidence reference")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	indexed, err := DecodeConsolidateResult(raw)
	if err != nil {
		t.Fatal(err)
	}
	if visits != 1 || streamed.CallLog != nil || !bytes.Equal(indexed.CallLog, r.CallLog) {
		t.Fatal("capture fallback lost the call log")
	}
	streamed.CallLog = indexed.CallLog
	if !reflect.DeepEqual(streamed, indexed) || !bytes.Equal(indexed.Output, r.Output) ||
		!reflect.DeepEqual(indexed.Measurements, telemetry.UnavailableMeasurements("consolidate_measurements_oversized")) ||
		indexed.Capture == nil || !captureWasOmitted(indexed.Capture) || indexed.Manifest.ExecutionEvidence.Gap != findingsCaptureOmitted {
		t.Fatal("Consolidate did not preserve output and record the missing diagnostics")
	}
}

func rejectOversizedConsolidate(t *testing.T, r ConsolidateResult, field string) {
	t.Helper()
	raw := uncheckedConsolidateResult(t, r)
	_, streamErr := ReadConsolidateResult(bytes.NewReader(raw), nil)
	_, decodeErr := DecodeConsolidateResult(raw)
	for _, err := range []error{streamErr, decodeErr} {
		if err == nil || !strings.Contains(err.Error(), field) {
			t.Fatalf("oversized %s rejected with %v", field, err)
		}
	}
}

func uncheckedConsolidateResult(t *testing.T, r ConsolidateResult) []byte {
	t.Helper()
	var out bytes.Buffer
	z := gzip.NewWriter(&out)
	if err := errors.Join(json.NewEncoder(z).Encode(r), z.Close()); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func TestConsolidateManifestMemberLimit(t *testing.T) {
	r := ConsolidateResult{SchemaVersion: ConsolidateResultSchema, Manifest: failedConsolidation(),
		Measurements: telemetry.UnstartedMeasurements()}
	m, err := json.Marshal(r.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	r.Manifest.Model += strings.Repeat("m", artifacts.MaxManifestBytes-len(m))
	raw, err := EncodeConsolidateResult(r)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ReadConsolidateManifest(bytes.NewReader(raw)); err != nil {
		t.Fatalf("manifest at the exact limit rejected: %v", err)
	}
	if _, err := ReadConsolidateResult(bytes.NewReader(raw), nil); err != nil {
		t.Fatalf("full result with manifest at the exact limit rejected: %v", err)
	}
	r.Manifest.Model += "m"
	_, err = EncodeConsolidateResult(r)
	requireMemberSizeError(t, err, "manifest")
	rejectOversizedConsolidate(t, r, "manifest")
	_, err = ReadConsolidateManifest(bytes.NewReader(uncheckedConsolidateResult(t, r)))
	requireMemberSizeError(t, err, "manifest")
}

func TestConsolidateWarningsMemberLimit(t *testing.T) {
	r := ConsolidateResult{SchemaVersion: ConsolidateResultSchema, Manifest: failedConsolidation(),
		Measurements: telemetry.UnstartedMeasurements(), Warnings: bytes.Repeat([]byte{' '}, MaxWarningsBytes+1)}
	r.Manifest.Warnings = &RetainedObject{Path: ConsolidationWarningsName}
	r.Warnings = r.Warnings[:MaxWarningsBytes]
	r.Manifest.Warnings.SizeBytes, r.Manifest.Warnings.SHA256 = artifacts.HashBytes(r.Warnings)
	raw, err := EncodeConsolidateResult(r)
	if err != nil {
		t.Fatal(err)
	}
	_, warnings, err := ReadConsolidateWarnings(bytes.NewReader(raw))
	if err != nil || !bytes.Equal(warnings, r.Warnings) {
		t.Fatalf("warnings at the exact limit rejected: %v", err)
	}
	if decoded, err := DecodeConsolidateResult(raw); err != nil || !bytes.Equal(decoded.Warnings, r.Warnings) {
		t.Fatalf("full result with warnings at the exact limit rejected: %v", err)
	}

	r.Warnings = r.Warnings[:MaxWarningsBytes+1]
	r.Manifest.Warnings.SizeBytes, r.Manifest.Warnings.SHA256 = artifacts.HashBytes(r.Warnings)
	_, err = EncodeConsolidateResult(r)
	if err == nil || !strings.Contains(err.Error(), "warnings") {
		t.Fatalf("oversized warnings returned %v", err)
	}
	rejectOversizedConsolidate(t, r, "warnings")
	if _, _, err := ReadConsolidateWarnings(bytes.NewReader(uncheckedConsolidateResult(t, r))); err == nil {
		t.Fatal("warnings prefix accepted oversized warnings")
	}
}

func TestStreamedConsolidateLargeCallLogFitsLambdaHeap(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "result-*.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	writeLargeConsolidate(t, f)
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	runtime.GC()
	previous := debug.SetMemoryLimit(80 << 20)
	defer debug.SetMemoryLimit(previous)
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	baseline := mem.HeapInuse
	r := &heapTrackingReader{Reader: f}
	count := 0
	result, err := ReadConsolidateResult(r, func(c findings.CallRecord) error {
		count++
		r.sample()
		return nil
	})
	if err != nil || count != 10 || result.CallLog != nil || result.Manifest.CallLog.SizeBytes < 30<<20 {
		t.Fatalf("call log was not streamed: count=%d error=%v", count, err)
	}
	if peak := r.peak; peak > baseline+(64<<20) {
		t.Fatalf("verification used %d MiB additional heap, max 64 MiB", (peak-baseline)>>20)
	}
}

type heapTrackingReader struct {
	io.Reader
	bucket int
	peak   uint64
}

func (r *heapTrackingReader) sample() {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	r.peak = max(r.peak, m.HeapInuse)
}

func (r *heapTrackingReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.bucket += n
	if r.bucket >= 256<<10 {
		r.bucket = 0
		r.sample()
	}
	return n, err
}

func writeLargeConsolidate(t *testing.T, w io.Writer) {
	t.Helper()
	input := make([]byte, 3<<20)
	random := rand.New(rand.NewPCG(20, 21))
	for i := range input {
		input[i] = byte('a' + random.IntN(26))
	}
	_, sum := artifacts.HashBytes(input)
	calls := make([]findings.CallRecord, 10)
	ref := string(input)
	for i := range calls {
		calls[i] = findings.CallRecord{Agent: "codex", Operation: string(findings.OpConsolidate), Sequence: i + 1, Input: ref, InputSHA256: sum}
	}
	log, err := findings.EncodeCallLog(calls)
	if err != nil {
		t.Fatal(err)
	}
	size, digest := artifacts.HashBytes(log)
	m := failedConsolidation()
	m.CallLog = &RetainedObject{Path: "call-log", SizeBytes: size, SHA256: digest}
	result, err := EncodeConsolidateResult(ConsolidateResult{Manifest: m, CallLog: log, Measurements: telemetry.UnstartedMeasurements()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(result); err != nil {
		t.Fatal(err)
	}
}

func TestConsolidateRejectsCallEvidenceWithoutCaptureEntry(t *testing.T) {
	m := failedConsolidation()
	_, inputHash := artifacts.HashBytes([]byte("input"))
	log, err := findings.EncodeCallLog([]findings.CallRecord{{
		Agent: m.Agent, Operation: string(findings.OpConsolidate), Sequence: 1, Input: "input", InputSHA256: inputHash,
		ExecutionEvidence: &reviewer.EvidenceReference{},
	}})
	if err != nil {
		t.Fatal(err)
	}
	size, sum := artifacts.HashBytes(log)
	m.CallLog = &RetainedObject{Path: "call-log", SizeBytes: size, SHA256: sum}
	result := ConsolidateResult{SchemaVersion: ConsolidateResultSchema, Manifest: m, CallLog: log, Measurements: telemetry.UnstartedMeasurements()}
	raw := uncheckedConsolidateResult(t, result)
	if _, err := ReadConsolidateResult(bytes.NewReader(raw), nil); err == nil || !strings.Contains(err.Error(), "call evidence reference is invalid") {
		t.Fatalf("result accepted empty call capture reference without a matching call: %v", err)
	}
}

func TestConsolidateRejectsCallLogBytesAfterBase64Padding(t *testing.T) {
	m := failedConsolidation()
	_, inputHash := artifacts.HashBytes([]byte("input"))
	log, err := findings.EncodeCallLog([]findings.CallRecord{{
		Agent: m.Agent, Operation: string(findings.OpConsolidate), Sequence: 1, Input: "input", InputSHA256: inputHash,
	}})
	if err != nil {
		t.Fatal(err)
	}
	first := append(log, bytes.Repeat([]byte{' '}, 3071-len(log))...)
	log = append(bytes.Clone(first), ' ')
	size, sum := artifacts.HashBytes(log)
	m.CallLog = &RetainedObject{Path: "call-log", SizeBytes: size, SHA256: sum}
	r := ConsolidateResult{SchemaVersion: ConsolidateResultSchema, Manifest: m, CallLog: log, Measurements: telemetry.UnstartedMeasurements()}
	canonical, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	invalid := bytes.Replace(canonical, []byte(base64.StdEncoding.EncodeToString(log)),
		[]byte(base64.StdEncoding.EncodeToString(first)+"IA=="), 1)
	for _, tc := range []struct {
		body  []byte
		valid bool
	}{{canonical, true}, {invalid, false}} {
		var out bytes.Buffer
		z := gzip.NewWriter(&out)
		if err := errors.Join(func() error { _, err := z.Write(tc.body); return err }(), z.Close()); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadConsolidateResult(&out, nil); (err == nil) != tc.valid {
			t.Fatalf("canonical=%t, error=%v", tc.valid, err)
		}
	}
}
