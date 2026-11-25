package publish

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/agentoutput"
	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
)

type verified struct {
	Run           prepare.Manifest
	Providers     []manifests.ProviderAttempt
	Consolidation *manifests.ConsolidationAttempt
	Review        *findings.Review
	// Attribution is what verification holds about the consolidation
	// attempt: its ID and, when normalization was verified, its findings.
	Attribution    findings.Attribution
	SourceFindings *int
	Publishable    bool
	// Warnings are advisory fidelity judgments linked to verified findings.
	// They never block publication.
	Warnings []manifests.FidelityWarningRecord
}

func verify(ctx context.Context, req Request, store artifacts.Store) (verified, error) {
	loaded, err := stage.LoadPreparedRun(ctx, store, req.Bucket, req.RunID)
	if err != nil {
		message := "run manifest could not be verified"
		if detail := failure.Message(err); detail != "" {
			message += ": " + detail
		}
		return verified{}, s3OrVerify(err, message)
	}
	if loaded.Size != req.RunManifest.SizeBytes || loaded.SHA256 != req.RunManifest.SHA256 {
		return verified{}, s3OrVerify(artifacts.ErrIntegrity, "run manifest could not be verified")
	}
	run, err := decodeRunManifest(loaded.Raw)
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
		attemptID, _ := manifests.ReviewAttemptID(ref.Attempt.Path, ref.Provider, ref.ReviewerKey())
		attempt, err := stage.LoadProviderAttempt(ctx, store, req.Bucket, req.RunID, stage.ProviderAttemptIdentity{
			Provider: ref.Provider, ReviewerID: ref.ReviewerID, AttemptID: attemptID,
		})
		if errors.Is(err, stage.ErrInvalidProviderCommit) {
			return verified{}, failCause("verify", err.Error(), err)
		}
		if err != nil {
			return verified{}, s3OrVerify(&objectFailure{path: ref.Attempt.Path, cause: err}, "provider completion manifest could not be verified")
		}
		if ref.Attempt.Path != attempt.ManifestPath || ref.Attempt.SizeBytes != attempt.ManifestSize || ref.Attempt.SHA256 != attempt.ManifestSHA256 {
			return verified{}, s3OrVerify(&objectFailure{path: ref.Attempt.Path, cause: artifacts.ErrIntegrity}, "provider completion manifest could not be verified")
		}
		provider, native := attempt.Manifest, attempt.NativeBody
		if err := linkProvider(req, run, ref, provider); err != nil {
			return verified{}, err
		}
		if provider.NativeOutput != nil && native == nil {
			native, err = retainedBytes(ctx, store, req, provider.NativeOutput, manifests.ProviderOutputPath(provider.Provider, provider.ProviderAttemptID), findings.NativeBodyLimitBytes)
			if err != nil {
				return verified{}, err
			}
		}
		if provider.RecordedBy == "orchestration" {
			launchRaw, err := getBytes(ctx, store, req.Bucket, req.RunID, manifests.ObjectIdentity(*provider.LaunchEvidence), maxManifestBytes)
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
		if req.ConsolidationAttempt != nil {
			return verified{}, fail("verify", "failed provider attempts cannot have a consolidation manifest")
		}
		return out, nil
	}
	if req.ConsolidationAttempt == nil {
		return verified{}, fail("verify", "successful provider attempts are missing a consolidation manifest")
	}

	commit, ref, err := stage.LoadConsolidateResult(ctx, store, req.Bucket, req.RunID, consolidationAttemptID(req), nil)
	if errors.Is(err, stage.ErrInvalidFindingsCommit) {
		return verified{}, failCause("verify", err.Error(), err)
	}
	if err != nil {
		return verified{}, s3OrVerify(&objectFailure{path: req.ConsolidationAttempt.Path, cause: err}, "consolidation attempt manifest could not be verified")
	}
	if ref != *req.ConsolidationAttempt {
		return verified{}, s3OrVerify(&objectFailure{path: ref.Path, cause: artifacts.ErrIntegrity}, "consolidation attempt manifest could not be verified")
	}
	norm := commit.Manifest
	legacy := ref.Path == manifests.ConsolidationAttemptPath(norm.ConsolidationAttemptID)
	if err := linkConsolidation(req, run, providers, norm); err != nil {
		return verified{}, err
	}
	out.Consolidation = &norm
	if legacy {
		if err := attestVersioned(ctx, store, req, norm.Instruction, manifests.ConsolidationInstructionPath(norm.ConsolidationAttemptID)); err != nil {
			return verified{}, err
		}
		if err := attestVersioned(ctx, store, req, norm.OutputSchema, manifests.ConsolidationSchemaPath(norm.ConsolidationAttemptID)); err != nil {
			return verified{}, err
		}
		if err := attestRetained(ctx, store, req, norm.CallLog, manifests.ConsolidationCallLogPath(norm.ConsolidationAttemptID)); err != nil {
			return verified{}, err
		}
	}
	var reviewerByFinding map[string]string
	if norm.Input != nil {
		reviewerByFinding, err = verifyNormalizations(ctx, store, req, run, providers, natives, norm)
		if err != nil {
			return verified{}, err
		}
		if reviewerByFinding != nil {
			count := len(reviewerByFinding)
			out.SourceFindings = &count
		}
	}
	if norm.Outcome != "success" {
		return out, nil
	}
	out.Warnings, err = verifyWarnings(ctx, store, req, norm, reviewerByFinding, commit.Warnings)
	if err != nil {
		return verified{}, err
	}
	if norm.ConsolidatedOutput == nil {
		return verified{}, fail("verify", "successful consolidation attempt is missing output")
	}
	normalized := commit.Output
	if legacy {
		normalized, err = getBytes(ctx, store, req.Bucket, req.RunID, manifests.ObjectIdentity{
			Path:      manifests.ConsolidationOutputPath(norm.ConsolidationAttemptID),
			SizeBytes: norm.ConsolidatedOutput.SizeBytes,
			SHA256:    norm.ConsolidatedOutput.SHA256,
		}, findings.OutputLimitBytes)
		if err != nil {
			return verified{}, s3OrVerify(err, "consolidated output could not be verified")
		}
	}
	if reviewer.ContainsCredential(normalized) {
		return verified{}, fail("verify", "consolidated output contained a credential and was discarded")
	}
	out.Attribution = findings.Attribution{AttemptID: norm.ConsolidationAttemptID}
	if reviewerByFinding != nil {
		out.Attribution.IsFinding = func(id string) bool { _, ok := reviewerByFinding[id]; return ok }
	}
	review, err := findings.RevalidateAttempt(normalized, out.Attribution)
	if err != nil {
		return verified{}, fail("verify", "consolidated output failed canonical revalidation")
	}
	if err := requireCurrentReview(review, run, providers); err != nil {
		return verified{}, err
	}
	out.Review = &review
	out.Publishable = true
	return out, nil
}

