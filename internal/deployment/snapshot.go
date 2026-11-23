// Package deployment retains configured deployment provenance, not observed
// task execution or a promise that mutable AWS routing is pinned.
package deployment

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strings"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

const Parameter = "/multi-agent-reviewer/hosted/deployment"

var taskDefinitionARN = regexp.MustCompile(`^arn:[a-z0-9-]+:ecs:[a-z0-9-]+:[0-9]{12}:task-definition/[A-Za-z0-9_-]+:[1-9][0-9]*$`)

// Snapshot deliberately has no environment, credentials, or secret values.
// Infrastructure constructs supply these fields from their configured values.
type Snapshot struct {
	SchemaVersion   int                 `json:"schema_version"`
	ImageRepository string              `json:"image_repository"`
	Images          map[string]string   `json:"images"`
	Tasks           map[string]Task     `json:"tasks"`
	Functions       map[string]Function `json:"functions"`
	Workflow        Workflow            `json:"workflow"`
}

type Task struct {
	Definition     string `json:"definition"`
	Image          string `json:"image"`
	CPU            int    `json:"cpu"`
	MemoryMiB      int    `json:"memory_mib"`
	TimeoutSeconds int    `json:"timeout_seconds"`
}

type Function struct {
	MemoryMiB           int  `json:"memory_mib"`
	TimeoutSeconds      int  `json:"timeout_seconds"`
	ReservedConcurrency *int `json:"reserved_concurrency,omitempty"`
}

type Workflow struct {
	TimeoutSeconds      int    `json:"timeout_seconds"`
	ProviderConcurrency int    `json:"provider_concurrency"`
	PlatformVersion     string `json:"platform_version"`
}

func Decode(body []byte) (Snapshot, error) {
	var snapshot Snapshot
	if err := manifests.DecodeJSON(body, &snapshot); err != nil {
		return snapshot, failure.New("deployment snapshot JSON is invalid")
	}
	return snapshot, snapshot.Validate()
}

// Validate names the first rejected rule. The messages are fixed MAR text, so
// callers can log them as the specific cause.
func (s Snapshot) Validate() error {
	// The workflow deadline assumes the review Map runs every enabled
	// reviewer in one wave.
	return s.ValidateWithConcurrency(reviewsettings.MaxEnabledReviewers)
}

// ValidateWithConcurrency is Validate with an explicit provider-concurrency
// minimum. Schema 1 records written before the enabled-reviewer limit met
// only a positive minimum.
func (s Snapshot) ValidateWithConcurrency(minimum int) error {
	if s.SchemaVersion != 1 {
		return failure.New("deployment snapshot schema version is unsupported")
	}
	if s.ImageRepository == "" || len(s.Images) == 0 || len(s.Tasks) == 0 || len(s.Functions) == 0 || s.Workflow.TimeoutSeconds < 1 || s.Workflow.ProviderConcurrency < 1 || s.Workflow.PlatformVersion == "" {
		return failure.New("deployment snapshot configuration is incomplete")
	}
	if s.Workflow.ProviderConcurrency < minimum {
		return failure.New("deployment snapshot provider concurrency is below the enabled-reviewer limit")
	}
	for _, digest := range s.Images {
		if !strings.HasPrefix(digest, "sha256:") || !artifacts.ValidSHA256(strings.TrimPrefix(digest, "sha256:")) {
			return failure.New("deployment snapshot image digest is invalid")
		}
	}
	for _, task := range s.Tasks {
		switch {
		case !taskDefinitionARN.MatchString(task.Definition):
			return failure.New("deployment snapshot task definition ARN is invalid")
		case s.Images[task.Image] == "":
			return failure.New("deployment snapshot task image is not a configured image")
		case task.CPU < 1 || task.MemoryMiB < 1 || task.TimeoutSeconds < 1:
			return failure.New("deployment snapshot task resources are invalid")
		}
	}
	for _, function := range s.Functions {
		if function.MemoryMiB < 1 || function.TimeoutSeconds < 1 || (function.ReservedConcurrency != nil && *function.ReservedConcurrency < 0) {
			return failure.New("deployment snapshot function configuration is invalid")
		}
	}
	return nil
}

func Key(ref manifests.FixedObjectIdentity) (string, error) {
	if ref.SizeBytes < 1 || ref.SizeBytes > artifacts.MaxManifestBytes || !artifacts.ValidSHA256(ref.SHA256) {
		return "", failure.New("deployment snapshot reference is invalid")
	}
	return "deployments/" + ref.SHA256 + ".json", nil
}

func Retain(ctx context.Context, store artifacts.Store, bucket string, snapshot Snapshot) (*manifests.FixedObjectIdentity, error) {
	if err := snapshot.Validate(); err != nil {
		return nil, err
	}
	if store == nil {
		return nil, failure.New("deployment snapshot requires immutable storage")
	}
	body, err := json.Marshal(snapshot)
	if err != nil {
		return nil, failure.Wrap("deployment snapshot could not be encoded", err)
	}
	size, sum := artifacts.HashBytes(body)
	ref := manifests.FixedObjectIdentity{SizeBytes: size, SHA256: sum}
	key, err := Key(ref)
	if err != nil {
		return nil, err
	}
	err = store.PutImmutable(ctx, bucket, key, bytes.NewReader(body), size, sum, "application/json")
	if err != nil && !errors.Is(err, artifacts.ErrAlreadyExists) && !errors.Is(err, artifacts.ErrConditionalConflict) {
		return nil, failure.Wrap("deployment snapshot could not be retained", err)
	}
	// Verify even a successful write, and never accept an existing object merely
	// because its key contains the expected digest.
	if _, err = Load(ctx, store, bucket, ref); err != nil {
		return nil, err
	}
	return &ref, nil
}

func Load(ctx context.Context, store interface {
	GetVerified(context.Context, string, string, io.Writer, int64, string) error
}, bucket string, ref manifests.FixedObjectIdentity) (Snapshot, error) {
	key, err := Key(ref)
	if err != nil {
		return Snapshot{}, err
	}
	if store == nil {
		return Snapshot{}, failure.New("deployment snapshot storage is unavailable")
	}
	var body bytes.Buffer
	if err := store.GetVerified(ctx, bucket, key, &body, ref.SizeBytes, ref.SHA256); err != nil {
		return Snapshot{}, failure.Wrap("deployment snapshot could not be verified", err)
	}
	return Decode(body.Bytes())
}
