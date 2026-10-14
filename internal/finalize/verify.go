package finalize

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/normalize"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

type verified struct {
	Run           prepare.Manifest
	Providers     []manifests.ProviderAttempt
	Normalization *manifests.NormalizationAttempt
	Review        *normalize.Review
	Publishable   bool
	// Warnings are advisory fidelity judgments linked to verified findings.
	// They never block publication.
	Warnings []manifests.FidelityWarningRecord
}

func verify(ctx context.Context, req Request, store artifacts.Store) (verified, error) {
	runRaw, err := getBytes(ctx, store, req.Bucket, req.RunID, req.RunManifest, maxManifestBytes)
	if err != nil {
		return verified{}, s3OrVerify(err, "run manifest could not be verified")
	}
	run, err := decodeRunManifest(runRaw)
	if err != nil {
		return verified{}, err
	}
	if run.RunID != req.RunID {
		return verified{}, fail("verify", "run manifest identity is invalid")
	}
	if err := matchProviderOrder(run.ReviewerIDs(), req.ProviderAttempts); err != nil {
		return verified{}, err
	}

	providers := make([]manifests.ProviderAttempt, 0, len(req.ProviderAttempts))
	natives := make([][]byte, 0, len(req.ProviderAttempts))
	anySuccess := false
	for _, ref := range req.ProviderAttempts {
		providerRaw, err := getBytes(ctx, store, req.Bucket, req.RunID, ref.Attempt, maxManifestBytes)
		if err != nil {
			return verified{}, s3OrVerify(err, "provider completion manifest could not be verified")
		}
		provider, err := manifests.DecodeProviderAttempt(providerRaw)
		if err != nil {
			return verified{}, fail("verify", err.Error())
		}
		if err := linkProvider(req, run, ref, provider); err != nil {
			return verified{}, err
		}
		native, err := retainedBytes(ctx, store, req, provider.NativeOutput, manifests.ProviderOutputPath(provider.Provider, provider.ProviderAttemptID), normalize.NativeBodyLimitBytes)
		if err != nil {
			return verified{}, err
		}
		if provider.RecordedBy == "orchestration" {
			launchRaw, err := getBytes(ctx, store, req.Bucket, req.RunID, manifests.ObjectIdentity{
				Path: provider.LaunchEvidence.Path, SizeBytes: provider.LaunchEvidence.SizeBytes, SHA256: provider.LaunchEvidence.SHA256,
			}, maxManifestBytes)
			if err != nil {
				return verified{}, s3OrVerify(err, "provider launch evidence could not be verified")
			}
			if err := manifests.VerifyProviderLaunchEvidence(launchRaw, provider); err != nil {
				return verified{}, fail("verify", err.Error())
			}
		}
		if provider.Outcome == "success" {
			anySuccess = true
		}
		providers = append(providers, provider)
		natives = append(natives, native)
	}

	out := verified{Run: run, Providers: providers}
	if !anySuccess {
		if req.NormalizationAttempt != nil {
			return verified{}, fail("verify", "failed provider attempts cannot have a normalization manifest")
		}
		return out, nil
	}
	if req.NormalizationAttempt == nil {
		return verified{}, fail("verify", "successful provider attempts are missing a normalization manifest")
	}

	normRaw, err := getBytes(ctx, store, req.Bucket, req.RunID, *req.NormalizationAttempt, maxManifestBytes)
	if err != nil {
		return verified{}, s3OrVerify(err, "normalization attempt manifest could not be verified")
	}
	norm, err := manifests.DecodeNormalizationAttempt(normRaw)
	if err != nil {
		return verified{}, fail("verify", err.Error())
	}
	if err := linkNormalization(req, run, providers, norm); err != nil {
		return verified{}, err
	}
	out.Normalization = &norm
	if err := attestVersioned(ctx, store, req, norm.Instruction, manifests.NormalizationInstructionPath(norm.NormalizationAttemptID)); err != nil {
		return verified{}, err
	}
	if err := attestVersioned(ctx, store, req, norm.OutputSchema, manifests.NormalizationSchemaPath(norm.NormalizationAttemptID)); err != nil {
		return verified{}, err
	}
	if err := attestRetained(ctx, store, req, norm.ModelInput, manifests.NormalizationModelInputPath(norm.NormalizationAttemptID)); err != nil {
		return verified{}, err
	}
	if err := attestRetained(ctx, store, req, norm.DraftOutput, manifests.NormalizationDraftPath(norm.NormalizationAttemptID)); err != nil {
		return verified{}, err
	}
	if err := attestRetained(ctx, store, req, norm.CallLog, manifests.NormalizationCallLogPath(norm.NormalizationAttemptID)); err != nil {
		return verified{}, err
	}
	current := norm.SchemaVersion == manifests.NormalizationAttemptSchema
	var findings map[string]string
	if current && norm.Input != nil {
		findings, err = verifyExtractions(ctx, store, req, run, providers, natives, norm)
		if err != nil {
			return verified{}, err
		}
	}
	if norm.Outcome != "success" {
		return out, nil
	}
	if current {
		out.Warnings, err = verifyWarnings(ctx, store, req, norm, findings)
		if err != nil {
			return verified{}, err
		}
	}
	if norm.NormalizedOutput == nil {
		return verified{}, fail("verify", "successful normalization attempt is missing output")
	}
	normalized, err := getBytes(ctx, store, req.Bucket, req.RunID, manifests.ObjectIdentity{
		Path:      manifests.NormalizationOutputPath(norm.NormalizationAttemptID),
		SizeBytes: norm.NormalizedOutput.SizeBytes,
		SHA256:    norm.NormalizedOutput.SHA256,
	}, normalize.OutputLimitBytes)
	if err != nil {
		return verified{}, s3OrVerify(err, "normalized output could not be verified")
	}
	if reviewer.ContainsCredential(normalized) {
		return verified{}, fail("verify", "normalized output contained a credential and was discarded")
	}
	review, err := normalize.Revalidate(normalized)
	if err != nil {
		return verified{}, fail("verify", "normalized output failed canonical revalidation")
	}
	if current {
		// The grouping stage rendered the complete host-owned review; the
		// finalizer publishes it unchanged after checking verified facts.
		if err := requireCurrentReview(review, run, providers); err != nil {
			return verified{}, err
		}
	} else {
		appendVerifiedProviderAvailability(&review, run, providers)
	}
	out.Review = &review
	out.Publishable = true
	return out, nil
}

