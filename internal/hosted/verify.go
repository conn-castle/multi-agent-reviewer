package hosted

import (
	"bytes"
	"context"
	"fmt"
	"slices"

	"github.com/aws/aws-sdk-go-v2/service/sfn/types"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// VerifyFixture checks the committed artifacts of a fixture execution after
// Wait. An execution status alone is not a verdict: grouping and finalize
// complete successfully even when they commit a failed aggregate.
//
// A SUCCEEDED execution requires every provider attempt manifest to record the
// outcome its fixture injected, and, when any provider was expected to
// succeed, a successful normalization manifest. (All-native-failure runs skip
// grouping by policy, so no normalization manifest exists to check.)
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
		expectSuccess = expectSuccess || work.ProductOutcome == "success"
	}
	if opts.ExpectUnreconciledFailure || !expectSuccess {
		return nil
	}
	phase = "verify_normalization"
	return verifyFixtureNormalization(ctx, store, started)
}

// fixtureExpectation maps an injected product outcome to the committed
// provider attempt it must produce.
func fixtureExpectation(productOutcome string) (outcome string, class reviewer.Classification, ok bool) {
	switch productOutcome {
	case "success":
		return "success", reviewer.Success, true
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
	raw, err := readFixtureManifest(ctx, store, started.Bucket, key)
	if err != nil {
		return fixtureReadFailure("fixture provider manifest", name, err)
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
		_, err := readFixtureManifest(ctx, store, started.Bucket, key)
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

func verifyFixtureNormalization(ctx context.Context, store artifacts.Store, started Started) error {
	key, err := artifacts.NormalizationKey(started.RunID, started.NormalizationAttemptID, "manifest.json")
	if err != nil {
		return failure.Wrap("fixture normalization identity is invalid", err)
	}
	raw, err := readFixtureManifest(ctx, store, started.Bucket, key)
	if err != nil {
		return fixtureReadFailure("fixture normalization manifest", "", err)
	}
	manifest, err := manifests.DecodeNormalizationAttempt(raw)
	if err != nil {
		return failure.Wrap("fixture normalization manifest is invalid", err)
	}
	if manifest.RunID != started.RunID || manifest.NormalizationAttemptID != started.NormalizationAttemptID {
		return failure.New("fixture normalization manifest identity mismatch")
	}
	if manifest.Outcome != "success" {
		return failure.New("fixture normalization failed")
	}
	return nil
}

func readFixtureManifest(ctx context.Context, store artifacts.Store, bucket, key string) ([]byte, error) {
	var buf bytes.Buffer
	if _, _, err := store.GetExact(ctx, bucket, key, &buf, artifacts.MaxManifestBytes); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// fixtureReadFailure distinguishes an authoritative absence from a read that
// failed; AccessDenied and transport failures are never reported as missing.
func fixtureReadFailure(object, name string, err error) error {
	suffix := ""
	if name != "" {
		suffix = ": " + name
	}
	if artifacts.IsNotFound(err) {
		return failure.Wrap(fmt.Sprintf("%s is missing%s", object, suffix), err)
	}
	return failure.Wrap(fmt.Sprintf("%s could not be read%s", object, suffix), err)
}