// requireCurrentReview checks a v7 host-rendered review against verified
// reviewer outcomes without rewriting it: one COMMENT publication that names
// every unavailable reviewer.
func requireCurrentReview(review findings.Review, run prepare.Manifest, providers []manifests.ProviderAttempt) error {
	if review.Event != findings.EventComment {
		return fail("verify", "consolidated output is not a COMMENT review")
	}
	for _, provider := range providers {
		if provider.Outcome == "success" && provider.NativeOutput != nil {
			continue
		}
		if !strings.Contains(review.OverallMarkdown, availabilityLine(run, provider)) {
			return fail("verify", "consolidated output omits a verified unavailable reviewer")
		}
	}
	return nil
}

// The diagnostic is optional presentation; the guidance sentence is the
// verified availability statement.
func availabilityLine(run prepare.Manifest, provider manifests.ProviderAttempt) string {
	return providerSource(run, provider, nil).UnavailableSentence()
}

// providerSource mirrors the consolidation stage's source: the model selection
// comes from run.AttemptSelection, so an attempt that failed before resolving
// its settings is named by the run's configured selection, never a guess.
func providerSource(run prepare.Manifest, provider manifests.ProviderAttempt, body []byte) findings.ProviderSource {
	model, reasoning, intensity := run.AttemptSelection(provider)
	return findings.ProviderSource{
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
		return fail("verify", "provider attempt does not match the publication request")
	}
	id, ok := manifests.ReviewAttemptID(ref.Attempt.Path, ref.Provider, ref.ReviewerKey())
	if !ok || id != provider.ProviderAttemptID {
		return fail("verify", "provider attempt path does not match the attempt identity")
	}
	if !provider.UnverifiedInput() && (provider.Input.RunManifestPath != "run-manifest.json" ||
		provider.Input.RunManifestSHA256 != req.RunManifest.SHA256 ||
		provider.Input.RunManifestSizeBytes != req.RunManifest.SizeBytes) {
		return fail("verify", "provider attempt is not linked to the run manifest")
	}
	return nil
}

