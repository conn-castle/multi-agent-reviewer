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
	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

// NormalizationIdentity names one per-reviewer Normalize attempt. Every field comes from
// the trusted workflow request, never from model output.
type NormalizationIdentity struct {
	RunID                  string
	ReviewerID             string
	Provider               string
	ProviderAttemptID      string
	ConsolidationAttemptID string
}

func (id NormalizationIdentity) ReviewerKey() string {
	return manifests.ReviewerKey(id.Provider, id.ReviewerID)
}

func (id NormalizationIdentity) Validate() error {
	if !artifacts.ValidID(id.RunID) || !artifacts.ValidID(id.ProviderAttemptID) || !artifacts.ValidID(id.ConsolidationAttemptID) || !manifests.ValidReviewerKey(id.Provider, id.ReviewerID) {
		return fmt.Errorf("normalization identity is invalid")
	}
	return nil
}

func (id NormalizationIdentity) path(name string) string {
	return manifests.NormalizationPath(id.ReviewerKey(), id.ConsolidationAttemptID, name)
}

// NormalizationWork is the verified input to Normalize. Only
// NormalizationWork builds it; Input is nil when verification failed.
type NormalizationWork struct {
	Identity  NormalizationIdentity
	Bucket    string
	Agent     string
	Model     string
	Reasoning string
	Input     *manifests.NormalizationInput
	Source    findings.ProviderSource
}

// normalizeModelSelection returns frozen normalization settings, or the explicit
// fixture/canary default when the run has no account-settings snapshot.
func normalizeModelSelection(run prepare.Manifest) (string, string) {
	if run.Settings != nil {
		return run.Settings.Settings.NormalizeSelection().Model, run.Settings.Settings.NormalizeSelection().Reasoning
	}
	selection := containerrun.Defaults[reviewer.Codex]
	return selection.Model, selection.Reasoning
}

func NormalizeSelection(run prepare.Manifest) reviewsettings.AgentSelection {
	if run.Settings != nil {
		return run.Settings.Settings.NormalizeSelection()
	}
	model, reasoning := normalizeModelSelection(run)
	return reviewsettings.AgentSelection{Agent: reviewer.Codex, Selection: reviewsettings.Selection{Model: model, Reasoning: reasoning}}
}

func ConsolidateSelection(run prepare.Manifest) reviewsettings.AgentSelection {
	if run.Settings != nil {
		return run.Settings.Settings.ConsolidateSelection()
	}
	model, reasoning := normalizeModelSelection(run)
	return reviewsettings.AgentSelection{Agent: reviewer.Codex, Selection: reviewsettings.Selection{Model: model, Reasoning: reasoning}}
}

func normalizationFailure(class reviewer.Classification, phase, message string) error {
	return Classified(manifests.ScopeNormalize, class, phase, message)
}

// PrepareNormalization verifies the run snapshot, reviewer selection, provider
// completion and immutable native source. On failure it returns the partial
// work with a classified error so the caller can commit a failed manifest.
func PrepareNormalization(ctx context.Context, store artifacts.Store, bucket string, id NormalizationIdentity) (NormalizationWork, error) {
	work := NormalizationWork{Identity: id, Bucket: bucket}
	if id.Validate() != nil || !artifacts.ValidBucket(bucket) {
		return work, normalizationFailure(reviewer.InvalidRequest, "request", "normalization identity is invalid")
	}
	run, err := LoadRunManifest(ctx, store, bucket, id.RunID)
	if err != nil {
		var classified *reviewer.Error
		if errors.As(err, &classified) {
			return work, err
		}
		return work, normalizationFailure(ClassificationArtifactTransfer, "s3-download", "run manifest could not be verified")
	}
	if err := selectedReviewer(run.Manifest, id.Provider, id.ReviewerKey()); err != nil {
		return work, err
	}
	selection := NormalizeSelection(run.Manifest)
	work.Agent, work.Model, work.Reasoning = selection.Agent, selection.Model, selection.Reasoning
	loaded, err := LoadProviderAttempts(ctx, store, bucket, id.RunID, []ProviderAttemptIdentity{{ReviewerID: id.ReviewerID, Provider: id.Provider, AttemptID: id.ProviderAttemptID}})
	if err != nil {
		// A missing provider manifest or native source is named; any other
		// failure (denied, unreadable, corrupt) keeps the general sentence.
		message := "provider completion or native source could not be verified"
		if errors.Is(err, ErrMissing) {
			message = failure.Message(err)
		}
		return work, normalizationFailure(ClassificationArtifactTransfer, "s3-download", message)
	}
	provider := loaded[0]
	// The request may name a provider-keyed reviewer by its provider-name
	// alias. LoadProviderAttempts matched the reviewer key; from here on the
	// verified provider manifest is the single source of the reviewer identity.
	work.Identity.ReviewerID = provider.Manifest.ReviewerID
	if provider.Manifest.Outcome != "success" || len(provider.NativeBody) == 0 {
		return work, normalizationFailure(reviewer.InvalidRequest, "request", "native review did not succeed; there is no source to normalize")
	}
	if provider.Manifest.Input.RunManifestSHA256 != run.SHA256 || provider.Manifest.Input.RunManifestSizeBytes != run.Size {
		return work, normalizationFailure(reviewer.InvalidRequest, "request", "provider attempt is not linked to the run manifest")
	}
	input := normalizationInput(run, provider)
	work.Input = &input
	work.Source = providerSource(run.Manifest, provider)
	return work, nil
}