// requireCurrentReview checks a v7 host-rendered review against verified
// reviewer outcomes without rewriting it: one COMMENT publication that names
// every unavailable reviewer.
func requireCurrentReview(review normalize.Review, run prepare.Manifest, providers []manifests.ProviderAttempt) error {
	if review.Event != normalize.EventComment {
		return fail("verify", "normalized output is not a COMMENT review")
	}
	for _, provider := range providers {
		if provider.Outcome == "success" && provider.NativeOutput != nil {
			continue
		}
		if !strings.Contains(review.OverallMarkdown, availabilityLine(run, provider)) && !strings.Contains(review.OverallMarkdown, legacyAvailabilityLine(run, provider)) {
			return fail("verify", "normalized output omits a verified unavailable reviewer")
		}
	}
	return nil
}

// The diagnostic is optional presentation; the guidance sentence is the
// verified availability statement.
func availabilityLine(run prepare.Manifest, provider manifests.ProviderAttempt) string {
	return providerSource(run, provider, nil).UnavailableSentence()
}

// Previously committed v7 reviews used this host format. Keep them verifiable
// without rewriting immutable normalized output.
func legacyAvailabilityLine(run prepare.Manifest, provider manifests.ProviderAttempt) string {
	return fmt.Sprintf("%s unavailable (%s).", providerSource(run, provider, nil).DisplayName(), provider.Classification)
}