func linkConsolidation(req Request, run prepare.Manifest, providers []manifests.ProviderAttempt, norm manifests.ConsolidationAttempt) error {
	if norm.RunID != req.RunID {
		return fail("verify", "consolidation attempt does not match the run")
	}
	if req.ConsolidationAttempt == nil || !manifests.IsConsolidateCommit(req.ConsolidationAttempt.Path, norm.ConsolidationAttemptID) {
		return fail("verify", "consolidation attempt path does not match the attempt identity")
	}
	if run.Settings != nil {
		selection := run.Settings.Settings.ConsolidateSelection()
		agent := norm.Agent
		if agent != selection.Agent || norm.Model != selection.Model || norm.Reasoning != selection.Reasoning {
			return fail("verify", "consolidation model does not match the consolidation selection")
		}
	}
	if norm.Input == nil {
		if norm.Outcome == "success" {
			return fail("verify", "successful consolidation attempt is missing input identity")
		}
		return nil
	}
	if norm.Input.RunManifest.Path != "run-manifest.json" ||
		norm.Input.RunManifest.SHA256 != req.RunManifest.SHA256 ||
		norm.Input.RunManifest.SizeBytes != req.RunManifest.SizeBytes {
		return fail("verify", "consolidation attempt is not linked to the run manifest")
	}
	diff, err := runArtifact(run, "diff.patch")
	if err != nil {
		return err
	}
	if norm.Input.Diff.Path != "diff.patch" ||
		norm.Input.Diff.SHA256 != diff.SHA256 ||
		norm.Input.Diff.SizeBytes != diff.SizeBytes {
		return fail("verify", "consolidation attempt diff identity is invalid")
	}
	if len(norm.Input.Providers) != len(providers) || len(norm.Input.Providers) != len(req.ProviderAttempts) {
		return fail("verify", "consolidation attempt provider list does not match the run")
	}
	for i, item := range norm.Input.Providers {
		provider := providers[i]
		ref := req.ProviderAttempts[i]
		if item.Provider != provider.Provider || item.ProviderAttemptID != provider.ProviderAttemptID || item.ReviewerKey() != provider.ReviewerKey() {
			return fail("verify", "consolidation attempt provider list does not match the run")
		}
		if item.AttemptManifest.Path != ref.Attempt.Path ||
			item.AttemptManifest.SHA256 != ref.Attempt.SHA256 ||
			item.AttemptManifest.SizeBytes != ref.Attempt.SizeBytes {
			return fail("verify", "consolidation attempt is not linked to a provider attempt")
		}
		if provider.NativeOutput == nil {
			if item.NativeOutput != nil {
				return fail("verify", "consolidation attempt native output identity is invalid")
			}
			continue
		}
		if item.NativeOutput == nil {
			return fail("verify", "consolidation attempt is missing native output identity")
		}
		wantNative := manifests.NativeSourcePath(ref.Attempt.Path, provider.Provider, provider.ProviderAttemptID)
		if item.NativeOutput.Path != wantNative ||
			item.NativeOutput.SHA256 != provider.NativeOutput.SHA256 ||
			item.NativeOutput.SizeBytes != provider.NativeOutput.SizeBytes {
			return fail("verify", "consolidation attempt native output identity is invalid")
		}
	}

	return nil
}

