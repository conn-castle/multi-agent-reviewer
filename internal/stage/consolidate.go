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
	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/logctx"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/telemetry"
)

// ConsolidateRequest is one Consolidate step over the configured reviewer branches.
type ConsolidateRequest struct {
	Agent string
	// BeforeCommit proves hosted native termination after the AL session completes.
	BeforeCommit func() error
	// NativeWork is optional. The caller's context still governs input and commit.
	NativeWork             context.Context
	Store                  artifacts.Store
	Now                    func() time.Time
	Bucket                 string
	RunID                  string
	ConsolidationAttemptID string
	Providers              []ProviderAttemptIdentity
	Schemas                findings.OperationSchemas
	FindingsAgent          findings.Agent
	WorkDir                string
}

type consolidateWork struct {
	ConsolidateRequest
	manifest ConsolidationManifest
	started  time.Time
}

func aggregateFailure(class reviewer.Classification, phase, message string) error {
	return Classified(manifests.ScopeAggregate, class, phase, message)
}

// ExecuteConsolidate verifies provider attempts and every successful native
// review's committed normalization, groups the verified findings and commits the
// v7 consolidation manifest last. A successful native review whose normalization
// is missing, failed or invalid commits a FAILED aggregate: its findings never
// silently disappear. All-native-failure is Skipped (existing policy).
// Failures before the run's model selection is verified are uncommitted.
func ExecuteConsolidate(ctx context.Context, req ConsolidateRequest) ConsolidateResult {
	now := req.Now
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	req.Now = now
	result := ConsolidateResult{AttemptID: req.ConsolidationAttemptID}
	if !artifacts.ValidID(req.RunID) || !artifacts.ValidID(req.ConsolidationAttemptID) || !artifacts.ValidBucket(req.Bucket) {
		result.Err = aggregateFailure(reviewer.InvalidRequest, "request", "consolidation identity is invalid")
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
		slog.InfoContext(ctx, "work_skipped", "operation", "group_findings", "reason", "no_successful_native_reviews", "run_id", req.RunID, "normalization_attempt_id", req.ConsolidationAttemptID)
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
	selection := ConsolidateSelection(run.Manifest)
	model, reasoning := selection.Model, selection.Reasoning
	work := consolidateWork{ConsolidateRequest: req, started: now()}
	work.manifest = ConsolidationManifest{
		Agent:                  selection.Agent,
		SchemaVersion:          consolidationManifestSchema,
		RunID:                  req.RunID,
		ConsolidationAttemptID: req.ConsolidationAttemptID,
		Model:                  model,
		Reasoning:              reasoning,
		StartedAt:              work.started.Format(time.RFC3339),
	}
	if req.Agent != "" && req.Agent != selection.Agent {
		return commitConsolidation(ctx, work, findings.PipelineResult{}, nil, aggregateFailure(reviewer.InvalidRequest, "selection", "scheduled consolidation agent differs from frozen run settings"))
	}
	for _, p := range loaded {
		if err := selectedReviewer(run.Manifest, p.Provider, p.Manifest.ReviewerKey()); err != nil {
			return commitConsolidation(ctx, work, findings.PipelineResult{}, nil, aggregateFailure(reviewer.InvalidRequest, "request", "consolidation provider list does not match the run manifest"))
		}
	}
	diffObj, ok := artifactByPath(run.Manifest.Artifacts, "diff.patch")
	if !ok {
		return commitConsolidation(ctx, work, findings.PipelineResult{}, nil, aggregateFailure(reviewer.InvalidRequest, "diff", "reviewed diff identity is missing"))
	}
	input := ConsolidationInput{
		RunManifest: LinkedObject{Path: "run-manifest.json", SizeBytes: run.Size, SHA256: run.SHA256},
		Diff:        LinkedObject{Path: "diff.patch", SizeBytes: diffObj.SizeBytes, SHA256: diffObj.SHA256},
	}
	for _, p := range loaded {
		entry := manifests.ConsolidationProviderInput{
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
	diff, err := getVerifiedRunBytes(ctx, req.Store, req.Bucket, req.RunID, input.Diff, findings.DiffLimitBytes)
	phase(err)
	if err != nil {
		return commitConsolidation(ctx, work, findings.PipelineResult{}, nil, aggregateFailure(ClassificationArtifactTransfer, "s3-download", "reviewed diff could not be verified"))
	}
	phase = telemetry.Start(ctx, "verify_extractions")
	sources := make([]findings.ProviderSource, 0, len(loaded))
	var sourceFindings []findings.SourceFinding
	normalizations := map[string]LoadedNormalization{}
	var normalizationErr error
	for i, p := range loaded {
		sources = append(sources, providerSource(run.Manifest, p))
		if p.Manifest.Outcome != "success" {
			continue
		}
		normalization, err := LoadNormalization(ctx, req.Store, req.Bucket, run, p, req.ConsolidationAttemptID)
		if err != nil {
			normalizationErr = errors.Join(normalizationErr, err)
			continue
		}
		input.Providers[i].Normalization = &LinkedObject{Path: normalization.ManifestPath, SizeBytes: normalization.ManifestSize, SHA256: normalization.ManifestSHA256}
		normalizations[p.Manifest.ReviewerKey()] = normalization
		sourceFindings = append(sourceFindings, normalization.Findings...)
	}
	phase(normalizationErr)
	if normalizationErr != nil {
		return commitConsolidation(ctx, work, findings.PipelineResult{}, nil, normalizationAggregateFailure(normalizationErr))
	}
	if err := persistConsolidationConfig(ctx, &work); err != nil {
		return commitConsolidation(ctx, work, findings.PipelineResult{}, nil, err)
	}
	piped, runErr := findings.RunConsolidate(ctx, req.FindingsAgent, findings.PipelineWork{
		NativeWork: req.NativeWork, Agent: selection.Agent,
		Model: model, Reasoning: reasoning, Diff: diff, WorkDir: req.WorkDir, Schemas: req.Schemas,
		RunID: req.RunID, ConsolidationAttemptID: req.ConsolidationAttemptID,
	}, sources, sourceFindings)
	var warnings *manifests.FidelityWarnings
	if runErr == nil {
		warnings, runErr = fidelityWarnings(req, piped, normalizations)
	}
	return commitConsolidation(ctx, work, piped, warnings, runErr)
}

// normalizationAggregateFailure names every unusable Normalize result. A credential
// rejection upstream has no aggregate discarded output, so it is reported as
// invalid aggregate input rather than a second credential finding.
func normalizationAggregateFailure(err error) error {
	// Source revalidation can reject bytes before any consolidation model call.
	// An upstream failed normalization still follows the existing aggregate
	// policy below; only a directly inspected source with a hash takes this path.
	var rejected *reviewer.Error
	if errors.As(err, &rejected) && rejected.Classification == reviewer.CredentialDetected && artifacts.ValidSHA256(rejected.DiscardedSHA256) {
		failure := *rejected
		failure.Phase = "group"
		failure.Message = withOtherNormalizationDetail(failure.Message, err, rejected)
		return reviewer.WithSecondary(&failure, err)
	}
	class := ClassificationArtifactTransfer
	var parts []string
	for _, e := range flattenJoined(err) {
		parts = append(parts, normalizationFailurePart(e))
		var loadErr *NormalizationLoadError
		if !errors.As(e, &loadErr) {
			continue
		}
		if loadErr.Reason == NormalizationNotOK {
			if len(parts) == 1 && loadErr.Classification != reviewer.CredentialDetected {
				class = loadErr.Classification
			} else if loadErr.Classification == reviewer.CredentialDetected {
				class = reviewer.InvalidOutput
			}
		}
	}
	return aggregateFailure(class, "extraction", strings.Join(parts, "; "))
}

// normalizationFailurePart renders one joined normalization failure the same way
// the aggregate policy does.
func normalizationFailurePart(e error) string {
	var loadErr *NormalizationLoadError
	if !errors.As(e, &loadErr) {
		return e.Error()
	}
	switch loadErr.Reason {
	case NormalizationMissing:
		return fmt.Sprintf("reviewer %s has no committed normalization; a successful native review is not a review without findings", loadErr.ReviewerKey)
	case NormalizationTransfer:
		return fmt.Sprintf("reviewer %s normalization could not be read from storage", loadErr.ReviewerKey)
	case NormalizationNotOK:
		return fmt.Sprintf("reviewer %s normalization failed (%s)", loadErr.ReviewerKey, loadErr.Classification)
	default:
		return fmt.Sprintf("reviewer %s normalization failed verification: %v", loadErr.ReviewerKey, loadErr.Err)
	}
}

// manifestDiagnosticLimit bounds a rendered consolidation failure message.
// messageEnvelopeReserve leaves room for the provider, phase, and
// classification envelope FailureMessage adds around Message: without it a
// message near the limit falls back to a generic failure that erases the
// credential notice and the named reviewers.
const manifestDiagnosticLimit = 2048
const messageEnvelopeReserve = 128

// withOtherNormalizationDetail appends the failures joined behind a credential
// rejection to the primary message, so the consolidation manifest names every
// affected reviewer instead of only the credential one. A leaf that is the
// rejected error itself is skipped: its message is already primary. A leaf
// that wraps it (the NormalizationLoadError carrying the reviewer key) is still
// rendered, since the primary message alone does not name that reviewer.
// Appends stop at the diagnostic limit minus the envelope reserve so the
// credential message is never crowded out into the generic fallback.
func withOtherNormalizationDetail(message string, err error, rejected *reviewer.Error) string {
	for _, e := range flattenJoined(err) {
		if e == rejected {
			continue
		}
		part := normalizationFailurePart(e)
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

func persistConsolidationConfig(ctx context.Context, work *consolidateWork) error {
	instruction, version, err := findings.InstructionFor(findings.OpConsolidate)
	if err != nil {
		return err
	}
	obj, err := putConsolidationObject(ctx, work.ConsolidateRequest, findings.InstructionFileName, []byte(instruction), "text/plain; charset=utf-8")
	if err != nil {
		return aggregateFailure(ClassificationArtifactTransfer, "s3-upload", "consolidation instruction could not be uploaded")
	}
	work.manifest.Instruction = &VersionedObject{Path: obj.Path, SizeBytes: obj.SizeBytes, SHA256: obj.SHA256, Version: version}
	if len(work.Schemas.Final) == 0 {
		return aggregateFailure(reviewer.LaunchFailed, "schema", "consolidated review schema is missing")
	}
	obj, err = putConsolidationObject(ctx, work.ConsolidateRequest, findings.SchemaObjectName, work.Schemas.Final, "application/json")
	if err != nil {
		return aggregateFailure(ClassificationArtifactTransfer, "s3-upload", "output schema could not be uploaded")
	}
	work.manifest.OutputSchema = &VersionedObject{Path: obj.Path, SizeBytes: obj.SizeBytes, SHA256: obj.SHA256, Version: findings.SchemaVersion}
	return nil
}

func putConsolidationObject(ctx context.Context, req ConsolidateRequest, relative string, body []byte, contentType string) (*RetainedObject, error) {
	key, err := artifacts.ConsolidationKey(req.RunID, req.ConsolidationAttemptID, relative)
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
// committed normalization and published group.
func fidelityWarnings(req ConsolidateRequest, piped findings.PipelineResult, normalizations map[string]LoadedNormalization) (*manifests.FidelityWarnings, error) {
	byID := map[string]findings.SourceFinding{}
	for _, f := range piped.Findings {
		byID[f.ID] = f
	}
	representative := map[string]string{}
	for _, g := range piped.Groups {
		for _, id := range g.Members {
			representative[id] = g.Representative
		}
	}
	doc := &manifests.FidelityWarnings{SchemaVersion: manifests.FidelityWarningsSchema, RunID: req.RunID, ConsolidationAttemptID: req.ConsolidationAttemptID, Warnings: []manifests.FidelityWarningRecord{}}
	for _, w := range piped.Warnings {
		f, found := byID[w.FindingID]
		normalization, linked := normalizations[manifests.ReviewerKey(f.Provider, f.ReviewerID)]
		if !found || !linked || representative[w.FindingID] == "" {
			return nil, aggregateFailure(reviewer.InvalidOutput, "group", "fidelity warning does not identify a grouped verified finding")
		}
		doc.Warnings = append(doc.Warnings, manifests.FidelityWarningRecord{
			FindingID: w.FindingID, ReviewerID: f.ReviewerID, Provider: f.Provider, ProviderAttemptID: f.Attempt,
			Normalization:       LinkedObject{Path: normalization.ManifestPath, SizeBytes: normalization.ManifestSize, SHA256: normalization.ManifestSHA256},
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

// commitConsolidation uploads the call log, warnings and published review,
// then the manifest last. Advisory warnings never change the outcome.
func commitConsolidation(ctx context.Context, work consolidateWork, piped findings.PipelineResult, warnings *manifests.FidelityWarnings, runErr error) ConsolidateResult {
	logctx.Phase(ctx, "commit_grouping_evidence", "provider", work.manifest.Agent)
	if work.BeforeCommit != nil {
		if err := work.BeforeCommit(); err != nil {
			return ConsolidateResult{AttemptID: work.ConsolidationAttemptID, Err: err}
		}
	}
	uploadCtx, cancel := commitContext(ctx)
	defer cancel()
	if piped.Final != nil {
		defer zero(piped.Final.Canonical)
	}
	manifest := work.manifest
	result := ConsolidateResult{AttemptID: work.ConsolidationAttemptID}
	fail := func(class reviewer.Classification, phase, message string) {
		runErr = reviewer.WithSecondary(runErr, aggregateFailure(class, phase, message))
	}
	if piped.Inspected != nil && artifacts.ValidSHA256(piped.Inspected.SHA256) {
		manifest.RawModelOutputSHA256 = piped.Inspected.SHA256
	}
	if len(piped.LogBytes) > 0 {
		if obj, err := putConsolidationObject(uploadCtx, work.ConsolidateRequest, findings.CallLogFileName, piped.LogBytes, "application/json"); err != nil {
			fail(ClassificationArtifactTransfer, "s3-upload", "call log could not be uploaded")
		} else {
			manifest.CallLog = obj
		}
	}
	if runErr == nil {
		switch {
		case piped.Final == nil:
			fail(reviewer.InvalidOutput, "output", "consolidated output is missing")
		case manifest.CallLog == nil:
			fail(ClassificationArtifactTransfer, "s3-upload", "consolidation call log is missing")
		case warnings == nil:
			fail(reviewer.InvalidOutput, "output", "fidelity warnings are missing")
		}
	}
	if runErr == nil {
		raw, err := json.Marshal(warnings)
		if err == nil {
			var obj *RetainedObject
			if obj, err = putConsolidationObject(uploadCtx, work.ConsolidateRequest, manifests.ConsolidationWarningsName, append(raw, '\n'), "application/json"); err == nil {
				manifest.Warnings = obj
			}
		}
		if err != nil {
			fail(ClassificationArtifactTransfer, "s3-upload", "fidelity warnings could not be uploaded")
		}
	}
	if runErr == nil {
		if obj, err := putConsolidationObject(uploadCtx, work.ConsolidateRequest, findings.OutputFileName, piped.Final.Canonical, "application/json"); err != nil {
			fail(ClassificationArtifactTransfer, "s3-upload", "consolidated output could not be uploaded")
		} else {
			manifest.ConsolidatedOutput = obj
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
			manifest.DiscardedConsolidatedOutput = &DiscardedObject{SHA256: classified.DiscardedSHA256, Reason: string(class)}
		}
	}
	if class == reviewer.CredentialDetected && manifest.DiscardedConsolidatedOutput == nil && piped.Inspected != nil && artifacts.ValidSHA256(piped.Inspected.SHA256) {
		manifest.DiscardedConsolidatedOutput = &DiscardedObject{SHA256: piped.Inspected.SHA256, Reason: string(class)}
	}
	if class == reviewer.CredentialDetected && manifest.DiscardedConsolidatedOutput == nil {
		class = reviewer.InvalidOutput
		runErr = reviewer.WithSecondary(aggregateFailure(class, "output", "credential-rejected consolidation has no discarded output identity"), runErr)
	}
	if class != reviewer.Success {
		manifest.ConsolidatedOutput, manifest.Warnings = nil, nil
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
	raw, err := EncodeConsolidation(manifest)
	var key string
	if err == nil {
		key, err = artifacts.ConsolidationKey(work.RunID, work.ConsolidationAttemptID, "manifest.json")
	}
	size, sum := artifacts.HashBytes(raw)
	if err == nil {
		err = work.Store.PutImmutable(uploadCtx, work.Bucket, key, bytes.NewReader(raw), size, sum, "application/json")
	}
	if err != nil {
		result.Review, result.Warnings = nil, nil
		result.Manifest.Outcome, result.Manifest.Classification = "failed", string(ClassificationArtifactTransfer)
		result.Err = reviewer.WithSecondary(runErr, aggregateFailure(ClassificationArtifactTransfer, "manifest", "consolidation manifest could not be uploaded"))
		return result
	}
	result.ManifestSHA256, result.ManifestSize = sum, size
	return result
}
