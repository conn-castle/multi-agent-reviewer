package stage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/agentoutput"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/containerrun"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

// ExtractionIdentity names one per-source extraction. Every field comes from
// the trusted workflow request, never from model output.
type ExtractionIdentity struct {
	RunID                  string
	ReviewerID             string
	Provider               string
	ProviderAttemptID      string
	NormalizationAttemptID string
}

func (id ExtractionIdentity) ReviewerKey() string {
	return manifests.ReviewerKey(id.Provider, id.ReviewerID)
}

func (id ExtractionIdentity) Validate() error {
	if !artifacts.ValidID(id.RunID) || !artifacts.ValidID(id.ProviderAttemptID) || !artifacts.ValidID(id.NormalizationAttemptID) || !manifests.ValidReviewerKey(id.Provider, id.ReviewerID) {
		return fmt.Errorf("extraction identity is invalid")
	}
	return nil
}

func (id ExtractionIdentity) path(name string) string {
	return manifests.ExtractionPath(id.ReviewerKey(), id.NormalizationAttemptID, name)
}

// ExtractionWork is the verified input of one extraction. Only
// PrepareExtraction builds it; Input is nil when verification failed.
type ExtractionWork struct {
	Identity  ExtractionIdentity
	Bucket    string
	Agent     string
	Model     string
	Reasoning string
	Input     *manifests.ExtractionInput
	Source    normalize.ProviderSource
}

// SynthesisSelection returns frozen normalization settings, or the explicit
// fixture/canary default when the run has no account-settings snapshot.
func SynthesisSelection(run prepare.Manifest) (string, string) {
	if run.Settings != nil {
		return run.Settings.Settings.NormalizationSelection().Model, run.Settings.Settings.NormalizationSelection().Reasoning
	}
	selection := containerrun.Defaults[reviewer.Codex]
	return selection.Model, selection.Reasoning
}

func NormalizationSelection(run prepare.Manifest) reviewsettings.AgentSelection {
	if run.Settings != nil {
		return run.Settings.Settings.NormalizationSelection()
	}
	model, reasoning := SynthesisSelection(run)
	return reviewsettings.AgentSelection{Agent: reviewer.Codex, Selection: reviewsettings.Selection{Model: model, Reasoning: reasoning}}
}

func CombinationSelection(run prepare.Manifest) reviewsettings.AgentSelection {
	if run.Settings != nil {
		return run.Settings.Settings.CombinationSelection()
	}
	model, reasoning := SynthesisSelection(run)
	return reviewsettings.AgentSelection{Agent: reviewer.Codex, Selection: reviewsettings.Selection{Model: model, Reasoning: reasoning}}
}

func extractionFailure(class reviewer.Classification, phase, message string) error {
	return Classified(manifests.ScopeExtraction, class, phase, message)
}

// PrepareExtraction verifies the run snapshot, reviewer selection, provider
// completion and immutable native source. On failure it returns the partial
// work with a classified error so the caller can commit a failed manifest.
func PrepareExtraction(ctx context.Context, store artifacts.Store, bucket string, id ExtractionIdentity) (ExtractionWork, error) {
	work := ExtractionWork{Identity: id, Bucket: bucket}
	if id.Validate() != nil || !artifacts.ValidBucket(bucket) {
		return work, extractionFailure(reviewer.InvalidRequest, "request", "extraction identity is invalid")
	}
	run, err := LoadRunManifest(ctx, store, bucket, id.RunID)
	if err != nil {
		return work, extractionFailure(ClassificationArtifactTransfer, "s3-download", "run manifest could not be verified")
	}
	if err := selectedReviewer(run.Manifest, id.Provider, id.ReviewerKey()); err != nil {
		return work, err
	}
	selection := NormalizationSelection(run.Manifest)
	work.Agent, work.Model, work.Reasoning = selection.Agent, selection.Model, selection.Reasoning
	loaded, err := LoadProviderAttempts(ctx, store, bucket, id.RunID, []ProviderAttemptIdentity{{ReviewerID: id.ReviewerID, Provider: id.Provider, AttemptID: id.ProviderAttemptID}})
	if err != nil {
		// A missing provider manifest or native source is named; any other
		// failure (denied, unreadable, corrupt) keeps the general sentence.
		message := "provider completion or native source could not be verified"
		if errors.Is(err, ErrMissing) {
			message = failure.Message(err)
		}
		return work, extractionFailure(ClassificationArtifactTransfer, "s3-download", message)
	}
	provider := loaded[0]
	// The request may name a provider-keyed reviewer by its provider-name
	// alias. LoadProviderAttempts matched the reviewer key; from here on the
	// verified provider manifest is the single source of the reviewer identity.
	work.Identity.ReviewerID = provider.Manifest.ReviewerID
	if provider.Manifest.Outcome != "success" || len(provider.NativeBody) == 0 {
		return work, extractionFailure(reviewer.InvalidRequest, "request", "native review did not succeed; there is no source to extract")
	}
	if provider.Manifest.Input.RunManifestSHA256 != run.SHA256 || provider.Manifest.Input.RunManifestSizeBytes != run.Size {
		return work, extractionFailure(reviewer.InvalidRequest, "request", "provider attempt is not linked to the run manifest")
	}
	input := extractionInput(run, provider)
	work.Input = &input
	work.Source = providerSource(run.Manifest, provider)
	return work, nil
}

