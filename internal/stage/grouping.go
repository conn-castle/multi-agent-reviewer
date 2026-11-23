package stage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

// GroupingRequest is one grouping-only normalization over exactly the
// configured reviewer branches. It never runs extraction.
type GroupingRequest struct {
	Agent string
	// BeforeCommit proves hosted native termination after the AL session completes.
	BeforeCommit func() error
	// NativeWork is optional. The caller's context still governs input and commit.
	NativeWork             context.Context
	Store                  artifacts.Store
	Now                    func() time.Time
	Bucket                 string
	RunID                  string
	NormalizationAttemptID string
	Providers              []ProviderAttemptIdentity
	Schemas                normalize.OperationSchemas
	Normalizer             normalize.Normalizer
	WorkDir                string
}

type groupingWork struct {
	GroupingRequest
	manifest NormalizationManifest
	started  time.Time
}

func aggregateFailure(class reviewer.Classification, phase, message string) error {
	return Classified(manifests.ScopeAggregate, class, phase, message)
}

// ExecuteGrouping verifies provider attempts and every successful native
// review's committed extraction, groups the verified findings and commits the
// v7 normalization manifest last. A successful native review whose extraction
// is missing, failed or invalid commits a FAILED aggregate: its findings never
// silently disappear. All-native-failure is Skipped (existing policy).
// Failures before the run's model selection is verified are uncommitted.
func ExecuteGrouping(ctx context.Context, req GroupingRequest) NormalizationResult {
	now := req.Now
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	req.Now = now
	result := NormalizationResult{AttemptID: req.NormalizationAttemptID}
	if !artifacts.ValidID(req.RunID) || !artifacts.ValidID(req.NormalizationAttemptID) || !artifacts.ValidBucket(req.Bucket) {
		result.Err = aggregateFailure(reviewer.InvalidRequest, "request", "normalization identity is invalid")
		return result
	}
	phase := telemetry.Start(ctx, "download_provider_results")
	loaded, err := LoadProviderAttempts(ctx, req.Store, req.Bucket, req.RunID, req.Providers)
	phase(err)
	if err != nil {
		result.Err = reviewer.WithSecondary(aggregateFailure(ClassificationArtifactTransfer, "s3-download", "provider completion manifest could not be verified"), err)
		return result
	}
	if AllProvidersFailed(loaded) {
		slog.InfoContext(ctx, "work_skipped", "operation", "group_findings", "reason", "no_successful_native_reviews", "run_id", req.RunID, "normalization_attempt_id", req.NormalizationAttemptID)
		result.Skipped = true
		return result
	}
	phase = telemetry.Start(ctx, "download_run_manifest")
	run, err := LoadRunManifest(ctx, req.Store, req.Bucket, req.RunID)
	phase(err)
	if err != nil {
		result.Err = reviewer.WithSecondary(aggregateFailure(ClassificationArtifactTransfer, "s3-download", "run manifest could not be verified"), err)
		return result
	}
	selection := CombinationSelection(run.Manifest)
	model, reasoning := selection.Model, selection.Reasoning
	work := groupingWork{GroupingRequest: req, started: now()}
	work.manifest = NormalizationManifest{
		Agent:                  selection.Agent,
		SchemaVersion:          normalizationManifestSchema,
		RunID:                  req.RunID,
		NormalizationAttemptID: req.NormalizationAttemptID,
		Model:                  model,
		Reasoning:              reasoning,
		StartedAt:              work.started.Format(time.RFC3339),
	}
	if req.Agent != "" && req.Agent != selection.Agent {
		return commitNormalization(ctx, work, normalize.PipelineResult{}, nil, aggregateFailure(reviewer.InvalidRequest, "selection", "scheduled combination agent differs from frozen run settings"))
	}
	for _, p := range loaded {
		if err := selectedReviewer(run.Manifest, p.Provider, p.Manifest.ReviewerKey()); err != nil {
			return commitNormalization(ctx, work, normalize.PipelineResult{}, nil, aggregateFailure(reviewer.InvalidRequest, "request", "normalization provider list does not match the run manifest"))
		}
	}
	diffObj, ok := artifactByPath(run.Manifest.Artifacts, "diff.patch")
	if !ok {
		return commitNormalization(ctx, work, normalize.PipelineResult{}, nil, aggregateFailure(reviewer.InvalidRequest, "diff", "reviewed diff identity is missing"))
	}
	input := NormalizationInput{
		RunManifest: LinkedObject{Path: "run-manifest.json", SizeBytes: run.Size, SHA256: run.SHA256},
		Diff:        LinkedObject{Path: "diff.patch", SizeBytes: diffObj.SizeBytes, SHA256: diffObj.SHA256},
	}
	for _, p := range loaded {
		entry := manifests.NormalizationProviderInput{
			ReviewerID: p.Manifest.ReviewerID, Provider: p.Provider, ProviderAttemptID: p.AttemptID,
			AttemptManifest: LinkedObject{Path: p.ManifestPath, SizeBytes: p.ManifestSize, SHA256: p.ManifestSHA256},
		}
		if p.Manifest.NativeOutput != nil {
			native := nativeIdentity(p)
			entry.NativeOutput = &native
		}
		input.Providers = append(input.Providers, entry)
	}
	work.manifest.Input = &input
	phase = telemetry.Start(ctx, "download_diff")
	diff, err := getVerifiedRunBytes(ctx, req.Store, req.Bucket, req.RunID, input.Diff, normalize.DiffLimitBytes)
	phase(err)
	if err != nil {
		return commitNormalization(ctx, work, normalize.PipelineResult{}, nil, aggregateFailure(ClassificationArtifactTransfer, "s3-download", "reviewed diff could not be verified"))
	}
	phase = telemetry.Start(ctx, "verify_extractions")
	sources := make([]normalize.ProviderSource, 0, len(loaded))
	var findings []normalize.SourceFinding
	extractions := map[string]LoadedExtraction{}
	var extractionErr error
	for i, p := range loaded {
		sources = append(sources, providerSource(run.Manifest, p))
		if p.Manifest.Outcome != "success" {
			continue
		}
		extraction, err := LoadExtraction(ctx, req.Store, req.Bucket, run, p, req.NormalizationAttemptID)
		if err != nil {
			extractionErr = errors.Join(extractionErr, err)
			continue
		}
		input.Providers[i].Extraction = &LinkedObject{Path: extraction.ManifestPath, SizeBytes: extraction.ManifestSize, SHA256: extraction.ManifestSHA256}
		extractions[p.Manifest.ReviewerKey()] = extraction
		findings = append(findings, extraction.Findings...)
	}
	phase(extractionErr)
	if extractionErr != nil {
		return commitNormalization(ctx, work, normalize.PipelineResult{}, nil, extractionAggregateFailure(extractionErr))
	}
	if err := persistGroupingConfig(ctx, &work); err != nil {
		return commitNormalization(ctx, work, normalize.PipelineResult{}, nil, err)
	}
	piped, runErr := normalize.RunGrouping(ctx, req.Normalizer, normalize.PipelineWork{
		NativeWork: req.NativeWork, Agent: selection.Agent,
		Model: model, Reasoning: reasoning, Diff: diff, WorkDir: req.WorkDir, Schemas: req.Schemas,
		RunID: req.RunID, NormalizationAttemptID: req.NormalizationAttemptID,
	}, sources, findings)
	var warnings *manifests.FidelityWarnings
	if runErr == nil {
		warnings, runErr = fidelityWarnings(req, piped, extractions)
	}
	return commitNormalization(ctx, work, piped, warnings, runErr)
}

