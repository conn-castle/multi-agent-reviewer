package publish

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

const maxManifestBytes = 1 << 20

// Request names immutable run, provider, and consolidation identities.
type Request struct {
	Bucket               string                    `json:"bucket"`
	RunID                string                    `json:"run_id"`
	RunManifest          manifests.ObjectIdentity  `json:"run_manifest"`
	ProviderAttempts     []ProviderAttemptRef      `json:"provider_attempts"`
	ConsolidationAttempt *manifests.ObjectIdentity `json:"normalization_attempt,omitempty"`
}

func consolidationAttemptID(req Request) string {
	if req.ConsolidationAttempt == nil {
		return ""
	}
	path := req.ConsolidationAttempt.Path
	for _, prefix := range []string{"normalization/", "consolidate/"} {
		relative, ok := strings.CutPrefix(path, prefix)
		if !ok {
			continue
		}
		id, _, _ := strings.Cut(relative, "/")
		if artifacts.ValidID(id) && manifests.IsConsolidateCommit(path, id) {
			return id
		}
	}
	return ""
}

// ProviderAttemptRef names one committed provider completion manifest.
type ProviderAttemptRef struct {
	ReviewerID string                   `json:"reviewer_id,omitempty"`
	Provider   string                   `json:"provider"`
	Attempt    manifests.ObjectIdentity `json:"attempt"`
}

func (p ProviderAttemptRef) ReviewerKey() string {
	return manifests.ReviewerKey(p.Provider, p.ReviewerID)
}

// EncodeRequest writes a retryable publication request.
func EncodeRequest(req Request) ([]byte, error) {
	if err := ValidateRequest(req); err != nil {
		return nil, err
	}
	raw, err := json.MarshalIndent(req, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("publication request could not be encoded")
	}
	return append(raw, '\n'), nil
}

// DecodeRequest strictly decodes a publication request.
func DecodeRequest(raw []byte) (Request, error) {
	var req Request
	if err := manifests.DecodeJSON(raw, &req); err != nil {
		return Request{}, fail("request", "publication request is invalid")
	}
	if err := ValidateRequest(req); err != nil {
		return Request{}, err
	}
	return req, nil
}

// ValidateRequest checks identities only. Repository identity comes from S3.
func ValidateRequest(req Request) error {
	if !artifacts.ValidBucket(req.Bucket) {
		return fail("request", "S3 bucket name is invalid")
	}
	if !artifacts.ValidID(req.RunID) {
		return fail("request", "run id is invalid")
	}
	if err := validateIdentity(req.RunManifest, "run-manifest.json", maxManifestBytes); err != nil {
		return fail("request", "run manifest identity is invalid")
	}
	if len(req.ProviderAttempts) < 1 {
		return fail("request", "provider attempt list is invalid")
	}
	seen := map[string]struct{}{}
	for _, item := range req.ProviderAttempts {
		if _, dup := seen[item.ReviewerKey()]; dup {
			return fail("request", "provider attempt list is invalid")
		}
		seen[item.ReviewerKey()] = struct{}{}
		if _, err := reviewer.SelectIDs([]string{item.Provider}); err != nil {
			return fail("request", "provider is invalid")
		}
		if _, ok := manifests.ReviewAttemptID(item.Attempt.Path, item.Provider, item.ReviewerKey()); !ok {
			return fail("request", "provider attempt path is invalid")
		}
		limit := int64(maxManifestBytes)
		if strings.HasSuffix(item.Attempt.Path, "/"+manifests.ReviewResultFile) {
			limit = manifests.MaxReviewResultBytes
		}
		if err := validateIdentity(item.Attempt, item.Attempt.Path, limit); err != nil {
			return fail("request", "provider attempt identity is invalid")
		}
	}
	if req.ConsolidationAttempt != nil {
		attemptID := consolidationAttemptID(req)
		if attemptID == "" {
			return fail("request", "consolidation attempt path is invalid")
		}
		limit := int64(maxManifestBytes)
		if req.ConsolidationAttempt.Path == manifests.ConsolidateResultPath(attemptID) {
			limit = manifests.MaxFindingsResultBytes
		}
		if err := validateIdentity(*req.ConsolidationAttempt, req.ConsolidationAttempt.Path, limit); err != nil {
			return fail("request", "consolidation attempt identity is invalid")
		}
	}
	return nil
}

func validateIdentity(id manifests.ObjectIdentity, wantPath string, maxSize int64) error {
	if artifacts.ValidRelativePath(id.Path) != nil || id.Path != wantPath {
		return fmt.Errorf("identity path is invalid")
	}
	if id.SizeBytes < 1 || id.SizeBytes > maxSize || !artifacts.ValidSHA256(id.SHA256) {
		return fmt.Errorf("identity metadata is invalid")
	}
	return nil
}