func selectedReviewer(run prepare.Manifest, provider, key string) error {
	if !slices.Contains(run.ReviewerIDs(), key) {
		return extractionFailure(reviewer.InvalidRequest, "request", "reviewer is not selected by the run manifest")
	}
	if run.Settings != nil {
		if item, ok := run.Settings.Settings.FindInstance(key); !ok || item.Provider != provider {
			return extractionFailure(reviewer.InvalidRequest, "request", "reviewer provider differs from frozen run settings")
		}
	}
	return nil
}

func extractionInput(run LoadedRun, provider LoadedProviderAttempt) manifests.ExtractionInput {
	return manifests.ExtractionInput{
		RunManifest:     LinkedObject{Path: "run-manifest.json", SizeBytes: run.Size, SHA256: run.SHA256},
		ProviderAttempt: LinkedObject{Path: provider.ManifestPath, SizeBytes: provider.ManifestSize, SHA256: provider.ManifestSHA256},
		Source:          nativeIdentity(provider),
	}
}

func nativeIdentity(provider LoadedProviderAttempt) LinkedObject {
	return LinkedObject{
		Path:      manifests.ProviderOutputPath(provider.Provider, provider.AttemptID),
		SizeBytes: provider.Manifest.NativeOutput.SizeBytes,
		SHA256:    provider.Manifest.NativeOutput.SHA256,
	}
}

// providerSource describes one provider attempt for composition. Its model
// selection comes from run.AttemptSelection, so an attempt that failed before
// resolving its settings shows the run's configured selection, not a guess.
func providerSource(run prepare.Manifest, item LoadedProviderAttempt) normalize.ProviderSource {
	model, reasoning, intensity := run.AttemptSelection(item.Manifest)
	return normalize.ProviderSource{
		ReviewerID:      item.Manifest.ReviewerID,
		Label:           run.AttemptLabel(item.Manifest),
		Reasoning:       reasoning,
		ReviewIntensity: intensity,
		Model:           model,
		Attempt:         item.Manifest.ProviderAttemptID,
		Provider:        item.Provider,
		Classification:  item.Manifest.Classification,
		Failure:         item.Manifest.Failure,
		Body:            item.NativeBody,
	}
}

// ExtractionCommit is one extraction completion write.
type ExtractionCommit struct {
	Store             artifacts.Store
	Now               func() time.Time
	Work              ExtractionWork
	Started           time.Time
	Result            normalize.PipelineResult
	ContainerExitCode *int
	RunErr            error
}

// ExtractionResult is a committed extraction identity or an uncommitted failure.
type ExtractionResult struct {
	Identity       ExtractionIdentity
	Status         manifests.ExtractionStatus
	Manifest       manifests.ExtractionAttempt
	ManifestPath   string
	ManifestSHA256 string
	ManifestSize   int64
	Findings       []normalize.SourceFinding
	Err            error
}