func selectedReviewer(run prepare.Manifest, provider, key string) error {
	if !slices.Contains(run.ReviewerIDs(), key) {
		return normalizationFailure(reviewer.InvalidRequest, "request", "reviewer is not selected by the run manifest")
	}
	if run.Settings != nil {
		if item, ok := run.Settings.Settings.FindInstance(key); !ok || item.Provider != provider {
			return normalizationFailure(reviewer.InvalidRequest, "request", "reviewer provider differs from frozen run settings")
		}
	}
	return nil
}

func normalizationInput(run LoadedRun, provider LoadedProviderAttempt) manifests.NormalizationInput {
	return manifests.NormalizationInput{
		RunManifest:     LinkedObject{Path: "run-manifest.json", SizeBytes: run.Size, SHA256: run.SHA256},
		ProviderAttempt: LinkedObject{Path: provider.ManifestPath, SizeBytes: provider.ManifestSize, SHA256: provider.ManifestSHA256},
		Source:          nativeIdentity(provider),
	}
}

func nativeIdentity(provider LoadedProviderAttempt) LinkedObject {
	return LinkedObject{
		Path:      manifests.NativeSourcePath(provider.ManifestPath, provider.Provider, provider.AttemptID),
		SizeBytes: provider.Manifest.NativeOutput.SizeBytes,
		SHA256:    provider.Manifest.NativeOutput.SHA256,
	}
}

