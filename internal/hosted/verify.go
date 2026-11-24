package hosted

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/aws/aws-sdk-go-v2/service/sfn/types"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/stage"
)

// VerifyFixture checks the committed artifacts of a fixture execution after
// Wait. An execution status alone is not a verdict: Consolidate and Publish
// complete successfully even when they commit a failed aggregate.
//
// A SUCCEEDED execution requires every provider attempt manifest to record the
// outcome its fixture injected, and, when any provider was expected to
// succeed, a successful consolidation manifest (or the explicitly injected
// usage-limit consolidation failure). (All-native-failure runs skip
// consolidation by policy, so no consolidation manifest exists to check.)
//
// With ExpectUnreconciledFailure the execution must instead have failed with
// provider_reconciliation_failed, every provider other than the injected
// uncommitted one must still have its committed manifest, and the injected
// provider must have an authoritatively absent attempt manifest, so the proof
// names which branch went unreconciled.
//
// Failures are failure.Error values whose message names the reason.
type FixtureVerificationFailure struct {
	Phase string
	Cause error
}

func (e *FixtureVerificationFailure) Error() string             { return reviewer.FailureMessage(e.Cause) }
func (e *FixtureVerificationFailure) Unwrap() error             { return e.Cause }
func (e *FixtureVerificationFailure) AuthoredFailure()          {}
func (e *FixtureVerificationFailure) VerificationPhase() string { return e.Phase }

func VerifyFixture(ctx context.Context, store artifacts.Store, started Started, result WaitResult, opts StartOptions) (resultErr error) {
	phase := "validate_fixture"
	defer func() {
		if resultErr != nil {
			resultErr = &FixtureVerificationFailure{Phase: phase, Cause: resultErr}
		}
	}()
	// The verdict mode must match the outcomes Start injected; otherwise a
	// failed execution could be verified against the wrong expectation.
	injectedUncommitted := slices.ContainsFunc(started.Providers, func(work cloudstage.ProviderWork) bool { return work.ProductOutcome == "uncommitted" })
	if !started.Fixture || store == nil || !artifacts.ValidID(started.RunID) || !artifacts.ValidBucket(started.Bucket) || len(started.Providers) == 0 ||
		opts.ExpectUnreconciledFailure != injectedUncommitted {
		return failure.New("fixture verification input is invalid")
	}
	if opts.ExpectUnreconciledFailure {
		phase = "verify_execution"
		if !result.ProvedUnreconciledFailure() {
			return failure.New("fixture unreconciled failure was not proved")
		}
	} else if result.Status != string(types.ExecutionStatusSucceeded) {
		phase = "verify_execution"
		return failure.New("fixture execution did not succeed")
	}
	expectSuccess := false
	for _, work := range started.Providers {
		if work.ProductOutcome == "uncommitted" {
			phase = "verify_uncommitted_provider"
			if err := verifyFixtureUncommitted(ctx, store, started, work); err != nil {
				return err
			}
			continue
		}
		phase = "verify_provider"
		if err := verifyFixtureProvider(ctx, store, started, work); err != nil {
			return err
		}
		expectSuccess = expectSuccess || (work.ProductOutcome == "success" || work.ProductOutcome == "extraction_usage_limit")
	}
	if opts.ExpectUnreconciledFailure || !expectSuccess {
		return nil
	}
	phase = "verify_normalization"
	return verifyFixtureConsolidation(ctx, store, started)
}

// fixtureExpectation maps an injected product outcome to the committed
// provider attempt it must produce.
func fixtureExpectation(productOutcome string) (outcome string, class reviewer.Classification, ok bool) {
	switch productOutcome {
	case "success", "extraction_usage_limit":
		return "success", reviewer.Success, true
	case "usage_limit":
		return "failed", reviewer.UsageLimit, true
	case "native_failed":
		return "failed", reviewer.NativeFailed, true
	case "launch_failed":
		return "failed", reviewer.LaunchFailed, true
	default:
		return "", "", false
	}
}