// ExtractionCommitted reports whether a manifest (of either outcome) is durable.
func ExtractionCommitted(r ExtractionResult) bool {
	return r.ManifestSHA256 != "" && r.ManifestSize > 0
}

// CommitExtraction uploads the instruction, call log and verified extraction
// document, then writes the manifest last. Only a committed success manifest
// whose document revalidates against the source is recorded.
func CommitExtraction(ctx context.Context, req ExtractionCommit) ExtractionResult {
	work, id := req.Work, req.Work.Identity
	result := ExtractionResult{Identity: id, Status: manifests.ExtractionFailed}
	if id.Validate() != nil || !artifacts.ValidBucket(work.Bucket) {
		result.Err = extractionFailure(reviewer.InvalidRequest, "request", "extraction identity is invalid")
		return result
	}
	result.ManifestPath = manifests.ExtractionAttemptPath(id.ReviewerKey(), id.NormalizationAttemptID)
	completed := time.Now().UTC()
	if req.Now != nil {
		completed = req.Now()
	}
	uploadCtx, cancel := commitContext(ctx)
	defer cancel()
	piped := req.Result
	runErr := req.RunErr
	manifest := newExtractionManifest(work, req.Started)
	manifest.ContainerExitCode = req.ContainerExitCode
	fail := func(class reviewer.Classification, phase, message string) {
		runErr = reviewer.WithSecondary(runErr, extractionFailure(class, phase, message))
	}
	if work.Input != nil {
		instruction, version, err := normalize.InstructionFor(normalize.OpExtract)
		if err != nil {
			fail(reviewer.InvalidRequest, "instruction", "extraction instruction is unavailable")
		} else if obj, err := putExtractionObject(uploadCtx, req.Store, work, manifests.ExtractionInstructionName, []byte(instruction), "text/plain; charset=utf-8"); err != nil {
			fail(ClassificationArtifactTransfer, "s3-upload", "extraction instruction could not be uploaded")
		} else {
			manifest.Instruction = &VersionedObject{Path: obj.Path, SizeBytes: obj.SizeBytes, SHA256: obj.SHA256, Version: version}
		}
	}
	if len(piped.LogBytes) > 0 {
		if obj, err := putExtractionObject(uploadCtx, req.Store, work, manifests.ExtractionCallLogName, piped.LogBytes, "application/json"); err != nil {
			fail(ClassificationArtifactTransfer, "s3-upload", "extraction call log could not be uploaded")
		} else {
			manifest.CallLog = obj
		}
	}
	if len(piped.Log) > 0 && piped.Log[len(piped.Log)-1].ExecutionEvidence != nil {
		// Evidence writers reference full object keys; manifests are run-relative.
		evidence := *piped.Log[len(piped.Log)-1].ExecutionEvidence
		evidence.Path = strings.TrimPrefix(evidence.Path, artifacts.RunPrefix(id.RunID)+"/")
		if !strings.HasPrefix(evidence.Path, id.path("evidence/")) {
			fail(ClassificationArtifactTransfer, "evidence", "execution evidence is outside the extraction prefix")
		} else {
			manifest.ExecutionEvidence = &evidence
		}
	}
	if runErr == nil {
		switch {
		case work.Input == nil:
			fail(reviewer.InvalidRequest, "request", "extraction input was not verified")
		case manifest.CallLog == nil || manifest.ExecutionEvidence == nil:
			fail(ClassificationArtifactTransfer, "evidence", "extraction call log or execution evidence is missing")
		case len(piped.Extraction) == 0:
			fail(reviewer.InvalidOutput, "output", "extraction document is missing")
		case reviewer.ContainsCredential(piped.Extraction):
			_, sum := artifacts.HashBytes(piped.Extraction)
			runErr = &reviewer.Error{Provider: manifests.ScopeExtraction, Classification: reviewer.CredentialDetected, Phase: "output", Message: "extraction document withheld for credential safety", DiscardedSHA256: sum}
		default:
			findings, err := normalize.ValidateExtraction(work.Source, piped.Extraction)
			if err != nil {
				runErr = err
			} else if obj, err := putExtractionObject(uploadCtx, req.Store, work, manifests.ExtractionOutputName, piped.Extraction, "application/json"); err != nil {
				fail(ClassificationArtifactTransfer, "s3-upload", "extraction document could not be uploaded")
			} else {
				manifest.ExtractionOutput = obj
				result.Findings = findings
			}
		}
	}
	class := reviewer.Classify(runErr)
	var classified *reviewer.Error
	if errors.As(runErr, &classified) {
		manifest.NativeExitCode = classified.ExitCode
		manifest.NativeSignal = classified.Signal
		if class == reviewer.CredentialDetected && classified.DiscardedSHA256 != "" {
			manifest.DiscardedExtraction = &DiscardedObject{SHA256: classified.DiscardedSHA256, Reason: string(class)}
		}
	}
	if class == reviewer.CredentialDetected && manifest.DiscardedExtraction == nil && piped.Inspected != nil && artifacts.ValidSHA256(piped.Inspected.SHA256) {
		manifest.DiscardedExtraction = &DiscardedObject{SHA256: piped.Inspected.SHA256, Reason: string(class)}
	}
	if class == reviewer.CredentialDetected && manifest.DiscardedExtraction == nil {
		class = reviewer.InvalidOutput
		runErr = reviewer.WithSecondary(extractionFailure(class, "output", "credential-rejected extraction has no discarded output identity"), runErr)
	}
	if class != reviewer.Success {
		manifest.ExtractionOutput = nil
		result.Findings = nil
	}
	manifest.CompletedAt = completed.Format(time.RFC3339)
	manifest.ElapsedMS = elapsedMS(req.Started, completed)
	manifest.Classification = string(class)
	manifest.Outcome = outcomeOf(class)
	manifest.Failure = reviewer.FailureMessage(runErr)
	return writeExtractionManifest(uploadCtx, req.Store, work.Bucket, result, manifest, runErr)
}