// providerSource mirrors the grouping stage's source: the model selection
// comes from run.AttemptSelection, so an attempt that failed before resolving
// its settings is named by the run's configured selection, never a guess.
func providerSource(run prepare.Manifest, provider manifests.ProviderAttempt, body []byte) normalize.ProviderSource {
	model, reasoning, intensity := run.AttemptSelection(provider)
	return normalize.ProviderSource{
		ReviewerID:      provider.ReviewerID,
		Label:           run.AttemptLabel(provider),
		Reasoning:       reasoning,
		ReviewIntensity: intensity,
		Model:           model,
		Attempt:         provider.ProviderAttemptID,
		Provider:        provider.Provider,
		Classification:  provider.Classification,
		Failure:         provider.Failure,
		Body:            body,
	}
}

// appendVerifiedProviderAvailability completes released v5/v6 reviews, whose
// model-authored summary could omit a verified unavailable reviewer.
func appendVerifiedProviderAvailability(review *normalize.Review, run prepare.Manifest, providers []manifests.ProviderAttempt) {
	if review == nil {
		return
	}
	var suffix strings.Builder
	for _, provider := range providers {
		if provider.Outcome == "success" && provider.NativeOutput != nil {
			continue
		}
		// Released reviews reserved space for the compact host annotation;
		// adding guidance and diagnostics can make valid retained output unpostable.
		line := legacyAvailabilityLine(run, provider)
		if strings.Contains(review.OverallMarkdown, line) || strings.Contains(review.OverallMarkdown, availabilityLine(run, provider)) {
			continue
		}
		suffix.WriteString("\n\n")
		suffix.WriteString(line)
	}
	extra := suffix.String()
	if extra == "" {
		return
	}
	body := strings.TrimRight(review.OverallMarkdown, "\n")
	review.OverallMarkdown = body + extra
}

func decodeRunManifest(raw []byte) (prepare.Manifest, error) {
	var run prepare.Manifest
	if err := manifests.DecodeJSON(raw, &run); err != nil {
		return prepare.Manifest{}, fail("verify", "run manifest is not JSON")
	}
	if run.SchemaVersion != manifests.RunManifestSchema {
		return prepare.Manifest{}, fail("verify", "run manifest schema is invalid")
	}
	if !artifacts.ValidID(run.RunID) {
		return prepare.Manifest{}, fail("verify", "run manifest identity is invalid")
	}
	if strings.TrimSpace(run.Repository.Owner) == "" || strings.TrimSpace(run.Repository.Name) == "" || run.Repository.ID < 1 {
		return prepare.Manifest{}, fail("verify", "run manifest repository is invalid")
	}
	if run.PullRequest < 1 {
		return prepare.Manifest{}, fail("verify", "run manifest pull request is invalid")
	}
	if !validCommit(run.BaseCommit) || !validCommit(run.HeadCommit) || !validCommit(run.MergeBaseCommit) {
		return prepare.Manifest{}, fail("verify", "run manifest commits are invalid")
	}
	if _, err := reviewer.SelectIDs(run.ProviderIDs()); err != nil {
		return prepare.Manifest{}, fail("verify", "run manifest providers are invalid")
	}
	if _, err := time.Parse(time.RFC3339, run.PreparedAt); err != nil {
		return prepare.Manifest{}, fail("verify", "run manifest timestamp is invalid")
	}
	seen := map[string]struct{}{}
	hasCheckout, hasDiff := false, false
	for _, art := range run.Artifacts {
		if artifacts.ValidRelativePath(art.Path) != nil || art.SizeBytes < 0 || !artifacts.ValidSHA256(art.SHA256) {
			return prepare.Manifest{}, fail("verify", "run manifest artifact metadata is invalid")
		}
		if _, dup := seen[art.Path]; dup {
			return prepare.Manifest{}, fail("verify", "run manifest lists duplicate artifact paths")
		}
		seen[art.Path] = struct{}{}
		switch art.Path {
		case "checkout.tar.gz":
			hasCheckout = true
		case "diff.patch":
			hasDiff = true
		}
	}
	if !hasCheckout || !hasDiff {
		return prepare.Manifest{}, fail("verify", "run manifest is missing required input")
	}
	return run, nil
}

func matchProviderOrder(selected []string, refs []ProviderAttemptRef) error {
	if len(selected) != len(refs) {
		return fail("verify", "provider attempt list does not match the run")
	}
	for i, provider := range selected {
		if refs[i].ReviewerKey() != provider {
			return fail("verify", "provider attempt list does not match the run")
		}
	}
	return nil
}