// verifyNormalizations revalidates every normalization linked by a v7 consolidation
// manifest: identity linkage to the run, provider attempt, native source and
// consolidation attempt; every referenced object; and the normalization document
// against the verified source bytes. It returns each finding ID mapped to its
// reviewer key.
func verifyNormalizations(ctx context.Context, store artifacts.Store, req Request, run prepare.Manifest, providers []manifests.ProviderAttempt, natives [][]byte, norm manifests.ConsolidationAttempt) (map[string]string, error) {
	reviewerByFinding := map[string]string{}
	for i, item := range norm.Input.Providers {
		if item.Normalization == nil {
			continue
		}
		provider := providers[i]
		link := *item.Normalization
		id := stage.NormalizationIdentity{RunID: req.RunID, ReviewerID: provider.ReviewerID, Provider: provider.Provider, ProviderAttemptID: provider.ProviderAttemptID, ConsolidationAttemptID: norm.ConsolidationAttemptID}
		commit, ref, err := stage.LoadNormalizeResult(ctx, store, req.Bucket, id)
		if errors.Is(err, stage.ErrInvalidFindingsCommit) {
			return nil, failCause("verify", "normalization manifest could not be verified: "+err.Error(), err)
		}
		if err != nil {
			return nil, s3OrVerify(&objectFailure{path: link.Path, cause: err}, "normalization manifest could not be verified")
		}
		if !sameObject(link, ref) {
			return nil, s3OrVerify(&objectFailure{path: link.Path, cause: artifacts.ErrIntegrity}, "normalization manifest could not be verified")
		}
		m := commit.Manifest
		if m.RunID != req.RunID || m.Provider != provider.Provider || m.ReviewerID != provider.ReviewerID ||
			m.ProviderAttemptID != provider.ProviderAttemptID || m.ConsolidationAttemptID != norm.ConsolidationAttemptID {
			return nil, fail("verify", "normalization attempt does not match its reviewer or consolidation attempt")
		}
		// Consolidation links only recorded normalization results, even when it failed; a
		// successful normalization manifest always has input and output.
		if m.Outcome != "success" {
			return nil, fail("verify", "consolidation attempt links an unsuccessful normalization")
		}
		if !sameObject(m.Input.RunManifest, req.RunManifest) {
			return nil, fail("verify", "normalization attempt is not linked to the run manifest")
		}
		if !sameObject(m.Input.ProviderAttempt, req.ProviderAttempts[i].Attempt) {
			return nil, fail("verify", "normalization attempt is not linked to the provider attempt")
		}
		if item.NativeOutput == nil || !sameObject(m.Input.Source, manifests.ObjectIdentity(*item.NativeOutput)) {
			return nil, fail("verify", "normalization attempt is not linked to the native review")
		}
		// Current fixture and canary runs omit account settings and use the
		// aggregate's default Codex selection for Normalize.
		model, reasoning, agent := norm.Model, norm.Reasoning, reviewer.Codex
		if run.Settings != nil {
			selection := run.Settings.Settings.NormalizeSelection()
			model, reasoning, agent = selection.Model, selection.Reasoning, selection.Agent
		}
		normalizationAgent := m.Agent
		if normalizationAgent != agent || m.Model != model || m.Reasoning != reasoning {
			return nil, fail("verify", "normalization model does not match the normalization selection")
		}
		key := m.ReviewerKey()
		output := commit.Findings
		if ref.Path == manifests.NormalizationAttemptPath(key, m.ConsolidationAttemptID) {
			objectPath := func(name string) string { return manifests.NormalizationPath(key, m.ConsolidationAttemptID, name) }
			if err := attestVersioned(ctx, store, req, m.Instruction, objectPath(manifests.NormalizationInstructionName)); err != nil {
				return nil, err
			}
			if err := attestRetained(ctx, store, req, m.CallLog, objectPath(manifests.NormalizationCallLogName)); err != nil {
				return nil, err
			}
			if e := m.ExecutionEvidence; e != nil && e.SHA256 != "" {
				ref := manifests.ObjectIdentity{Path: e.Path, SizeBytes: e.SizeBytes, SHA256: e.SHA256}
				var body bytes.Buffer
				parts := strings.HasPrefix(e.Path, objectPath(agentoutput.Folder))
				var dest io.Writer = io.Discard
				if parts {
					dest = &body
				}
				if err := getVerified(ctx, store, req.Bucket, req.RunID, ref, dest); err != nil {
					return nil, s3OrVerify(err, "normalization execution evidence could not be verified")
				}
				if parts {
					if err := agentoutput.VerifyTerminal(e.Path, body.Bytes(), e.Complete); err != nil {
						return nil, failCause("verify", "normalization execution evidence is invalid", err)
					}
				}
			}
			output, err = retainedBytes(ctx, store, req, m.NormalizationOutput, objectPath(manifests.NormalizationOutputName), findings.OutputLimitBytes)
			if err != nil {
				return nil, err
			}
		}
		normalized, err := findings.ValidateNormalizationForInstruction(providerSource(run, provider, natives[i]), output, m.Instruction.Version)
		if err != nil {
			return nil, fail("verify", "normalization output failed revalidation")
		}
		for _, finding := range normalized {
			if _, dup := reviewerByFinding[finding.ID]; dup {
				return nil, fail("verify", "normalization finding identity is duplicated")
			}
			reviewerByFinding[finding.ID] = key
		}
	}
	return reviewerByFinding, nil
}