func verifyFixtureProvider(ctx context.Context, store artifacts.Store, started Started, work cloudstage.ProviderWork) error {
	name := manifests.ReviewerKey(work.Provider, work.ReviewerID)
	outcome, class, ok := fixtureExpectation(work.ProductOutcome)
	if !ok {
		return failure.New("fixture provider outcome is not verifiable: " + name)
	}
	key, err := artifacts.RunKey(started.RunID, manifests.ProviderAttemptPath(work.Provider, work.ProviderAttemptID))
	if err != nil {
		return failure.Wrap("fixture provider identity is invalid: "+name, err)
	}
	raw, err := readManifest(ctx, store, started.Bucket, key)
	if err != nil {
		return manifestReadFailure("fixture provider manifest", name, err)
	}
	manifest, err := manifests.DecodeProviderAttempt(raw)
	if err != nil {
		return failure.Wrap("fixture provider manifest is invalid: "+name, err)
	}
	if manifest.RunID != started.RunID || manifest.Provider != work.Provider || manifest.ProviderAttemptID != work.ProviderAttemptID || manifest.ReviewerKey() != name {
		return failure.New("fixture provider manifest identity mismatch: " + name)
	}
	// A launch failure proves the pre-start path only when the reconciler,
	// not the review container, recorded it.
	if manifest.Outcome != outcome || manifest.Classification != string(class) || (class == reviewer.LaunchFailed) != (manifest.RecordedBy == "orchestration") {
		return failure.New("fixture provider outcome mismatch: " + name)
	}
	if work.ProductOutcome == "extraction_usage_limit" {
		run, err := stage.LoadRunManifest(ctx, store, started.Bucket, started.RunID)
		if err != nil {
			return err
		}
		providers, err := stage.LoadProviderAttempts(ctx, store, started.Bucket, started.RunID, []stage.ProviderAttemptIdentity{{ReviewerID: work.ReviewerID, Provider: work.Provider, AttemptID: work.ProviderAttemptID}})
		if err != nil {
			return err
		}
		_, err = stage.LoadNormalization(ctx, store, started.Bucket, run, providers[0], started.ConsolidationAttemptID)
		var failed *stage.NormalizationLoadError
		if !errors.As(err, &failed) || failed.Reason != stage.NormalizationNotOK || failed.Classification != reviewer.UsageLimit {
			return failure.New("fixture normalization did not retain the injected usage limit")
		}
	}
	return nil
}

// verifyFixtureUncommitted requires confirmed absence of the injected
// provider's attempt manifest. The store's exact-key listing probe decides when
// it has one (with ListBucket scoped to a prefix, S3 answers a read of an
// absent key with 403); otherwise only an S3 not-found counts. Denied or
// failed checks are failures, never absence.
func verifyFixtureUncommitted(ctx context.Context, store artifacts.Store, started Started, work cloudstage.ProviderWork) error {
	name := manifests.ReviewerKey(work.Provider, work.ReviewerID)
	key, err := artifacts.RunKey(started.RunID, manifests.ProviderAttemptPath(work.Provider, work.ProviderAttemptID))
	if err != nil {
		return failure.Wrap("fixture provider identity is invalid: "+name, err)
	}
	found, probed, err := artifacts.ProbeExists(ctx, store, started.Bucket, key)
	if err != nil {
		return failure.Wrap("fixture uncommitted provider manifest could not be checked: "+name, err)
	}
	if !probed {
		_, err := readManifest(ctx, store, started.Bucket, key)
		if err != nil && !artifacts.IsNotFound(err) {
			return failure.Wrap("fixture uncommitted provider manifest could not be checked: "+name, err)
		}
		found = err == nil
	}
	if found {
		return failure.New("fixture uncommitted provider committed a manifest: " + name)
	}
	return nil
}

func verifyFixtureConsolidation(ctx context.Context, store artifacts.Store, started Started) error {
	key, err := artifacts.ConsolidationKey(started.RunID, started.ConsolidationAttemptID, "manifest.json")
	if err != nil {
		return failure.Wrap("fixture consolidation identity is invalid", err)
	}
	raw, err := readManifest(ctx, store, started.Bucket, key)
	if err != nil {
		return manifestReadFailure("fixture consolidation manifest", "", err)
	}
	manifest, err := manifests.DecodeConsolidationAttempt(raw)
	if err != nil {
		return failure.Wrap("fixture consolidation manifest is invalid", err)
	}
	if manifest.RunID != started.RunID || manifest.ConsolidationAttemptID != started.ConsolidationAttemptID {
		return failure.New("fixture consolidation manifest identity mismatch")
	}
	expectLimit := false
	for _, p := range started.Providers {
		expectLimit = expectLimit || p.ProductOutcome == "extraction_usage_limit"
	}
	if expectLimit {
		if manifest.Outcome != "failed" || manifest.Classification != "usage_limit" {
			return failure.New("fixture consolidation did not retain the injected usage limit")
		}
		return nil
	}
	if manifest.Outcome != "success" {
		return failure.New("fixture consolidation failed")
	}
	return nil
}

