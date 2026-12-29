package stage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

type findingsOutcome struct {
	class     reviewer.Classification
	exitCode  *int
	signal    string
	discarded *DiscardedObject
	err       error
}

func classifyFindings(scope string, inspected *findings.InspectedRaw, err error) findingsOutcome {
	out := findingsOutcome{class: reviewer.Classify(err), err: err}
	var classified *reviewer.Error
	var digest string
	if errors.As(err, &classified) {
		out.exitCode, out.signal = classified.ExitCode, classified.Signal
		digest = classified.DiscardedSHA256
	}
	if out.class != reviewer.CredentialDetected {
		return out
	}
	if digest == "" && inspected != nil && artifacts.ValidSHA256(inspected.SHA256) {
		digest = inspected.SHA256
	}
	if digest != "" {
		out.discarded = &DiscardedObject{SHA256: digest, Reason: string(out.class)}
		return out
	}
	output := "Normalize result"
	if scope == manifests.ScopeAggregate {
		output = "Consolidate output"
	}
	out.class = reviewer.InvalidOutput
	out.err = reviewer.WithSecondary(Classified(scope, out.class, "output", "MAR discarded the "+output+" because it appeared to contain a credential, but could not record which output it discarded"), err)
	return out
}

func putFindingsResult(ctx context.Context, store artifacts.Store, bucket, runID, path string, encode func(context.Context) ([]byte, error)) (int64, string, error) {
	raw, err := encode(ctx)
	if err != nil {
		return 0, "", err
	}
	key, err := artifacts.RunKey(runID, path)
	if err != nil {
		return 0, "", err
	}
	size, sum := artifacts.HashBytes(raw)
	if err := store.PutImmutable(ctx, bucket, key, bytes.NewReader(raw), size, sum, "application/gzip"); err != nil {
		return 0, "", err
	}
	return size, sum, nil
}

type findingsRead func(context.Context, artifacts.Store, string, string, func(io.Reader) error) (int64, string, error)

func readFindingsPrefix(ctx context.Context, store artifacts.Store, bucket, key string, parse func(io.Reader) error) (int64, string, error) {
	if stream, ok := store.(interface {
		ReadObjectPrefix(context.Context, string, string, int64, func(io.Reader) error) (int64, string, error)
	}); ok {
		return stream.ReadObjectPrefix(ctx, bucket, key, manifests.MaxFindingsResultBytes, parse)
	}
	return readVerifiedFindings(ctx, store, bucket, key, parse)
}

func readVerifiedFindings(ctx context.Context, store artifacts.Store, bucket, key string, parse func(io.Reader) error) (int64, string, error) {
	var decodeErr error
	size, sum, err := artifacts.ReadExact(ctx, store, bucket, key, manifests.MaxFindingsResultBytes, func(body io.Reader) {
		decodeErr = parse(body)
	})
	if err == nil {
		err = decodeErr
	}
	return size, sum, err
}

func LoadNormalizeManifest(ctx context.Context, store artifacts.Store, bucket string, id NormalizationIdentity) (manifests.NormalizeResult, manifests.ObjectIdentity, error) {
	var r manifests.NormalizeResult
	ref, err := loadNormalize(ctx, store, bucket, id, &r.Manifest, readFindingsPrefix, func(body io.Reader) error {
		var err error
		r.Manifest, err = manifests.ReadNormalizeManifest(body)
		return err
	})
	return r, ref, err
}

func LoadNormalizeResult(ctx context.Context, store artifacts.Store, bucket string, id NormalizationIdentity) (manifests.NormalizeResult, manifests.ObjectIdentity, error) {
	var r manifests.NormalizeResult
	ref, err := loadNormalize(ctx, store, bucket, id, &r.Manifest, readVerifiedFindings, func(body io.Reader) error {
		var err error
		r, err = manifests.ReadNormalizeResult(body)
		return err
	})
	return r, ref, err
}