// extractionAggregateFailure names every unusable extraction. A credential
// rejection upstream has no aggregate discarded output, so it is reported as
// invalid aggregate input rather than a second credential finding.
func extractionAggregateFailure(err error) error {
	// Source revalidation can reject bytes before any grouping model call.
	// An upstream failed extraction still follows the existing aggregate
	// policy below; only a directly inspected source with a hash takes this path.
	var rejected *reviewer.Error
	if errors.As(err, &rejected) && rejected.Classification == reviewer.CredentialDetected && artifacts.ValidSHA256(rejected.DiscardedSHA256) {
		failure := *rejected
		failure.Phase = "group"
		failure.Message = withOtherExtractionDetail(failure.Message, err, rejected)
		return reviewer.WithSecondary(&failure, err)
	}
	class := ClassificationArtifactTransfer
	var parts []string
	for _, e := range flattenJoined(err) {
		parts = append(parts, extractionFailurePart(e))
		var loadErr *ExtractionLoadError
		if !errors.As(e, &loadErr) {
			continue
		}
		if loadErr.Reason == ExtractionNotOK {
			if len(parts) == 1 && loadErr.Classification != reviewer.CredentialDetected {
				class = loadErr.Classification
			} else if loadErr.Classification == reviewer.CredentialDetected {
				class = reviewer.InvalidOutput
			}
		}
	}
	return aggregateFailure(class, "extraction", strings.Join(parts, "; "))
}