func newExtractionManifest(work ExtractionWork, started time.Time) manifests.ExtractionAttempt {
	id := work.Identity
	m := manifests.ExtractionAttempt{
		SchemaVersion:          manifests.ExtractionAttemptSchema,
		RunID:                  id.RunID,
		ReviewerID:             id.ReviewerID,
		Provider:               id.Provider,
		ProviderAttemptID:      id.ProviderAttemptID,
		NormalizationAttemptID: id.NormalizationAttemptID,
		Input:                  work.Input,
		StartedAt:              started.UTC().Format(time.RFC3339),
	}
	if work.Model != "" && work.Reasoning != "" {
		m.Agent = work.Agent
		m.Model, m.Reasoning = work.Model, work.Reasoning
	}
	return m
}

func putExtractionObject(ctx context.Context, store artifacts.Store, work ExtractionWork, name string, body []byte, contentType string) (*RetainedObject, error) {
	id := work.Identity
	key, err := artifacts.ExtractionKey(id.RunID, id.ReviewerKey(), id.NormalizationAttemptID, name)
	if err != nil {
		return nil, err
	}
	size, sum := artifacts.HashBytes(body)
	if err := store.PutImmutable(ctx, work.Bucket, key, bytes.NewReader(body), size, sum, contentType); err != nil {
		return nil, err
	}
	return &RetainedObject{Path: name, SizeBytes: size, SHA256: sum}, nil
}

func writeExtractionManifest(ctx context.Context, store artifacts.Store, bucket string, result ExtractionResult, manifest manifests.ExtractionAttempt, runErr error) ExtractionResult {
	id := result.Identity
	result.Manifest = manifest
	result.Err = runErr
	raw, err := json.MarshalIndent(manifest, "", "  ")
	if err == nil {
		raw = append(raw, '\n')
		_, err = manifests.DecodeExtractionAttempt(raw)
	}
	if err != nil {
		result.Findings = nil
		result.Err = reviewer.WithSecondary(runErr, extractionFailure(ClassificationArtifactTransfer, "manifest", "extraction manifest is invalid: "+err.Error()))
		return result
	}
	key, err := artifacts.ExtractionKey(id.RunID, id.ReviewerKey(), id.NormalizationAttemptID, "manifest.json")
	size, sum := artifacts.HashBytes(raw)
	if err == nil {
		err = store.PutImmutable(ctx, bucket, key, bytes.NewReader(raw), size, sum, "application/json")
	}
	if err != nil {
		result.Findings = nil
		result.Err = reviewer.WithSecondary(runErr, extractionFailure(ClassificationArtifactTransfer, "manifest", "extraction manifest could not be uploaded"))
		return result
	}
	result.ManifestSHA256, result.ManifestSize = sum, size
	if manifest.Outcome == "success" {
		result.Status = manifests.ExtractionRecorded
	}
	return result
}