func loadNormalize(ctx context.Context, store artifacts.Store, bucket string, id NormalizationIdentity, m *manifests.NormalizationAttempt, read findingsRead, parse func(io.Reader) error) (manifests.ObjectIdentity, error) {
	if err := id.Validate(); err != nil {
		return manifests.ObjectIdentity{}, err
	}
	ref, err := loadFindingsCommit(ctx, store, bucket, id.RunID,
		manifests.NormalizeResultPath(id.ReviewerKey(), id.ConsolidationAttemptID), read, parse)
	if err == nil && !sameNormalizationIdentity(*m, id) {
		err = fmt.Errorf("%w: Normalize result does not match its reviewer or consolidation attempt", ErrInvalidFindingsCommit)
	}
	return ref, err
}

func LoadConsolidateManifest(ctx context.Context, store artifacts.Store, bucket, runID, attemptID string) (manifests.ConsolidateResult, manifests.ObjectIdentity, error) {
	var r manifests.ConsolidateResult
	ref, err := loadConsolidate(ctx, store, bucket, runID, attemptID, &r.Manifest, readFindingsPrefix, func(body io.Reader) error {
		var err error
		r.Manifest, err = manifests.ReadConsolidateManifest(body)
		return err
	})
	return r, ref, err
}

// LoadConsolidateWarnings extends the prefix read through the warnings member.
func LoadConsolidateWarnings(ctx context.Context, store artifacts.Store, bucket, runID, attemptID string) (manifests.ConsolidateResult, manifests.ObjectIdentity, error) {
	var r manifests.ConsolidateResult
	ref, err := loadConsolidate(ctx, store, bucket, runID, attemptID, &r.Manifest, readFindingsPrefix, func(body io.Reader) error {
		var err error
		r.Manifest, r.Warnings, err = manifests.ReadConsolidateWarnings(body)
		return err
	})
	return r, ref, err
}

// LoadConsolidateResult verifies the compressed identity and all embedded
// members. If supplied, newVisitor creates fresh state for each read attempt.
func LoadConsolidateResult(ctx context.Context, store artifacts.Store, bucket, runID, attemptID string, newVisitor func() func(findings.CallRecord) error) (manifests.ConsolidateResult, manifests.ObjectIdentity, error) {
	var r manifests.ConsolidateResult
	ref, err := loadConsolidate(ctx, store, bucket, runID, attemptID, &r.Manifest, readVerifiedFindings, func(body io.Reader) error {
		var err error
		var visit func(findings.CallRecord) error
		if newVisitor != nil {
			visit = newVisitor()
		}
		r, err = manifests.ReadConsolidateResult(body, visit)
		return err
	})
	return r, ref, err
}

func loadConsolidate(ctx context.Context, store artifacts.Store, bucket, runID, attemptID string, m *manifests.ConsolidationAttempt, read findingsRead, parse func(io.Reader) error) (manifests.ObjectIdentity, error) {
	if !artifacts.ValidID(attemptID) {
		return manifests.ObjectIdentity{}, fmt.Errorf("consolidate attempt identity is invalid")
	}
	ref, err := loadFindingsCommit(ctx, store, bucket, runID, manifests.ConsolidateResultPath(attemptID), read, parse)
	if err == nil && (m.RunID != runID || m.ConsolidationAttemptID != attemptID) {
		err = fmt.Errorf("%w: Consolidate result does not match the selected attempt", ErrInvalidFindingsCommit)
	}
	return ref, err
}

var ErrInvalidFindingsCommit = errors.New("the saved result is not valid")

func loadFindingsCommit(ctx context.Context, store artifacts.Store, bucket, runID, path string, read findingsRead, parse func(io.Reader) error) (manifests.ObjectIdentity, error) {
	var ref manifests.ObjectIdentity
	if store == nil {
		return ref, fmt.Errorf("artifact store is unavailable")
	}
	err := withProviderCommit(ctx, store, bucket, runID, path, func(key string) error {
		size, sum, err := read(ctx, store, bucket, key, func(body io.Reader) error {
			if err := parse(body); err != nil {
				return fmt.Errorf("%w: %w", ErrInvalidFindingsCommit, err)
			}
			return nil
		})
		if err == nil {
			ref = manifests.ObjectIdentity{Path: path, SizeBytes: size, SHA256: sum}
		}
		return err
	})
	return ref, err
}
