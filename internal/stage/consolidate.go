package stage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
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
	Capture                *reviewer.StepCapture
	WorkDir                string
}

type consolidateWork struct {
	ConsolidateRequest
	manifest ConsolidationManifest
	started  time.Time
	retained manifests.ConsolidateResult
}

func aggregateFailure(class reviewer.Classification, phase, message string) error {
	return Classified(manifests.ScopeAggregate, class, phase, message)
}

// ExecuteConsolidate verifies provider attempts and every successful native
// review's committed normalization, groups the verified findings and commits the
// Consolidate result. A successful native review whose normalization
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
		result.Err = aggregateFailure(reviewer.InvalidRequest, "request", "the Consolidate request has an invalid run or attempt ID")
		return result
	}
	phase := telemetry.Start(ctx, "download_provider_results")
	loaded, err := LoadProviderAttempts(ctx, req.Store, req.Bucket, req.RunID, req.Providers)
	phase(err)
	if err != nil {
		result.Err = reviewer.WithSecondary(aggregateFailure(ClassificationArtifactTransfer, "s3-download", "MAR could not verify the reviewers' saved results"), err)
		return result
	}
	if AllProvidersFailed(loaded) {
		slog.InfoContext(ctx, "work_skipped", "operation", "consolidate_findings", "reason", "no_successful_native_reviews", "run_id", req.RunID, "normalization_attempt_id", req.ConsolidationAttemptID)
		result.Skipped = true
		return result
	}
	phase = telemetry.Start(ctx, "download_run_manifest")
	run, err := LoadPreparedRun(ctx, req.Store, req.Bucket, req.RunID)
	phase(err)
	if err != nil {
		result.Err = reviewer.WithSecondary(aggregateFailure(ClassificationArtifactTransfer, "s3-download", "MAR could not verify this run's saved record"), err)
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
		return commitConsolidation(ctx, work, findings.PipelineResult{}, nil, aggregateFailure(reviewer.InvalidRequest, "selection", "Consolidate was started for a provider that does not match the settings saved for this run"))
	}
	for _, p := range loaded {
		if err := ValidateReviewerSelection(run.Manifest, p.Provider, p.Manifest.ReviewerKey()); err != nil {
			return commitConsolidation(ctx, work, findings.PipelineResult{}, nil, aggregateFailure(reviewer.InvalidRequest, "request", "the reviewers sent to Consolidate do not match the settings saved for this run"))
		}
	}
	diffObj, ok := artifactByPath(run.Manifest.Artifacts, "diff.patch")
	if !ok {
		return commitConsolidation(ctx, work, findings.PipelineResult{}, nil, aggregateFailure(reviewer.InvalidRequest, "diff", "this run's saved record does not include the code changes"))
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
	// LoadPreparedRun verified the diff embedded in the Prepare result.
	diff := run.diff
	phase = telemetry.Start(ctx, "verify_normalize_results")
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
	if err := freezeConsolidationConfig(&work); err != nil {
		return commitConsolidation(ctx, work, findings.PipelineResult{}, nil, err)
	}
	phase = telemetry.Start(ctx, "consolidate_findings")
	piped, runErr := findings.RunConsolidate(ctx, req.FindingsAgent, findings.PipelineWork{
		NativeWork: req.NativeWork, Agent: selection.Agent,
		Model: model, Reasoning: reasoning, Diff: diff, WorkDir: req.WorkDir, Schemas: req.Schemas,
		RunID: req.RunID, ConsolidationAttemptID: req.ConsolidationAttemptID,
	}, sources, sourceFindings)
	phase(runErr)
	var warnings *manifests.FidelityWarnings
	if runErr == nil {
		warnings, runErr = fidelityWarnings(req, piped, normalizations)
	}
	return commitConsolidation(ctx, work, piped, warnings, runErr)
}