// extractionFailurePart renders one joined extraction failure the same way
// the aggregate policy does.
func extractionFailurePart(e error) string {
	var loadErr *ExtractionLoadError
	if !errors.As(e, &loadErr) {
		return e.Error()
	}
	switch loadErr.Reason {
	case ExtractionMissing:
		return fmt.Sprintf("reviewer %s has no committed extraction; a successful native review is not a review without findings", loadErr.ReviewerKey)
	case ExtractionTransfer:
		return fmt.Sprintf("reviewer %s extraction could not be read from storage", loadErr.ReviewerKey)
	case ExtractionNotOK:
		return fmt.Sprintf("reviewer %s extraction failed (%s)", loadErr.ReviewerKey, loadErr.Classification)
	default:
		return fmt.Sprintf("reviewer %s extraction failed verification: %v", loadErr.ReviewerKey, loadErr.Err)
	}
}

// manifestDiagnosticLimit bounds a rendered normalization failure message.
// messageEnvelopeReserve leaves room for the provider, phase, and
// classification envelope FailureMessage adds around Message: without it a
// message near the limit falls back to a generic failure that erases the
// credential notice and the named reviewers.
const manifestDiagnosticLimit = 2048
const messageEnvelopeReserve = 128

// withOtherExtractionDetail appends the failures joined behind a credential
// rejection to the primary message, so the normalization manifest names every
// affected reviewer instead of only the credential one. A leaf that is the
// rejected error itself is skipped: its message is already primary. A leaf
// that wraps it (the ExtractionLoadError carrying the reviewer key) is still
// rendered, since the primary message alone does not name that reviewer.
// Appends stop at the diagnostic limit minus the envelope reserve so the
// credential message is never crowded out into the generic fallback.
func withOtherExtractionDetail(message string, err error, rejected *reviewer.Error) string {
	for _, e := range flattenJoined(err) {
		if e == rejected {
			continue
		}
		part := extractionFailurePart(e)
		if part == "" || strings.Contains(message, part) {
			continue
		}
		sep := "; "
		if message == "" {
			sep = ""
		}
		if len(message)+len(sep)+len(part) > manifestDiagnosticLimit-messageEnvelopeReserve {
			break
		}
		message += sep + part
	}
	return message
}

// flattenJoined lists the leaves of err's errors.Join tree; accumulating with
// errors.Join nests one join per failure.
func flattenJoined(err error) []error {
	joined, ok := err.(interface{ Unwrap() []error })
	if !ok {
		return []error{err}
	}
	var leaves []error
	for _, child := range joined.Unwrap() {
		leaves = append(leaves, flattenJoined(child)...)
	}
	return leaves
}

func persistGroupingConfig(ctx context.Context, work *groupingWork) error {
	instruction, version, err := normalize.InstructionFor(normalize.OpGroup)
	if err != nil {
		return err
	}
	obj, err := putNormalizationObject(ctx, work.GroupingRequest, normalize.InstructionFileName, []byte(instruction), "text/plain; charset=utf-8")
	if err != nil {
		return aggregateFailure(ClassificationArtifactTransfer, "s3-upload", "grouping instruction could not be uploaded")
	}
	work.manifest.Instruction = &VersionedObject{Path: obj.Path, SizeBytes: obj.SizeBytes, SHA256: obj.SHA256, Version: version}
	if len(work.Schemas.Final) == 0 {
		return aggregateFailure(reviewer.LaunchFailed, "schema", "normalized review schema is missing")
	}
	obj, err = putNormalizationObject(ctx, work.GroupingRequest, normalize.SchemaObjectName, work.Schemas.Final, "application/json")
	if err != nil {
		return aggregateFailure(ClassificationArtifactTransfer, "s3-upload", "output schema could not be uploaded")
	}
	work.manifest.OutputSchema = &VersionedObject{Path: obj.Path, SizeBytes: obj.SizeBytes, SHA256: obj.SHA256, Version: normalize.SchemaVersion}
	return nil
}