func linkProvider(req Request, run prepare.Manifest, ref ProviderAttemptRef, provider manifests.ProviderAttempt) error {
	if provider.RunID != req.RunID || provider.Provider != ref.Provider || provider.ReviewerKey() != ref.ReviewerKey() {
		return fail("verify", "provider attempt does not match the finalization request")
	}
	wantPath := manifests.ProviderAttemptPath(provider.Provider, provider.ProviderAttemptID)
	if ref.Attempt.Path != wantPath {
		return fail("verify", "provider attempt path does not match the attempt identity")
	}
	if !provider.UnverifiedInput() && (provider.Input.RunManifestPath != "run-manifest.json" ||
		provider.Input.RunManifestSHA256 != req.RunManifest.SHA256 ||
		provider.Input.RunManifestSizeBytes != req.RunManifest.SizeBytes) {
		return fail("verify", "provider attempt is not linked to the run manifest")
	}
	return nil
}

func linkNormalization(req Request, run prepare.Manifest, providers []manifests.ProviderAttempt, norm manifests.NormalizationAttempt) error {
	if norm.RunID != req.RunID {
		return fail("verify", "normalization attempt does not match the run")
	}
	wantPath := manifests.NormalizationAttemptPath(norm.NormalizationAttemptID)
	if req.NormalizationAttempt == nil || req.NormalizationAttempt.Path != wantPath {
		return fail("verify", "normalization attempt path does not match the attempt identity")
	}
	if norm.SchemaVersion == manifests.NormalizationAttemptSchema && run.Settings != nil {
		selection := run.Settings.Settings.CombinationSelection()
		agent := (normalize.Request{Agent: norm.Agent}).SelectedAgent()
		if agent != selection.Agent || norm.Model != selection.Model || norm.Reasoning != selection.Reasoning {
			return fail("verify", "normalization model does not match the combination selection")
		}
	}
	if norm.Input == nil {
		if norm.Outcome == "success" {
			return fail("verify", "successful normalization attempt is missing input identity")
		}
		return nil
	}
	if norm.Input.RunManifest.Path != "run-manifest.json" ||
		norm.Input.RunManifest.SHA256 != req.RunManifest.SHA256 ||
		norm.Input.RunManifest.SizeBytes != req.RunManifest.SizeBytes {
		return fail("verify", "normalization attempt is not linked to the run manifest")
	}
	diff, err := runArtifact(run, "diff.patch")
	if err != nil {
		return err
	}
	if norm.Input.Diff.Path != "diff.patch" ||
		norm.Input.Diff.SHA256 != diff.SHA256 ||
		norm.Input.Diff.SizeBytes != diff.SizeBytes {
		return fail("verify", "normalization attempt diff identity is invalid")
	}
	if len(norm.Input.Providers) != len(providers) || len(norm.Input.Providers) != len(req.ProviderAttempts) {
		return fail("verify", "normalization attempt provider list does not match the run")
	}
	for i, item := range norm.Input.Providers {
		provider := providers[i]
		ref := req.ProviderAttempts[i]
		if item.Provider != provider.Provider || item.ProviderAttemptID != provider.ProviderAttemptID || item.ReviewerKey() != provider.ReviewerKey() {
			return fail("verify", "normalization attempt provider list does not match the run")
		}
		if item.AttemptManifest.Path != ref.Attempt.Path ||
			item.AttemptManifest.SHA256 != ref.Attempt.SHA256 ||
			item.AttemptManifest.SizeBytes != ref.Attempt.SizeBytes {
			return fail("verify", "normalization attempt is not linked to a provider attempt")
		}
		if provider.NativeOutput == nil {
			if item.NativeOutput != nil {
				return fail("verify", "normalization attempt native output identity is invalid")
			}
			continue
		}
		if item.NativeOutput == nil {
			return fail("verify", "normalization attempt is missing native output identity")
		}
		wantNative := manifests.ProviderOutputPath(provider.Provider, provider.ProviderAttemptID)
		if item.NativeOutput.Path != wantNative ||
			item.NativeOutput.SHA256 != provider.NativeOutput.SHA256 ||
			item.NativeOutput.SizeBytes != provider.NativeOutput.SizeBytes {
			return fail("verify", "normalization attempt native output identity is invalid")
		}
	}
	if norm.ModelInput != nil {
		in := norm.Input.ModelInput
		if in == nil || in.Path != "model-input" ||
			in.SHA256 != norm.ModelInput.SHA256 ||
			in.SizeBytes != norm.ModelInput.SizeBytes {
			return fail("verify", "normalization attempt model input identity is invalid")
		}
	}
	return nil
}