// ConsolidateOutcome names the failing agent only when Consolidate could run.
// A missing Normalize result blocks it and can supply its classification. A
// credential or S3 failure keeps its own advice: Normalize may have succeeded.
func ConsolidateOutcome(m ConsolidationManifest) (agent, text string) {
	text = reviewer.OutcomeText(m.Classification)
	if m.Outcome != "failed" {
		return "", text
	}
	if m.Input != nil && slices.ContainsFunc(m.Input.Providers, func(p manifests.ConsolidationProviderInput) bool {
		return p.NativeOutput != nil && p.Normalization == nil
	}) {
		if m.Classification != string(reviewer.CredentialDetected) && m.Classification != string(ClassificationArtifactTransfer) {
			text = "could not run because Normalize did not produce a usable result for every review — resolve the Normalize failure first"
		}
		return "", text
	}
	return m.Agent, text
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
		failure.Phase = "consolidate"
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
	return aggregateFailure(class, "normalize", strings.Join(parts, "; "))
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
		return fmt.Sprintf("reviewer %s: Normalize did not save a result", loadErr.ReviewerKey)
	case NormalizationTransfer:
		return fmt.Sprintf("reviewer %s: MAR could not read the Normalize result from S3", loadErr.ReviewerKey)
	case NormalizationNotOK:
		return fmt.Sprintf("reviewer %s: %v", loadErr.ReviewerKey, loadErr.Err)
	default:
		return fmt.Sprintf("reviewer %s: the Normalize result could not be verified: %v", loadErr.ReviewerKey, loadErr.Err)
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

func freezeConsolidationConfig(work *consolidateWork) error {
	instruction, version, err := findings.InstructionFor(findings.OpConsolidate)
	if err != nil {
		return err
	}
	work.retained.Instruction = []byte(instruction)
	work.manifest.Instruction = versionedObject(findings.InstructionFileName, version, work.retained.Instruction)
	if len(work.Schemas.Final) == 0 {
		return aggregateFailure(reviewer.LaunchFailed, "schema", "a required MAR schema file is missing; check the MAR worker image")
	}
	work.retained.OutputSchema = work.Schemas.Final
	work.manifest.OutputSchema = versionedObject(findings.SchemaObjectName, findings.SchemaVersion, work.retained.OutputSchema)
	return nil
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
			return nil, aggregateFailure(reviewer.InvalidOutput, "consolidate", "fidelity warning does not identify a grouped verified finding")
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
		return nil, aggregateFailure(reviewer.InvalidOutput, "consolidate", err.Error())
	}
	return doc, nil
}

// commitConsolidation writes one result after native work and capture drain.
func commitConsolidation(ctx context.Context, work consolidateWork, piped findings.PipelineResult, warnings *manifests.FidelityWarnings, runErr error) ConsolidateResult {
	logctx.Phase(ctx, "commit_consolidate_evidence", "provider", work.manifest.Agent)
	capture := work.Capture.Finish(runErr)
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
	doc := work.retained
	path := manifests.ConsolidateResultPath(work.ConsolidationAttemptID)
	doc.Capture = capture
	if len(piped.LogBytes) > 0 {
		doc.CallLog = piped.LogBytes
		manifest.CallLog = retainedObject(findings.CallLogFileName, doc.CallLog)
	}
	if runErr == nil {
		switch {
		case piped.Final == nil:
			fail(reviewer.InvalidOutput, "output", "Consolidate did not return a review")
		case manifest.CallLog == nil:
			fail(ClassificationArtifactTransfer, "s3-upload", "MAR could not save the Consolidate logs")
		case warnings == nil:
			fail(reviewer.InvalidOutput, "output", "Consolidate did not return its fidelity warnings")
		}
	}
	if runErr == nil {
		raw, err := json.Marshal(warnings)
		if err != nil {
			fail(reviewer.InvalidOutput, "output", "MAR could not save the fidelity warnings")
		} else {
			doc.Warnings = append(raw, '\n')
			manifest.Warnings = retainedObject(manifests.ConsolidationWarningsName, doc.Warnings)
			doc.Output = piped.Final.Canonical
			manifest.ConsolidatedOutput = retainedObject(findings.OutputFileName, doc.Output)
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
		runErr = reviewer.WithSecondary(aggregateFailure(class, "output", "MAR discarded the Consolidate output because it appeared to contain a credential, but could not record which output it discarded"), runErr)
	}
	if class != reviewer.Success {
		manifest.ConsolidatedOutput, manifest.Warnings = nil, nil
		doc.Output, doc.Warnings = nil, nil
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
	doc.Manifest, doc.Measurements = manifest, telemetry.FinishMeasurements(ctx)
	raw, err := doc.EncodeCommit(uploadCtx)
	result.Manifest = doc.Manifest
	if err == nil {
		result.ManifestSize, result.ManifestSHA256, err = putFindingsResult(uploadCtx, work.Store, work.Bucket, work.RunID, path, raw)
	}
	if err != nil {
		result.Review, result.Warnings = nil, nil
		result.Manifest.ConsolidatedOutput, result.Manifest.Warnings = nil, nil
		result.Manifest.Outcome, result.Manifest.Classification = "failed", string(ClassificationArtifactTransfer)
		result.Err = reviewer.WithSecondary(runErr, &reviewer.Error{Provider: manifests.ScopeAggregate, Classification: ClassificationArtifactTransfer, Phase: "result", Message: "MAR could not save the Consolidate result; check S3 access", Cause: err})
	}
	return result
}