// ExtractionLaunchFailure is a caught orchestration failure of an extraction
// task that never committed its own manifest.
type ExtractionLaunchFailure struct {
	Identity     ExtractionIdentity
	Bucket       string
	ExecutionARN string
	TaskARN      string
	Error        string
	Cause        string
}

// RecordExtractionLaunchFailure retains orchestration launch evidence and a
// failed extraction manifest (evidence first, manifest last). It never feeds
// the native-provider reconciler. An existing committed manifest is canonical
// and returned unchanged.
func RecordExtractionLaunchFailure(ctx context.Context, store artifacts.Store, now func() time.Time, f ExtractionLaunchFailure) (ExtractionResult, error) {
	id := f.Identity
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	if id.Validate() != nil || !artifacts.ValidBucket(f.Bucket) {
		return ExtractionResult{}, extractionFailure(reviewer.InvalidRequest, "request", "extraction identity is invalid")
	}
	manifestKey, _ := artifacts.ExtractionKey(id.RunID, id.ReviewerKey(), id.NormalizationAttemptID, "manifest.json")
	// Absence is the normal case here, so probe before reading: under a
	// conditioned ListBucket an absent key reads as 403, which would log a
	// misleading access failure. Without a probe only a not-found read proves
	// absence; a denied probe or read never does.
	found, probed, err := artifacts.ProbeExists(ctx, store, f.Bucket, manifestKey)
	var existing bytes.Buffer
	var size int64
	var sum string
	if err == nil && (found || !probed) {
		size, sum, err = store.GetExact(ctx, f.Bucket, manifestKey, &existing, artifacts.MaxManifestBytes)
		if found = !artifacts.IsNotFound(err); !found {
			err = nil
		}
	}
	if err != nil {
		return ExtractionResult{}, &reviewer.Error{Provider: manifests.ScopeExtraction, Classification: ClassificationArtifactTransfer, Phase: "s3-download", Message: "extraction manifest existence check failed", Cause: err}
	}
	if found {
		m, decodeErr := manifests.DecodeExtractionAttempt(existing.Bytes())
		if decodeErr != nil || !sameExtractionIdentity(m, id) {
			return ExtractionResult{}, extractionFailure(reviewer.InvalidOutput, "manifest", "existing extraction manifest is invalid")
		}
		status := manifests.ExtractionFailed
		if m.Outcome == "success" {
			status = manifests.ExtractionRecorded
		}
		id.ReviewerID = m.ReviewerID
		return ExtractionResult{Identity: id, Status: status, Manifest: m, ManifestPath: manifests.ExtractionAttemptPath(id.ReviewerKey(), id.NormalizationAttemptID), ManifestSHA256: sum, ManifestSize: size}, nil
	}
	work, err := PrepareExtraction(ctx, store, f.Bucket, id)
	if err != nil {
		return ExtractionResult{}, err
	}
	id = work.Identity
	recorded := now()
	evidence := manifests.ExtractionLaunchEvidence{
		SchemaVersion: manifests.ExtractionLaunchEvidenceSchema, RecordedAt: recorded.UTC().Format(time.RFC3339Nano),
		RunID: id.RunID, ReviewerID: id.ReviewerID, Provider: id.Provider, ProviderAttemptID: id.ProviderAttemptID, NormalizationAttemptID: id.NormalizationAttemptID,
		ExecutionARN: f.ExecutionARN, TaskARN: f.TaskARN, Error: f.Error, Cause: artifacts.ScreenTaskCause(f.Cause),
	}
	if !manifests.SafeLaunchCause(evidence.Cause) || (evidence.Cause == "" && f.Cause != "") {
		evidence.Cause, evidence.CauseWithheld = "", true
	}
	if err := manifests.ValidateExtractionLaunchEvidence(evidence); err != nil {
		return ExtractionResult{}, extractionFailure(reviewer.InvalidRequest, "launch", "extraction launch failure details are invalid")
	}
	raw, err := json.Marshal(evidence)
	if err != nil {
		return ExtractionResult{}, extractionFailure(reviewer.InvalidRequest, "launch", "extraction launch evidence could not be encoded")
	}
	uploadCtx, cancel := commitContext(ctx)
	defer cancel()
	obj, err := putExtractionObject(uploadCtx, store, work, manifests.ExtractionLaunchEvidenceName, raw, "application/json")
	if err != nil {
		return ExtractionResult{}, extractionFailure(ClassificationArtifactTransfer, "s3-upload", "extraction launch evidence could not be uploaded")
	}
	manifest := newExtractionManifest(work, recorded)
	manifest.RecordedBy = "orchestration"
	manifest.LaunchEvidence = &LinkedObject{Path: id.path(obj.Path), SizeBytes: obj.SizeBytes, SHA256: obj.SHA256}
	manifest.CompletedAt = manifest.StartedAt
	manifest.Outcome = "failed"
	classification := reviewer.LaunchFailed
	if f.Error == "States.Timeout" {
		classification = reviewer.TimedOut
	}
	manifest.Classification = string(classification)
	manifest.Failure = "extraction task ended without committing a manifest; inspect retained launch evidence"
	result := writeExtractionManifest(uploadCtx, store, f.Bucket, ExtractionResult{Identity: id, Status: manifests.ExtractionFailed, ManifestPath: manifests.ExtractionAttemptPath(id.ReviewerKey(), id.NormalizationAttemptID)}, manifest, nil)
	if !ExtractionCommitted(result) {
		return result, result.Err
	}
	result.Err = extractionFailure(classification, "orchestration", manifest.Failure)
	return result, nil
}

