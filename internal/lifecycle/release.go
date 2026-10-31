package lifecycle

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/install"
)

const Protocol = "mar-lifecycle/1"

var hashPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)
var digestPattern = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)

// Compatibility is a sidecar; adding it never changes historical Bundle.IDs.
type Compatibility struct {
	Protocol         string                 `json:"protocol"`
	BundleID         string                 `json:"bundle_id"`
	ReleaseSHA       string                 `json:"release_sha256"`
	WorkerSHA        string                 `json:"worker_sha256"`
	ControllerDigest string                 `json:"controller_digest"`
	Sources          []string               `json:"sources"`
	SourceSchema     string                 `json:"source_schema"`
	TargetSchema     string                 `json:"target_schema"`
	AdditiveOnly     bool                   `json:"additive_only"`
	Restore          []RestoreQualification `json:"restore"`
	Withdrawn        bool                   `json:"withdrawn"`
	Notes            string                 `json:"notes"`
}
type RestoreQualification struct {
	Component     string    `json:"component"`
	Protocol      string    `json:"protocol"`
	Schema        string    `json:"schema"`
	EvidenceSHA   string    `json:"evidence_sha256"`
	EvidenceBytes int64     `json:"evidence_bytes"`
	EvidenceURL   string    `json:"evidence_url"`
	QualifiedAt   time.Time `json:"qualified_at"`
	RealAWS       bool      `json:"real_aws"`
	AllVersions   bool      `json:"all_versions"`
	FailedObjects int64     `json:"failed_objects"`
	FixtureReads  bool      `json:"fixture_reads"`
}
type Candidate struct {
	Bundle           install.Bundle    `json:"-"`
	NativeRecipe     string            `json:"native_recipe"`
	PreparedImages   map[string]string `json:"prepared_images"`
	Version          string            `json:"version"`
	Images           map[string]string `json:"images"`
	Release          ObjectRef         `json:"release"`
	Worker           ObjectRef         `json:"worker"`
	Sidecar          ObjectRef         `json:"sidecar"`
	EvidenceVerified bool              `json:"-"`
	ReleaseBytes     []byte            `json:"-"`
	Compatibility    Compatibility     `json:"compatibility"`
}

func (c Candidate) Ready(source, schema string) error {
	if !c.EvidenceVerified {
		return errors.New("release restore evidence has not been verified against immutable fixture artifacts")
	}
	p := c.Compatibility
	if len(c.ReleaseBytes) == 0 {
		return errors.New("verified original release bytes are unavailable")
	}
	rawHash := sha256.Sum256(c.ReleaseBytes)
	if hex.EncodeToString(rawHash[:]) != p.ReleaseSHA {
		return errors.New("release bytes do not match the compatibility checksum")
	}
	decoded, decodeErr := install.DecodeBundle(c.ReleaseBytes)
	if decodeErr != nil || decoded.ID() != c.Bundle.ID() {
		return errors.New("release bytes differ from the reviewed bundle")
	}
	if _, e := install.DecodeBundle(mustJSON(c.Bundle)); e != nil {
		return e
	}
	if c.Bundle.NativeWorkerSHA != p.WorkerSHA || p.Protocol != Protocol || p.BundleID != c.Bundle.ID() || !hashPattern.MatchString(p.ReleaseSHA) || !hashPattern.MatchString(p.WorkerSHA) || !digestPattern.MatchString(p.ControllerDigest) {
		return errors.New("release compatibility metadata or immutable pins are invalid")
	}
	if !strings.HasSuffix(c.Bundle.Images["management"], "@"+p.ControllerDigest) {
		return errors.New("controller digest differs from the immutable management image")
	}
	if p.Withdrawn {
		return errors.New("this release was withdrawn; no update may start")
	}
	if !hashPattern.MatchString(source) || !slices.Contains(p.Sources, source) || schema == "" || p.SourceSchema != schema || p.TargetSchema == "" || !p.AdditiveOnly {
		return errors.New("installed release/schema is unknown or incompatible; a separately qualified migration is required")
	}
	if p.SourceSchema != p.TargetSchema {
		return errors.New("this controller supports same-schema releases only; no qualified schema migration is registered")
	}
	for _, component := range []string{"aurora", "dynamodb", "efs", "s3", "configuration"} {
		found := false
		for _, q := range p.Restore {
			if q.Component == component && q.Protocol == Protocol && q.Schema == p.SourceSchema && hashPattern.MatchString(q.EvidenceSHA) && q.EvidenceURL != "" && !q.QualifiedAt.IsZero() && q.RealAWS && q.FailedObjects == 0 && q.FixtureReads && (component != "s3" || q.AllVersions) {
				found = true
			}
		}
		if !found {
			return fmt.Errorf("release unavailable: real AWS %s restore qualification is missing", component)
		}
	}
	return nil
}
func mustJSON(v any) []byte    { b, _ := json.Marshal(v); return b }
func fingerprint(v any) string { s := sha256.Sum256(mustJSON(v)); return hex.EncodeToString(s[:]) }

// Pinned is the complete durable release identity; large templates and transient
// qualification bytes are loaded only by bounded tasks, never DynamoDB or SFN.
func (c Candidate) Pinned() Candidate {
	if c.Bundle.Version != "" {
		c.Version = c.Bundle.Version
		c.Images = c.Bundle.Images
		c.NativeRecipe = c.Bundle.NativeRecipe
		c.PreparedImages = c.Bundle.PreparedImages
	}
	c.Bundle = install.Bundle{}
	c.ReleaseBytes = nil
	c.EvidenceVerified = false
	return c
}
func (c Candidate) DisplayVersion() string {
	if c.Version != "" {
		return c.Version
	}
	return c.Bundle.Version
}