func readManifest(ctx context.Context, store artifacts.Store, bucket, key string) ([]byte, error) {
	var buf bytes.Buffer
	if _, _, err := store.GetExact(ctx, bucket, key, &buf, artifacts.MaxManifestBytes); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// manifestReadFailure distinguishes an authoritative absence from a read that
// failed; AccessDenied and transport failures are never reported as missing.
func manifestReadFailure(object, name string, err error) error {
	suffix := ""
	if name != "" {
		suffix = ": " + name
	}
	if artifacts.IsNotFound(err) {
		return failure.Wrap(fmt.Sprintf("%s is missing%s", object, suffix), err)
	}
	return failure.Wrap(fmt.Sprintf("%s could not be read%s", object, suffix), err)
}

// ReviewOutcome is one committed component outcome of a live review:
// a reviewer (by reviewer key) or "consolidation". Failure is the committed,
// credential-screened MAR diagnostic.
type ReviewOutcome struct {
	Component      string
	Classification string
	Failure        string
}

// VerifyReview reads the committed outcomes of a SUCCEEDED live execution.
// The workflow also succeeds when a reviewer fails or consolidation commits a
// failed aggregate, which publishes no review, so the execution status alone
// does not show that a complete review was published. The error reports only
// missing, unreadable or mismatched records; a committed failure is an
// outcome whose Classification is not success. Consolidation is skipped by policy
// when no reviewer succeeded, so consolidation is then not read.
func VerifyReview(ctx context.Context, store artifacts.Store, started Started) ([]ReviewOutcome, error) {
	if started.Fixture || store == nil || !artifacts.ValidID(started.RunID) || !artifacts.ValidBucket(started.Bucket) || len(started.Providers) == 0 {
		return nil, failure.New("review verification input is invalid")
	}
	var outcomes []ReviewOutcome
	succeeded := false
	for _, work := range started.Providers {
		name := manifests.ReviewerKey(work.Provider, work.ReviewerID)
		key, err := artifacts.RunKey(started.RunID, manifests.ProviderAttemptPath(work.Provider, work.ProviderAttemptID))
		if err != nil {
			return outcomes, failure.Wrap("reviewer identity is invalid: "+name, err)
		}
		raw, err := readManifest(ctx, store, started.Bucket, key)
		if err != nil {
			return outcomes, manifestReadFailure("reviewer manifest", name, err)
		}
		manifest, err := manifests.DecodeProviderAttempt(raw)
		if err != nil {
			return outcomes, failure.Wrap("reviewer manifest is invalid: "+name, err)
		}
		if manifest.RunID != started.RunID || manifest.Provider != work.Provider || manifest.ProviderAttemptID != work.ProviderAttemptID || manifest.ReviewerKey() != name {
			return outcomes, failure.New("reviewer manifest identity mismatch: " + name)
		}
		succeeded = succeeded || manifest.Outcome == "success"
		outcomes = append(outcomes, ReviewOutcome{Component: name, Classification: manifest.Classification, Failure: manifest.Failure})
	}
	if !succeeded {
		return outcomes, nil
	}
	key, err := artifacts.ConsolidationKey(started.RunID, started.ConsolidationAttemptID, "manifest.json")
	if err != nil {
		return outcomes, failure.Wrap("consolidation identity is invalid", err)
	}
	raw, err := readManifest(ctx, store, started.Bucket, key)
	if err != nil {
		return outcomes, manifestReadFailure("consolidation manifest", "", err)
	}
	manifest, err := manifests.DecodeConsolidationAttempt(raw)
	if err != nil {
		return outcomes, failure.Wrap("consolidation manifest is invalid", err)
	}
	if manifest.RunID != started.RunID || manifest.ConsolidationAttemptID != started.ConsolidationAttemptID {
		return outcomes, failure.New("consolidation manifest identity mismatch")
	}
	return append(outcomes, ReviewOutcome{Component: "normalization", Classification: manifest.Classification, Failure: manifest.Failure}), nil
}