// verifyWarnings attests the protected fidelity warnings and links every
// warning to a verified finding, its reviewer normalization and a verified
// published-group representative. Warnings stay advisory.
func verifyWarnings(ctx context.Context, store artifacts.Store, req Request, norm manifests.ConsolidationAttempt, findings map[string]string, raw []byte) ([]manifests.FidelityWarningRecord, error) {
	if raw == nil {
		var err error
		raw, err = retainedBytes(ctx, store, req, norm.Warnings, manifests.ConsolidationWarningsPath(norm.ConsolidationAttemptID), manifests.MaxWarningsBytes)
		if err != nil {
			return nil, err
		}
	}
	if raw == nil {
		return nil, fail("verify", "successful consolidation attempt is missing fidelity warnings")
	}
	doc, err := manifests.DecodeFidelityWarnings(raw)
	if err != nil {
		return nil, fail("verify", err.Error())
	}
	if doc.RunID != req.RunID || doc.ConsolidationAttemptID != norm.ConsolidationAttemptID {
		return nil, fail("verify", "fidelity warnings do not match the consolidation attempt")
	}
	normalizations := map[string]manifests.ConsolidationProviderInput{}
	for _, item := range norm.Input.Providers {
		if item.Normalization != nil {
			normalizations[item.ReviewerKey()] = item
		}
	}
	for _, w := range doc.Warnings {
		if err := ValidateWarningLinks(w, normalizations, findings); err != nil {
			return nil, err
		}
	}
	return doc.Warnings, nil
}

// ValidateWarningLinks verifies one warning against the verified normalization results
// and findings of its consolidation attempt.
func ValidateWarningLinks(w manifests.FidelityWarningRecord, normalizations map[string]manifests.ConsolidationProviderInput, findings map[string]string) error {
	key := manifests.ReviewerKey(w.Provider, w.ReviewerID)
	item, ok := normalizations[key]
	if !ok || item.Normalization == nil || item.Provider != w.Provider || item.ReviewerID != w.ReviewerID || item.ProviderAttemptID != w.ProviderAttemptID || *item.Normalization != w.Normalization {
		return fail("verify", "fidelity warning is not linked to a verified normalization")
	}
	if findings[w.FindingID] != key {
		return fail("verify", "fidelity warning names an unknown finding")
	}
	if _, ok := findings[w.GroupRepresentative]; !ok {
		return fail("verify", "fidelity warning names an unknown group representative")
	}
	return nil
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

// VerifyArtifacts validates the same exact immutable inputs as publication,
// without opening a database or creating a publisher. Trusted ECS completion
// uses this boundary rather than a second consolidation verifier.
func VerifyArtifacts(ctx context.Context, req Request, store artifacts.Store) error {
	if err := ValidateRequest(req); err != nil {
		return err
	}
	_, err := verify(ctx, req, store)
	return err
}