// sameExtractionIdentity compares reviewers by key, so a provider-name alias
// for a provider-keyed reviewer matches; distinct instances never do.
func sameExtractionIdentity(m manifests.ExtractionAttempt, id ExtractionIdentity) bool {
	return m.RunID == id.RunID && m.Provider == id.Provider && m.ReviewerKey() == id.ReviewerKey() &&
		m.ProviderAttemptID == id.ProviderAttemptID && m.NormalizationAttemptID == id.NormalizationAttemptID
}

// LoadedExtraction is a strictly revalidated committed successful extraction.
type LoadedExtraction struct {
	Identity       ExtractionIdentity
	Manifest       manifests.ExtractionAttempt
	ManifestPath   string
	ManifestSize   int64
	ManifestSHA256 string
	Findings       []normalize.SourceFinding
}

// Extraction load failure reasons. Missing output is never zero findings.
const (
	ExtractionMissing = "missing"
	ExtractionNotOK   = "failed"
	ExtractionInvalid = "invalid"
	// ExtractionTransfer is a storage failure (S3 service error, denial or
	// timeout) while reading a record: it says nothing about the record's
	// validity, so a reader may retry. Authoritative absence of the manifest
	// is ExtractionMissing; a missing or mismatched linked object is invalid.
	ExtractionTransfer = "transfer"
)