// verifyExtractions revalidates every extraction linked by a v7 normalization
// manifest: identity linkage to the run, provider attempt, native source and
// normalization attempt; every referenced object; and the extraction document
// against the verified source bytes. It returns each finding ID mapped to its
// reviewer key.
func verifyExtractions(ctx context.Context, store artifacts.Store, req Request, run prepare.Manifest, providers []manifests.ProviderAttempt, natives [][]byte, norm manifests.NormalizationAttempt) (map[string]string, error) {
	findings := map[string]string{}
	for i, item := range norm.Input.Providers {
		if item.Extraction == nil {
			continue
		}
		provider := providers[i]
		link := *item.Extraction
		raw, err := getBytes(ctx, store, req.Bucket, req.RunID, manifests.ObjectIdentity(link), maxManifestBytes)
		if err != nil {
			return nil, s3OrVerify(err, "extraction manifest could not be verified")
		}
		m, err := manifests.DecodeExtractionAttempt(raw)
		if err != nil {
			return nil, fail("verify", err.Error())
		}
		if m.RunID != req.RunID || m.Provider != provider.Provider || m.ReviewerID != provider.ReviewerID ||
			m.ProviderAttemptID != provider.ProviderAttemptID || m.NormalizationAttemptID != norm.NormalizationAttemptID {
			return nil, fail("verify", "extraction attempt does not match its reviewer or normalization attempt")
		}
		// Grouping links only recorded extractions, even when it failed; a
		// successful extraction manifest always has input and output.
		if m.Outcome != "success" {
			return nil, fail("verify", "normalization attempt links an unsuccessful extraction")
		}
		if !sameObject(m.Input.RunManifest, req.RunManifest) {
			return nil, fail("verify", "extraction attempt is not linked to the run manifest")
		}
		if !sameObject(m.Input.ProviderAttempt, req.ProviderAttempts[i].Attempt) {
			return nil, fail("verify", "extraction attempt is not linked to the provider attempt")
		}
		if item.NativeOutput == nil || !sameObject(m.Input.Source, manifests.ObjectIdentity(*item.NativeOutput)) {
			return nil, fail("verify", "extraction attempt is not linked to the native review")
		}
		// Runs without a snapshot predate independent stage settings and used
		// the aggregate's shared Codex selection for every extraction.
		model, reasoning, agent := norm.Model, norm.Reasoning, reviewer.Codex
		if run.Settings != nil {
			selection := run.Settings.Settings.NormalizationSelection()
			model, reasoning, agent = selection.Model, selection.Reasoning, selection.Agent
		}
		extractionAgent := (normalize.Request{Agent: m.Agent}).SelectedAgent()
		if extractionAgent != agent || m.Model != model || m.Reasoning != reasoning {
			return nil, fail("verify", "extraction model does not match the normalization selection")
		}
		key := m.ReviewerKey()
		objectPath := func(name string) string { return manifests.ExtractionPath(key, m.NormalizationAttemptID, name) }
		if err := attestVersioned(ctx, store, req, m.Instruction, objectPath(manifests.ExtractionInstructionName)); err != nil {
			return nil, err
		}
		if err := attestRetained(ctx, store, req, m.CallLog, objectPath(manifests.ExtractionCallLogName)); err != nil {
			return nil, err
		}
		if e := m.ExecutionEvidence; e != nil && e.SHA256 != "" {
			if err := getDiscard(ctx, store, req.Bucket, req.RunID, manifests.ObjectIdentity{Path: e.Path, SizeBytes: e.SizeBytes, SHA256: e.SHA256}); err != nil {
				return nil, s3OrVerify(err, "extraction execution evidence could not be verified")
			}
		}
		output, err := retainedBytes(ctx, store, req, m.ExtractionOutput, objectPath(manifests.ExtractionOutputName), normalize.OutputLimitBytes)
		if err != nil {
			return nil, err
		}
		extracted, err := normalize.ValidateExtractionForInstruction(providerSource(run, provider, natives[i]), output, m.Instruction.Version)
		if err != nil {
			return nil, fail("verify", "extraction output failed revalidation")
		}
		for _, finding := range extracted {
			if _, dup := findings[finding.ID]; dup {
				return nil, fail("verify", "extraction finding identity is duplicated")
			}
			findings[finding.ID] = key
		}
	}
	return findings, nil
}