func putNormalizationObject(ctx context.Context, req GroupingRequest, relative string, body []byte, contentType string) (*RetainedObject, error) {
	key, err := artifacts.NormalizationKey(req.RunID, req.NormalizationAttemptID, relative)
	if err != nil {
		return nil, err
	}
	size, sum := artifacts.HashBytes(body)
	if err := req.Store.PutImmutable(ctx, req.Bucket, key, bytes.NewReader(body), size, sum, contentType); err != nil {
		return nil, err
	}
	return &RetainedObject{Path: relative, SizeBytes: size, SHA256: sum}, nil
}

// fidelityWarnings binds each advisory warning to its reviewer instance,
// committed extraction and published group.
func fidelityWarnings(req GroupingRequest, piped normalize.PipelineResult, extractions map[string]LoadedExtraction) (*manifests.FidelityWarnings, error) {
	byID := map[string]normalize.SourceFinding{}
	for _, f := range piped.Findings {
		byID[f.ID] = f
	}
	representative := map[string]string{}
	for _, g := range piped.Groups {
		for _, id := range g.Members {
			representative[id] = g.Representative
		}
	}
	doc := &manifests.FidelityWarnings{SchemaVersion: manifests.FidelityWarningsSchema, RunID: req.RunID, NormalizationAttemptID: req.NormalizationAttemptID, Warnings: []manifests.FidelityWarningRecord{}}
	for _, w := range piped.Warnings {
		f, found := byID[w.FindingID]
		extraction, linked := extractions[manifests.ReviewerKey(f.Provider, f.ReviewerID)]
		if !found || !linked || representative[w.FindingID] == "" {
			return nil, aggregateFailure(reviewer.InvalidOutput, "group", "fidelity warning does not identify a grouped verified finding")
		}
		doc.Warnings = append(doc.Warnings, manifests.FidelityWarningRecord{
			FindingID: w.FindingID, ReviewerID: f.ReviewerID, Provider: f.Provider, ProviderAttemptID: f.Attempt,
			Extraction:          LinkedObject{Path: extraction.ManifestPath, SizeBytes: extraction.ManifestSize, SHA256: extraction.ManifestSHA256},
			GroupRepresentative: representative[w.FindingID],
			Selected:            representative[w.FindingID] == w.FindingID,
			Reason:              w.Reason,
		})
	}
	if err := manifests.ValidateFidelityWarnings(*doc); err != nil {
		return nil, aggregateFailure(reviewer.InvalidOutput, "group", err.Error())
	}
	return doc, nil
}