// storageFailed reports whether err is a storage read failure rather than a
// verdict on the stored bytes: an S3 service failure that is neither an
// authoritative not-found nor a proven absence, or an expired deadline.
func storageFailed(err error) bool {
	if err == nil || errors.Is(err, artifacts.ErrIntegrity) || errors.Is(err, ErrMissing) || artifacts.IsNotFound(err) {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	_, ok := artifacts.ServiceDetails(err)
	return ok
}

// ExtractionLoadError explains why a successful native review has no usable
// extraction. It always blocks aggregate publication.
type ExtractionLoadError struct {
	ReviewerKey    string
	Reason         string
	Classification reviewer.Classification
	Err            error
}

func (e *ExtractionLoadError) Error() string {
	return fmt.Sprintf("extraction for reviewer %s is %s: %v", e.ReviewerKey, e.Reason, e.Err)
}

func (e *ExtractionLoadError) Unwrap() error { return e.Err }

// LoadExtraction revalidates one committed extraction against the verified run
// snapshot and provider attempt: manifest schema and identity, input linkage,
// frozen model selection, every referenced object's size and SHA-256, and the
// extraction document against the immutable source. It trusts no earlier flag.
func LoadExtraction(ctx context.Context, store artifacts.Store, bucket string, run LoadedRun, provider LoadedProviderAttempt, normalizationAttemptID string) (LoadedExtraction, error) {
	return loadExtraction(ctx, store, bucket, run, provider, normalizationAttemptID, false)
}

// LoadExtractionCompletion verifies a committed root-authored failure as well
// as success. Grouping and recovery retain LoadExtraction's success requirement.
func LoadExtractionCompletion(ctx context.Context, store artifacts.Store, bucket string, run LoadedRun, provider LoadedProviderAttempt, normalizationAttemptID string) (LoadedExtraction, error) {
	return loadExtraction(ctx, store, bucket, run, provider, normalizationAttemptID, true)
}

func loadExtraction(ctx context.Context, store artifacts.Store, bucket string, run LoadedRun, provider LoadedProviderAttempt, normalizationAttemptID string, completion bool) (LoadedExtraction, error) {
	id := ExtractionIdentity{RunID: run.Manifest.RunID, ReviewerID: provider.Manifest.ReviewerID, Provider: provider.Provider, ProviderAttemptID: provider.AttemptID, NormalizationAttemptID: normalizationAttemptID}
	invalid := func(err error) (LoadedExtraction, error) {
		return LoadedExtraction{}, &ExtractionLoadError{ReviewerKey: id.ReviewerKey(), Reason: ExtractionInvalid, Classification: ClassificationArtifactTransfer, Err: err}
	}
	// unreadable separates a storage failure (ExtractionTransfer) from a
	// read that proved the record or a linked object missing or corrupt.
	unreadable := func(message string, err error) (LoadedExtraction, error) {
		if storageFailed(err) {
			return LoadedExtraction{}, &ExtractionLoadError{ReviewerKey: id.ReviewerKey(), Reason: ExtractionTransfer, Classification: ClassificationArtifactTransfer, Err: failure.Wrap(message+" could not be read from storage", err)}
		}
		return invalid(fmt.Errorf("%s could not be verified: %w", message, err))
	}
	if id.Validate() != nil {
		return invalid(fmt.Errorf("extraction identity is invalid"))
	}
	if provider.Manifest.Outcome != "success" || provider.Manifest.NativeOutput == nil || len(provider.NativeBody) == 0 {
		return invalid(fmt.Errorf("native review did not succeed"))
	}
	path := manifests.ExtractionAttemptPath(id.ReviewerKey(), normalizationAttemptID)
	key, err := artifacts.RunKey(id.RunID, path)
	if err != nil {
		return invalid(err)
	}
	var buf bytes.Buffer
	size, sum, err := store.GetExact(ctx, bucket, key, &buf, artifacts.MaxManifestBytes)
	if err != nil {
		absent, probeErr := artifacts.Absent(ctx, store, bucket, key, err)
		if probeErr != nil {
			return unreadable("extraction manifest", errors.Join(err, probeErr))
		}
		if absent {
			return LoadedExtraction{}, &ExtractionLoadError{ReviewerKey: id.ReviewerKey(), Reason: ExtractionMissing, Classification: ClassificationArtifactTransfer, Err: fmt.Errorf("extraction manifest is missing")}
		}
		return unreadable("extraction manifest", err)
	}
	m, err := manifests.DecodeExtractionAttempt(buf.Bytes())
	if err != nil {
		return invalid(fmt.Errorf("extraction manifest is corrupt: %w", err))
	}
	// A manifest bound to the verified provider attempt carries its canonical
	// reviewer identity exactly, as downstream readers compare it literally.
	if !sameExtractionIdentity(m, id) || m.Input != nil && m.ReviewerID != id.ReviewerID {
		return invalid(fmt.Errorf("extraction manifest does not match the selected branch"))
	}
	want := extractionInput(run, provider)
	if m.Input != nil && *m.Input != want {
		return invalid(fmt.Errorf("extraction is not linked to the run, provider attempt and source"))
	}
	selection := NormalizationSelection(run.Manifest)
	agent := m.Agent
	if m.Model != "" && (agent != selection.Agent || m.Model != selection.Model || m.Reasoning != selection.Reasoning) {
		return invalid(fmt.Errorf("extraction model differs from frozen run settings"))
	}
	if m.RecordedBy == "orchestration" {
		raw, err := getVerifiedRunBytes(ctx, store, bucket, id.RunID, *m.LaunchEvidence, artifacts.MaxManifestBytes)
		if err != nil {
			return unreadable("extraction launch evidence", err)
		}
		if err := manifests.VerifyExtractionLaunchEvidence(raw, m); err != nil {
			return invalid(err)
		}
	}
	for _, obj := range []*RetainedObject{m.CallLog, versionedAsRetained(m.Instruction)} {
		if obj != nil {
			if _, err := getVerifiedRunBytes(ctx, store, bucket, id.RunID, LinkedObject{Path: id.path(obj.Path), SizeBytes: obj.SizeBytes, SHA256: obj.SHA256}, normalize.CallLogLimitBytes); err != nil {
				return unreadable("extraction "+obj.Path, err)
			}
		}
	}
	if e := m.ExecutionEvidence; e != nil {
		parts := strings.HasPrefix(e.Path, id.path(agentoutput.Folder))
		if e.Complete || (parts && e.SHA256 != "") {
			limit := int64(artifacts.MaxManifestBytes)
			if parts {
				limit = agentoutput.MaxObjectBytes
			}
			body, err := getVerifiedRunBytes(ctx, store, bucket, id.RunID, LinkedObject{Path: e.Path, SizeBytes: e.SizeBytes, SHA256: e.SHA256}, limit)
			if err != nil {
				return unreadable("extraction execution evidence", err)
			}
			if parts {
				if err := agentoutput.VerifyTerminal(e.Path, body, e.Complete); err != nil {
					return invalid(err)
				}
			}
		}
	}
	if m.Outcome != "success" {
		if completion && m.RecordedBy != "orchestration" {
			return LoadedExtraction{Identity: id, Manifest: m, ManifestPath: path, ManifestSize: size, ManifestSHA256: sum}, nil
		}
		return LoadedExtraction{}, &ExtractionLoadError{ReviewerKey: id.ReviewerKey(), Reason: ExtractionNotOK, Classification: reviewer.Classification(m.Classification), Err: fmt.Errorf("extraction failed: %s", m.Classification)}
	}
	doc, err := getVerifiedRunBytes(ctx, store, bucket, id.RunID, LinkedObject{Path: id.path(m.ExtractionOutput.Path), SizeBytes: m.ExtractionOutput.SizeBytes, SHA256: m.ExtractionOutput.SHA256}, normalize.ModelInputLimitBytes)
	if err != nil {
		return unreadable("extraction document", err)
	}
	if reviewer.ContainsCredential(doc) {
		return invalid(fmt.Errorf("extraction document contains a credential"))
	}
	findings, err := normalize.ValidateExtractionForInstruction(providerSource(run.Manifest, provider), doc, m.Instruction.Version)
	if err != nil {
		// A rejected native source has its own discarded-content identity.
		// Preserve both the invalid-record envelope used by status reporting
		// and the actionable source rejection used by grouping's commit boundary.
		var rejected *reviewer.Error
		if errors.As(err, &rejected) && rejected.Classification == reviewer.CredentialDetected && artifacts.ValidSHA256(rejected.DiscardedSHA256) {
			return LoadedExtraction{}, &ExtractionLoadError{ReviewerKey: id.ReviewerKey(), Reason: ExtractionInvalid, Classification: rejected.Classification, Err: err}
		}
		return invalid(fmt.Errorf("extraction document failed revalidation: %w", err))
	}
	return LoadedExtraction{Identity: id, Manifest: m, ManifestPath: path, ManifestSize: size, ManifestSHA256: sum, Findings: findings}, nil
}

func versionedAsRetained(obj *VersionedObject) *RetainedObject {
	if obj == nil {
		return nil
	}
	return &RetainedObject{Path: obj.Path, SizeBytes: obj.SizeBytes, SHA256: obj.SHA256}
}