// verifyWarnings attests the protected fidelity warnings and links every
// warning to a verified finding, its reviewer extraction and a verified
// published-group representative. Warnings stay advisory.
func verifyWarnings(ctx context.Context, store artifacts.Store, req Request, norm manifests.NormalizationAttempt, findings map[string]string) ([]manifests.FidelityWarningRecord, error) {
	raw, err := retainedBytes(ctx, store, req, norm.Warnings, manifests.NormalizationWarningsPath(norm.NormalizationAttemptID), manifests.MaxWarningsBytes)
	if err != nil {
		return nil, err
	}
	if raw == nil {
		return nil, fail("verify", "successful normalization attempt is missing fidelity warnings")
	}
	doc, err := manifests.DecodeFidelityWarnings(raw)
	if err != nil {
		return nil, fail("verify", err.Error())
	}
	if doc.RunID != req.RunID || doc.NormalizationAttemptID != norm.NormalizationAttemptID {
		return nil, fail("verify", "fidelity warnings do not match the normalization attempt")
	}
	extractions := map[string]manifests.NormalizationProviderInput{}
	for _, item := range norm.Input.Providers {
		if item.Extraction != nil {
			extractions[item.ReviewerKey()] = item
		}
	}
	for _, w := range doc.Warnings {
		key := manifests.ReviewerKey(w.Provider, w.ReviewerID)
		item, ok := extractions[key]
		if !ok || item.Provider != w.Provider || item.ReviewerID != w.ReviewerID || item.ProviderAttemptID != w.ProviderAttemptID || *item.Extraction != w.Extraction {
			return nil, fail("verify", "fidelity warning is not linked to a verified extraction")
		}
		if findings[w.FindingID] != key {
			return nil, fail("verify", "fidelity warning names an unknown finding")
		}
		if _, ok := findings[w.GroupRepresentative]; !ok {
			return nil, fail("verify", "fidelity warning names an unknown group representative")
		}
	}
	return doc.Warnings, nil
}

func sameObject(link manifests.LinkedObject, ident manifests.ObjectIdentity) bool {
	return link.Path == ident.Path && link.SizeBytes == ident.SizeBytes && link.SHA256 == ident.SHA256
}

func attestRetained(ctx context.Context, store artifacts.Store, req Request, obj *manifests.RetainedObject, path string) error {
	if obj == nil {
		return nil
	}
	if obj.Path != lastPath(path) {
		return fail("verify", "retained output path is invalid")
	}
	if err := getDiscard(ctx, store, req.Bucket, req.RunID, manifests.ObjectIdentity{
		Path: path, SizeBytes: obj.SizeBytes, SHA256: obj.SHA256,
	}); err != nil {
		return s3OrVerify(err, "retained output could not be verified")
	}
	return nil
}

