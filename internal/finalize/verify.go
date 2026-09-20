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
		if err := attestRetained(ctx, store, req, provider.NativeOutput, manifests.ProviderOutputPath(provider.Provider, provider.ProviderAttemptID)); err != nil {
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
	if norm.Outcome != "success" {
		return out, nil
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
	appendVerifiedProviderAvailability(&review, providers)
	out.Review = &review
	out.Publishable = true
	return out, nil
}

func appendVerifiedProviderAvailability(review *normalize.Review, providers []manifests.ProviderAttempt) {
	if review == nil {
		return
	}
	var suffix strings.Builder
	for _, provider := range providers {
		if provider.Outcome == "success" && provider.NativeOutput != nil {
			continue
		}
		source := normalize.ProviderSource{
			ReviewerID:      provider.ReviewerID,
			Label:           provider.ReviewerLabel,
			Reasoning:       provider.Reasoning,
			ReviewIntensity: provider.ReviewIntensity,
			Model:           provider.Model,
			Provider:        provider.Provider,
		}
		line := fmt.Sprintf("%s unavailable (%s).", source.DisplayName(), provider.Classification)
		if strings.Contains(review.OverallMarkdown, line) {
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
	hasCheckout, hasDiff, hasContext := false, false, false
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
		case "context/README.md":
			hasContext = true
		}
	}
	if !hasCheckout || !hasDiff || !hasContext {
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
		if norm.Input.ModelInput.Path != "model-input" ||
			norm.Input.ModelInput.SHA256 != norm.ModelInput.SHA256 ||
			norm.Input.ModelInput.SizeBytes != norm.ModelInput.SizeBytes {
			return fail("verify", "normalization attempt model input identity is invalid")
		}
	}
	return nil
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
		return fail("s3", "retained output could not be verified")
	}
	return nil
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
		return fail("s3", "versioned artifact could not be verified")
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

func s3OrVerify(err error, s3Message string) error {
	var fe *Error
	if errors.As(err, &fe) {
		return err
	}
	if message, ok := artifacts.ServiceMessage(err); ok {
		return failCause("s3", message, err)
	}
	return failCause("s3", s3Message, err)
}

func getDiscard(ctx context.Context, store artifacts.Store, bucket, runID string, ident manifests.ObjectIdentity) error {
	return getVerified(ctx, store, bucket, runID, ident, io.Discard)
}

func getVerified(ctx context.Context, store artifacts.Store, bucket, runID string, ident manifests.ObjectIdentity, dest io.Writer) error {
	key, err := artifacts.RunKey(runID, ident.Path)
	if err != nil {
		return err
	}
	return store.GetVerified(ctx, bucket, key, dest, ident.SizeBytes, ident.SHA256)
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