// providerSource describes one provider attempt for composition. Its model
// selection comes from run.AttemptSelection, so an attempt that failed before
// resolving its settings shows the run's configured selection, not a guess.
func providerSource(run prepare.Manifest, item LoadedProviderAttempt) findings.ProviderSource {
	model, reasoning, intensity := run.AttemptSelection(item.Manifest)
	return findings.ProviderSource{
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

// NormalizationCommit is one normalization completion write.
type NormalizationCommit struct {
	Store             artifacts.Store
	Now               func() time.Time
	Work              NormalizationWork
	Started           time.Time
	Result            findings.PipelineResult
	ContainerExitCode *int
	RunErr            error
}

// NormalizationResult is a committed normalization identity or an uncommitted failure.
type NormalizationResult struct {
	Identity       NormalizationIdentity
	Status         manifests.NormalizationStatus
	Manifest       manifests.NormalizationAttempt
	ManifestPath   string
	ManifestSHA256 string
	ManifestSize   int64
	Findings       []findings.SourceFinding
	Err            error
}

// NormalizationCommitted reports whether a manifest (of either outcome) is durable.
func NormalizationCommitted(r NormalizationResult) bool {
	return r.ManifestSHA256 != "" && r.ManifestSize > 0
}

// CommitNormalization uploads the instruction, call log and verified normalization
// document, then writes the manifest last. Only a committed success manifest
// whose document revalidates against the source is recorded.
func CommitNormalization(ctx context.Context, req NormalizationCommit) NormalizationResult {
	work, id := req.Work, req.Work.Identity
	result := NormalizationResult{Identity: id, Status: manifests.NormalizationFailed}
	if id.Validate() != nil || !artifacts.ValidBucket(work.Bucket) {
		result.Err = normalizationFailure(reviewer.InvalidRequest, "request", "normalization identity is invalid")
		return result
	}
	result.ManifestPath = manifests.NormalizationAttemptPath(id.ReviewerKey(), id.ConsolidationAttemptID)
	completed := time.Now().UTC()
	if req.Now != nil {
		completed = req.Now()
	}
	uploadCtx, cancel := commitContext(ctx)
	defer cancel()
	piped := req.Result
	runErr := req.RunErr
	manifest := newNormalizationManifest(work, req.Started)
	manifest.ContainerExitCode = req.ContainerExitCode
	fail := func(class reviewer.Classification, phase, message string) {
		runErr = reviewer.WithSecondary(runErr, normalizationFailure(class, phase, message))
	}
	if work.Input != nil {
		instruction, version, err := findings.InstructionFor(findings.OpNormalize)
		if err != nil {
			fail(reviewer.InvalidRequest, "instruction", "normalization instruction is unavailable")
		} else if obj, err := putNormalizationObject(uploadCtx, req.Store, work, manifests.NormalizationInstructionName, []byte(instruction), "text/plain; charset=utf-8"); err != nil {
			fail(ClassificationArtifactTransfer, "s3-upload", "normalization instruction could not be uploaded")
		} else {
			manifest.Instruction = &VersionedObject{Path: obj.Path, SizeBytes: obj.SizeBytes, SHA256: obj.SHA256, Version: version}
		}
	}
	if len(piped.LogBytes) > 0 {
		if obj, err := putNormalizationObject(uploadCtx, req.Store, work, manifests.NormalizationCallLogName, piped.LogBytes, "application/json"); err != nil {
			fail(ClassificationArtifactTransfer, "s3-upload", "normalization call log could not be uploaded")
		} else {
			manifest.CallLog = obj
		}
	}
	if len(piped.Log) > 0 && piped.Log[len(piped.Log)-1].ExecutionEvidence != nil {
		// Evidence writers reference full object keys; manifests are run-relative.
		evidence := *piped.Log[len(piped.Log)-1].ExecutionEvidence
		evidence.Path = strings.TrimPrefix(evidence.Path, artifacts.RunPrefix(id.RunID)+"/")
		if !strings.HasPrefix(evidence.Path, id.path("evidence/")) {
			fail(ClassificationArtifactTransfer, "evidence", "execution evidence is outside the normalization prefix")
		} else {
			manifest.ExecutionEvidence = &evidence
		}
	}
	if runErr == nil {
		switch {
		case work.Input == nil:
			fail(reviewer.InvalidRequest, "request", "normalization input was not verified")
		case manifest.CallLog == nil || manifest.ExecutionEvidence == nil:
			fail(ClassificationArtifactTransfer, "evidence", "normalization call log or execution evidence is missing")
		case len(piped.Normalization) == 0:
			fail(reviewer.InvalidOutput, "output", "normalization document is missing")
		case reviewer.ContainsCredential(piped.Normalization):
			_, sum := artifacts.HashBytes(piped.Normalization)
			runErr = &reviewer.Error{Provider: manifests.ScopeNormalize, Classification: reviewer.CredentialDetected, Phase: "output", Message: "normalization document withheld for credential safety", DiscardedSHA256: sum}
		default:
			findings, err := findings.ValidateNormalization(work.Source, piped.Normalization)
			if err != nil {
				runErr = err
			} else if obj, err := putNormalizationObject(uploadCtx, req.Store, work, manifests.NormalizationOutputName, piped.Normalization, "application/json"); err != nil {
				fail(ClassificationArtifactTransfer, "s3-upload", "normalization document could not be uploaded")
			} else {
				manifest.NormalizationOutput = obj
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
			manifest.DiscardedNormalization = &DiscardedObject{SHA256: classified.DiscardedSHA256, Reason: string(class)}
		}
	}
	if class == reviewer.CredentialDetected && manifest.DiscardedNormalization == nil && piped.Inspected != nil && artifacts.ValidSHA256(piped.Inspected.SHA256) {
		manifest.DiscardedNormalization = &DiscardedObject{SHA256: piped.Inspected.SHA256, Reason: string(class)}
	}
	if class == reviewer.CredentialDetected && manifest.DiscardedNormalization == nil {
		class = reviewer.InvalidOutput
		runErr = reviewer.WithSecondary(normalizationFailure(class, "output", "credential-rejected normalization has no discarded output identity"), runErr)
	}
	if class != reviewer.Success {
		manifest.NormalizationOutput = nil
		result.Findings = nil
	}
	manifest.CompletedAt = completed.Format(time.RFC3339)
	manifest.ElapsedMS = elapsedMS(req.Started, completed)
	manifest.Classification = string(class)
	manifest.Outcome = outcomeOf(class)
	manifest.Failure = reviewer.FailureMessage(runErr)
	return writeNormalizationManifest(uploadCtx, req.Store, work.Bucket, result, manifest, runErr)
}

func newNormalizationManifest(work NormalizationWork, started time.Time) manifests.NormalizationAttempt {
	id := work.Identity
	m := manifests.NormalizationAttempt{
		SchemaVersion:          manifests.NormalizationAttemptSchema,
		RunID:                  id.RunID,
		ReviewerID:             id.ReviewerID,
		Provider:               id.Provider,
		ProviderAttemptID:      id.ProviderAttemptID,
		ConsolidationAttemptID: id.ConsolidationAttemptID,
		Input:                  work.Input,
		StartedAt:              started.UTC().Format(time.RFC3339),
	}
	if work.Model != "" && work.Reasoning != "" {
		m.Agent = work.Agent
		m.Model, m.Reasoning = work.Model, work.Reasoning
	}
	return m
}

func putNormalizationObject(ctx context.Context, store artifacts.Store, work NormalizationWork, name string, body []byte, contentType string) (*RetainedObject, error) {
	id := work.Identity
	key, err := artifacts.NormalizationKey(id.RunID, id.ReviewerKey(), id.ConsolidationAttemptID, name)
	if err != nil {
		return nil, err
	}
	size, sum := artifacts.HashBytes(body)
	if err := store.PutImmutable(ctx, work.Bucket, key, bytes.NewReader(body), size, sum, contentType); err != nil {
		return nil, err
	}
	return &RetainedObject{Path: name, SizeBytes: size, SHA256: sum}, nil
}

func writeNormalizationManifest(ctx context.Context, store artifacts.Store, bucket string, result NormalizationResult, manifest manifests.NormalizationAttempt, runErr error) NormalizationResult {
	id := result.Identity
	result.Manifest = manifest
	result.Err = runErr
	raw, err := json.MarshalIndent(manifest, "", "  ")
	if err == nil {
		raw = append(raw, '\n')
		_, err = manifests.DecodeNormalizationAttempt(raw)
	}
	if err != nil {
		result.Findings = nil
		result.Err = reviewer.WithSecondary(runErr, normalizationFailure(ClassificationArtifactTransfer, "manifest", "normalization manifest is invalid: "+err.Error()))
		return result
	}
	key, err := artifacts.NormalizationKey(id.RunID, id.ReviewerKey(), id.ConsolidationAttemptID, "manifest.json")
	size, sum := artifacts.HashBytes(raw)
	if err == nil {
		err = store.PutImmutable(ctx, bucket, key, bytes.NewReader(raw), size, sum, "application/json")
	}
	if err != nil {
		result.Findings = nil
		result.Err = reviewer.WithSecondary(runErr, normalizationFailure(ClassificationArtifactTransfer, "manifest", "normalization manifest could not be uploaded"))
		return result
	}
	result.ManifestSHA256, result.ManifestSize = sum, size
	if manifest.Outcome == "success" {
		result.Status = manifests.NormalizationRecorded
	}
	return result
}

// NormalizationLaunchFailure is a caught orchestration failure of a normalization
// task that never committed its own manifest.
type NormalizationLaunchFailure struct {
	Identity     NormalizationIdentity
	Bucket       string
	ExecutionARN string
	TaskARN      string
	Error        string
	Cause        string
}

// RecordNormalizationLaunchFailure retains orchestration launch evidence and a
// failed normalization manifest (evidence first, manifest last). It never feeds
// the native-provider reconciler. An existing committed manifest is canonical
// and returned unchanged.
func RecordNormalizationLaunchFailure(ctx context.Context, store artifacts.Store, now func() time.Time, f NormalizationLaunchFailure) (NormalizationResult, error) {
	id := f.Identity
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	if id.Validate() != nil || !artifacts.ValidBucket(f.Bucket) {
		return NormalizationResult{}, normalizationFailure(reviewer.InvalidRequest, "request", "normalization identity is invalid")
	}
	manifestKey, _ := artifacts.NormalizationKey(id.RunID, id.ReviewerKey(), id.ConsolidationAttemptID, "manifest.json")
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
		return NormalizationResult{}, &reviewer.Error{Provider: manifests.ScopeNormalize, Classification: ClassificationArtifactTransfer, Phase: "s3-download", Message: "normalization manifest existence check failed", Cause: err}
	}
	if found {
		m, decodeErr := manifests.DecodeNormalizationAttempt(existing.Bytes())
		if decodeErr != nil || !sameNormalizationIdentity(m, id) {
			return NormalizationResult{}, normalizationFailure(reviewer.InvalidOutput, "manifest", "existing normalization manifest is invalid")
		}
		status := manifests.NormalizationFailed
		if m.Outcome == "success" {
			status = manifests.NormalizationRecorded
		}
		id.ReviewerID = m.ReviewerID
		return NormalizationResult{Identity: id, Status: status, Manifest: m, ManifestPath: manifests.NormalizationAttemptPath(id.ReviewerKey(), id.ConsolidationAttemptID), ManifestSHA256: sum, ManifestSize: size}, nil
	}
	work, err := PrepareNormalization(ctx, store, f.Bucket, id)
	if err != nil {
		return NormalizationResult{}, err
	}
	id = work.Identity
	recorded := now()
	evidence := manifests.NormalizationLaunchEvidence{
		SchemaVersion: manifests.NormalizationLaunchEvidenceSchema, RecordedAt: recorded.UTC().Format(time.RFC3339Nano),
		RunID: id.RunID, ReviewerID: id.ReviewerID, Provider: id.Provider, ProviderAttemptID: id.ProviderAttemptID, ConsolidationAttemptID: id.ConsolidationAttemptID,
		ExecutionARN: f.ExecutionARN, TaskARN: f.TaskARN, Error: f.Error, Cause: artifacts.ScreenTaskCause(f.Cause),
	}
	if !manifests.SafeLaunchCause(evidence.Cause) || (evidence.Cause == "" && f.Cause != "") {
		evidence.Cause, evidence.CauseWithheld = "", true
	}
	if err := manifests.ValidateNormalizationLaunchEvidence(evidence); err != nil {
		return NormalizationResult{}, normalizationFailure(reviewer.InvalidRequest, "launch", "normalization launch failure details are invalid")
	}
	raw, err := json.Marshal(evidence)
	if err != nil {
		return NormalizationResult{}, normalizationFailure(reviewer.InvalidRequest, "launch", "normalization launch evidence could not be encoded")
	}
	uploadCtx, cancel := commitContext(ctx)
	defer cancel()
	obj, err := putNormalizationObject(uploadCtx, store, work, manifests.NormalizationLaunchEvidenceName, raw, "application/json")
	if err != nil {
		return NormalizationResult{}, normalizationFailure(ClassificationArtifactTransfer, "s3-upload", "normalization launch evidence could not be uploaded")
	}
	manifest := newNormalizationManifest(work, recorded)
	manifest.RecordedBy = "orchestration"
	manifest.LaunchEvidence = &LinkedObject{Path: id.path(obj.Path), SizeBytes: obj.SizeBytes, SHA256: obj.SHA256}
	manifest.CompletedAt = manifest.StartedAt
	manifest.Outcome = "failed"
	classification := reviewer.LaunchFailed
	if f.Error == "States.Timeout" {
		classification = reviewer.TimedOut
	}
	manifest.Classification = string(classification)
	manifest.Failure = "normalization task ended without committing a manifest; inspect retained launch evidence"
	result := writeNormalizationManifest(uploadCtx, store, f.Bucket, NormalizationResult{Identity: id, Status: manifests.NormalizationFailed, ManifestPath: manifests.NormalizationAttemptPath(id.ReviewerKey(), id.ConsolidationAttemptID)}, manifest, nil)
	if !NormalizationCommitted(result) {
		return result, result.Err
	}
	result.Err = normalizationFailure(classification, "orchestration", manifest.Failure)
	return result, nil
}

// sameNormalizationIdentity compares reviewers by key, so a provider-name alias
// for a provider-keyed reviewer matches; distinct instances never do.
func sameNormalizationIdentity(m manifests.NormalizationAttempt, id NormalizationIdentity) bool {
	return m.RunID == id.RunID && m.Provider == id.Provider && m.ReviewerKey() == id.ReviewerKey() &&
		m.ProviderAttemptID == id.ProviderAttemptID && m.ConsolidationAttemptID == id.ConsolidationAttemptID
}

// LoadedNormalization is a strictly revalidated committed successful Normalize attempt.
type LoadedNormalization struct {
	Identity       NormalizationIdentity
	Manifest       manifests.NormalizationAttempt
	ManifestPath   string
	ManifestSize   int64
	ManifestSHA256 string
	Findings       []findings.SourceFinding
}

// Normalization load failure reasons. Missing output is never zero findings.
const (
	NormalizationMissing = "missing"
	NormalizationNotOK   = "failed"
	NormalizationInvalid = "invalid"
	// NormalizationTransfer is a storage failure (S3 service error, denial or
	// timeout) while reading a record: it says nothing about the record's
	// validity, so a reader may retry. Authoritative absence of the manifest
	// is NormalizationMissing; a missing or mismatched linked object is invalid.
	NormalizationTransfer = "transfer"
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

// NormalizationLoadError explains why a successful native review has no usable
// Normalize attempt. It always blocks aggregate publication.
type NormalizationLoadError struct {
	ReviewerKey    string
	Reason         string
	Classification reviewer.Classification
	Err            error
}

func (e *NormalizationLoadError) Error() string {
	return fmt.Sprintf("normalization for reviewer %s is %s: %v", e.ReviewerKey, e.Reason, e.Err)
}

func (e *NormalizationLoadError) Unwrap() error { return e.Err }

// LoadNormalization revalidates one committed normalization against the verified run
// snapshot and provider attempt: manifest schema and identity, input linkage,
// frozen model selection, every referenced object's size and SHA-256, and the
// normalization document against the immutable source. It trusts no earlier flag.
func LoadNormalization(ctx context.Context, store artifacts.Store, bucket string, run LoadedRun, provider LoadedProviderAttempt, consolidationAttemptID string) (LoadedNormalization, error) {
	return loadNormalization(ctx, store, bucket, run, provider, consolidationAttemptID, false)
}

// LoadNormalizationCompletion verifies a committed root-authored failure as well
// as success. Consolidation and recovery retain LoadNormalization's success requirement.
func LoadNormalizationCompletion(ctx context.Context, store artifacts.Store, bucket string, run LoadedRun, provider LoadedProviderAttempt, consolidationAttemptID string) (LoadedNormalization, error) {
	return loadNormalization(ctx, store, bucket, run, provider, consolidationAttemptID, true)
}

func loadNormalization(ctx context.Context, store artifacts.Store, bucket string, run LoadedRun, provider LoadedProviderAttempt, consolidationAttemptID string, completion bool) (LoadedNormalization, error) {
	id := NormalizationIdentity{RunID: run.Manifest.RunID, ReviewerID: provider.Manifest.ReviewerID, Provider: provider.Provider, ProviderAttemptID: provider.AttemptID, ConsolidationAttemptID: consolidationAttemptID}
	invalid := func(err error) (LoadedNormalization, error) {
		return LoadedNormalization{}, &NormalizationLoadError{ReviewerKey: id.ReviewerKey(), Reason: NormalizationInvalid, Classification: ClassificationArtifactTransfer, Err: err}
	}
	// unreadable separates a storage failure (NormalizationTransfer) from a
	// read that proved the record or a linked object missing or corrupt.
	unreadable := func(message string, err error) (LoadedNormalization, error) {
		if storageFailed(err) {
			return LoadedNormalization{}, &NormalizationLoadError{ReviewerKey: id.ReviewerKey(), Reason: NormalizationTransfer, Classification: ClassificationArtifactTransfer, Err: failure.Wrap(message+" could not be read from storage", err)}
		}
		return invalid(fmt.Errorf("%s could not be verified: %w", message, err))
	}
	if id.Validate() != nil {
		return invalid(fmt.Errorf("normalization identity is invalid"))
	}
	if provider.Manifest.Outcome != "success" || provider.Manifest.NativeOutput == nil || len(provider.NativeBody) == 0 {
		return invalid(fmt.Errorf("native review did not succeed"))
	}
	path := manifests.NormalizationAttemptPath(id.ReviewerKey(), consolidationAttemptID)
	key, err := artifacts.RunKey(id.RunID, path)
	if err != nil {
		return invalid(err)
	}
	var buf bytes.Buffer
	size, sum, err := store.GetExact(ctx, bucket, key, &buf, artifacts.MaxManifestBytes)
	if err != nil {
		absent, probeErr := artifacts.Absent(ctx, store, bucket, key, err)
		if probeErr != nil {
			return unreadable("normalization manifest", errors.Join(err, probeErr))
		}
		if absent {
			return LoadedNormalization{}, &NormalizationLoadError{ReviewerKey: id.ReviewerKey(), Reason: NormalizationMissing, Classification: ClassificationArtifactTransfer, Err: fmt.Errorf("normalization manifest is missing")}
		}
		return unreadable("normalization manifest", err)
	}
	m, err := manifests.DecodeNormalizationAttempt(buf.Bytes())
	if err != nil {
		return invalid(fmt.Errorf("normalization manifest is corrupt: %w", err))
	}
	// A manifest bound to the verified provider attempt carries its canonical
	// reviewer identity exactly, as downstream readers compare it literally.
	if !sameNormalizationIdentity(m, id) || m.Input != nil && m.ReviewerID != id.ReviewerID {
		return invalid(fmt.Errorf("normalization manifest does not match the selected branch"))
	}
	want := normalizationInput(run, provider)
	if m.Input != nil && *m.Input != want {
		return invalid(fmt.Errorf("normalization is not linked to the run, provider attempt and source"))
	}
	selection := NormalizeSelection(run.Manifest)
	agent := m.Agent
	if m.Model != "" && (agent != selection.Agent || m.Model != selection.Model || m.Reasoning != selection.Reasoning) {
		return invalid(fmt.Errorf("normalization model differs from frozen run settings"))
	}
	if m.RecordedBy == "orchestration" {
		raw, err := getVerifiedRunBytes(ctx, store, bucket, id.RunID, *m.LaunchEvidence, artifacts.MaxManifestBytes)
		if err != nil {
			return unreadable("normalization launch evidence", err)
		}
		if err := manifests.VerifyNormalizationLaunchEvidence(raw, m); err != nil {
			return invalid(err)
		}
	}
	for _, obj := range []*RetainedObject{m.CallLog, versionedAsRetained(m.Instruction)} {
		if obj != nil {
			if _, err := getVerifiedRunBytes(ctx, store, bucket, id.RunID, LinkedObject{Path: id.path(obj.Path), SizeBytes: obj.SizeBytes, SHA256: obj.SHA256}, findings.CallLogLimitBytes); err != nil {
				return unreadable("normalization "+obj.Path, err)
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
				return unreadable("normalization execution evidence", err)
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
			return LoadedNormalization{Identity: id, Manifest: m, ManifestPath: path, ManifestSize: size, ManifestSHA256: sum}, nil
		}
		return LoadedNormalization{}, &NormalizationLoadError{ReviewerKey: id.ReviewerKey(), Reason: NormalizationNotOK, Classification: reviewer.Classification(m.Classification), Err: fmt.Errorf("normalization failed: %s", m.Classification)}
	}
	doc, err := getVerifiedRunBytes(ctx, store, bucket, id.RunID, LinkedObject{Path: id.path(m.NormalizationOutput.Path), SizeBytes: m.NormalizationOutput.SizeBytes, SHA256: m.NormalizationOutput.SHA256}, findings.ModelInputLimitBytes)
	if err != nil {
		return unreadable("normalization document", err)
	}
	if reviewer.ContainsCredential(doc) {
		return invalid(fmt.Errorf("normalization document contains a credential"))
	}
	findings, err := findings.ValidateNormalizationForInstruction(providerSource(run.Manifest, provider), doc, m.Instruction.Version)
	if err != nil {
		// A rejected native source has its own discarded-content identity.
		// Preserve both the invalid-record envelope used by status reporting
		// and the actionable source rejection used by consolidation's commit boundary.
		var rejected *reviewer.Error
		if errors.As(err, &rejected) && rejected.Classification == reviewer.CredentialDetected && artifacts.ValidSHA256(rejected.DiscardedSHA256) {
			return LoadedNormalization{}, &NormalizationLoadError{ReviewerKey: id.ReviewerKey(), Reason: NormalizationInvalid, Classification: rejected.Classification, Err: err}
		}
		return invalid(fmt.Errorf("normalization document failed revalidation: %w", err))
	}
	return LoadedNormalization{Identity: id, Manifest: m, ManifestPath: path, ManifestSize: size, ManifestSHA256: sum, Findings: findings}, nil
}

func versionedAsRetained(obj *VersionedObject) *RetainedObject {
	if obj == nil {
		return nil
	}
	return &RetainedObject{Path: obj.Path, SizeBytes: obj.SizeBytes, SHA256: obj.SHA256}
}