// retainedBytes verifies and returns an optional retained object; nil means
// the manifest references no object (required presence is checked by callers).
func retainedBytes(ctx context.Context, store artifacts.Store, req Request, obj *manifests.RetainedObject, path string, maxSize int64) ([]byte, error) {
	if obj == nil {
		return nil, nil
	}
	if obj.Path != lastPath(path) {
		return nil, fail("verify", "retained output path is invalid")
	}
	body, err := getBytes(ctx, store, req.Bucket, req.RunID, manifests.ObjectIdentity{Path: path, SizeBytes: obj.SizeBytes, SHA256: obj.SHA256}, maxSize)
	if err != nil {
		return nil, s3OrVerify(err, "retained output could not be verified")
	}
	return body, nil
}

func attestVersioned(ctx context.Context, store artifacts.Store, req Request, obj *manifests.VersionedObject, path string) error {
	if obj == nil {
		return nil
	}
	if obj.Path != lastPath(path) {
		return fail("verify", "versioned artifact path is invalid")
	}
	if err := getDiscard(ctx, store, req.Bucket, req.RunID, manifests.ObjectIdentity{
		Path: path, SizeBytes: obj.SizeBytes, SHA256: obj.SHA256,
	}); err != nil {
		return s3OrVerify(err, "versioned artifact could not be verified")
	}
	return nil
}

func lastPath(path string) string {
	if i := strings.LastIndex(path, "/"); i >= 0 {
		return path[i+1:]
	}
	return path
}

func runArtifact(run prepare.Manifest, path string) (manifests.ObjectIdentity, error) {
	for _, art := range run.Artifacts {
		if art.Path == path {
			return manifests.ObjectIdentity{Path: art.Path, SizeBytes: art.SizeBytes, SHA256: art.SHA256}, nil
		}
	}
	return manifests.ObjectIdentity{}, fail("verify", fmt.Sprintf("run manifest is missing %s", path))
}

func getBytes(ctx context.Context, store artifacts.Store, bucket, runID string, ident manifests.ObjectIdentity, maxSize int64) ([]byte, error) {
	if ident.SizeBytes > maxSize {
		return nil, fail("verify", "artifact exceeds the size limit")
	}
	var buf bytes.Buffer
	if err := getVerified(ctx, store, bucket, runID, ident, &buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// s3OrVerify keeps the cause of a verified read so the failure can be
// attributed to one object: S3 service failures keep their allowlisted
// diagnosis (operation, key, code, request ID); checksum, size and other store
// failures name the artifact kind and its run-relative path.
func s3OrVerify(err error, s3Message string) error {
	var fe *Error
	if errors.As(err, &fe) {
		return err
	}
	if message, ok := artifacts.ServiceMessage(err); ok {
		return failCause("s3", message, err)
	}
	var object *objectFailure
	if errors.As(err, &object) {
		return failCause("s3", s3Message+": "+object.path, object.cause)
	}
	return failCause("s3", s3Message, err)
}

// objectFailure attributes a store failure to its validated run-relative path.
type objectFailure struct {
	path  string
	cause error
}

func (e *objectFailure) Error() string { return e.cause.Error() }
func (e *objectFailure) Unwrap() error { return e.cause }

func getDiscard(ctx context.Context, store artifacts.Store, bucket, runID string, ident manifests.ObjectIdentity) error {
	return getVerified(ctx, store, bucket, runID, ident, io.Discard)
}

func getVerified(ctx context.Context, store artifacts.Store, bucket, runID string, ident manifests.ObjectIdentity, dest io.Writer) error {
	key, err := artifacts.RunKey(runID, ident.Path)
	if err != nil {
		return err
	}
	if err := store.GetVerified(ctx, bucket, key, dest, ident.SizeBytes, ident.SHA256); err != nil {
		return &objectFailure{path: ident.Path, cause: err}
	}
	return nil
}

func validCommit(value string) bool {
	if len(value) != 40 {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if c >= '0' && c <= '9' || c >= 'a' && c <= 'f' {
			continue
		}
		return false
	}
	return true
}

// VerifyArtifacts validates the same exact immutable inputs as finalization,
// without opening a database or creating a publisher. Trusted ECS completion
// uses this boundary rather than a second grouping verifier.
func VerifyArtifacts(ctx context.Context, req Request, store artifacts.Store) error {
	if err := ValidateRequest(req); err != nil {
		return err
	}
	_, err := verify(ctx, req, store)
	return err
}