// commitNormalization uploads the call log, warnings and published review,
// then the manifest last. Advisory warnings never change the outcome.
func commitNormalization(ctx context.Context, work groupingWork, piped normalize.PipelineResult, warnings *manifests.FidelityWarnings, runErr error) NormalizationResult {
	logctx.Phase(ctx, "commit_grouping_evidence", "provider", work.manifest.Agent)
	if work.BeforeCommit != nil {
		if err := work.BeforeCommit(); err != nil {
			return NormalizationResult{AttemptID: work.NormalizationAttemptID, Err: err}
		}
	}
	uploadCtx, cancel := commitContext(ctx)
	defer cancel()
	if piped.Final != nil {
		defer zero(piped.Final.Canonical)
	}
	manifest := work.manifest
	result := NormalizationResult{AttemptID: work.NormalizationAttemptID}
	fail := func(class reviewer.Classification, phase, message string) {
		runErr = reviewer.WithSecondary(runErr, aggregateFailure(class, phase, message))
	}
	if piped.Inspected != nil && artifacts.ValidSHA256(piped.Inspected.SHA256) {
		manifest.RawModelOutputSHA256 = piped.Inspected.SHA256
	}
	if len(piped.LogBytes) > 0 {
		if obj, err := putNormalizationObject(uploadCtx, work.GroupingRequest, normalize.CallLogFileName, piped.LogBytes, "application/json"); err != nil {
			fail(ClassificationArtifactTransfer, "s3-upload", "call log could not be uploaded")
		} else {
			manifest.CallLog = obj
		}
	}
	if runErr == nil {
		switch {
		case piped.Final == nil:
			fail(reviewer.InvalidOutput, "output", "normalized output is missing")
		case manifest.CallLog == nil:
			fail(ClassificationArtifactTransfer, "s3-upload", "grouping call log is missing")
		case warnings == nil:
			fail(reviewer.InvalidOutput, "output", "fidelity warnings are missing")
		}
	}
	if runErr == nil {
		raw, err := json.Marshal(warnings)
		if err == nil {
			var obj *RetainedObject
			if obj, err = putNormalizationObject(uploadCtx, work.GroupingRequest, manifests.NormalizationWarningsName, append(raw, '\n'), "application/json"); err == nil {
				manifest.Warnings = obj
			}
		}
		if err != nil {
			fail(ClassificationArtifactTransfer, "s3-upload", "fidelity warnings could not be uploaded")
		}
	}
	if runErr == nil {
		if obj, err := putNormalizationObject(uploadCtx, work.GroupingRequest, normalize.OutputFileName, piped.Final.Canonical, "application/json"); err != nil {
			fail(ClassificationArtifactTransfer, "s3-upload", "normalized output could not be uploaded")
		} else {
			manifest.NormalizedOutput = obj
			review := piped.Final.Review
			result.Review = &review
			result.Warnings = warnings.Warnings
		}
	}
	class := reviewer.Classify(runErr)
	var classified *reviewer.Error
	if errors.As(runErr, &classified) {
		manifest.NativeExitCode = classified.ExitCode
		manifest.NativeSignal = classified.Signal
		if class == reviewer.CredentialDetected && classified.DiscardedSHA256 != "" {
			manifest.DiscardedNormalizedOutput = &DiscardedObject{SHA256: classified.DiscardedSHA256, Reason: string(class)}
		}
	}
	if class == reviewer.CredentialDetected && manifest.DiscardedNormalizedOutput == nil && piped.Inspected != nil && artifacts.ValidSHA256(piped.Inspected.SHA256) {
		manifest.DiscardedNormalizedOutput = &DiscardedObject{SHA256: piped.Inspected.SHA256, Reason: string(class)}
	}
	if class == reviewer.CredentialDetected && manifest.DiscardedNormalizedOutput == nil {
		class = reviewer.InvalidOutput
		runErr = reviewer.WithSecondary(aggregateFailure(class, "output", "credential-rejected grouping has no discarded output identity"), runErr)
	}
	if class != reviewer.Success {
		manifest.NormalizedOutput, manifest.Warnings = nil, nil
		result.Review, result.Warnings = nil, nil
	}
	completed := work.Now()
	manifest.CompletedAt = completed.Format(time.RFC3339)
	manifest.ElapsedMS = elapsedMS(work.started, completed)
	manifest.Classification = string(class)
	manifest.Outcome = outcomeOf(class)
	manifest.Failure = reviewer.FailureMessage(runErr)
	result.Manifest = manifest
	result.Err = runErr
	raw, err := EncodeNormalization(manifest)
	var key string
	if err == nil {
		key, err = artifacts.NormalizationKey(work.RunID, work.NormalizationAttemptID, "manifest.json")
	}
	size, sum := artifacts.HashBytes(raw)
	if err == nil {
		err = work.Store.PutImmutable(uploadCtx, work.Bucket, key, bytes.NewReader(raw), size, sum, "application/json")
	}
	if err != nil {
		result.Review, result.Warnings = nil, nil
		result.Manifest.Outcome, result.Manifest.Classification = "failed", string(ClassificationArtifactTransfer)
		result.Err = reviewer.WithSecondary(runErr, aggregateFailure(ClassificationArtifactTransfer, "manifest", "normalization manifest could not be uploaded"))
		return result
	}
	result.ManifestSHA256, result.ManifestSize = sum, size
	return result
}
