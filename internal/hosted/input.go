package hosted

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
)

// EncodeExecution freezes the complete configuration in S3. ECS receives only
// an immutable reference, not a growing settings document in its 8 KiB overrides.
// The workflow retains the compact scheduling list; no reviewer is truncated.
func EncodeExecution(ctx context.Context, input ExecutionInput, store artifacts.Store) ([]byte, error) {
	if store != nil {
		body, err := json.Marshal(input)
		if err != nil {
			return nil, err
		}
		if int64(len(body)) > artifacts.MaxManifestBytes {
			return nil, fmt.Errorf("execution configuration exceeds immutable manifest storage limit")
		}
		key, err := artifacts.RunKey(input.RunID, cloudstage.StoredInputPath)
		if err != nil {
			return nil, err
		}
		size, sum := artifacts.HashBytes(body)
		err = store.PutImmutable(ctx, input.Bucket, key, bytes.NewReader(body), size, sum, "application/json")
		if errors.Is(err, artifacts.ErrAlreadyExists) {
			var buf bytes.Buffer
			size, sum, err = store.GetExact(ctx, input.Bucket, key, &buf, artifacts.MaxManifestBytes)
			if err != nil {
				return nil, err
			}
			var stored ExecutionInput
			if json.Unmarshal(buf.Bytes(), &stored) != nil || stored.RunID != input.RunID {
				return nil, fmt.Errorf("existing execution input is invalid")
			}
			input = stored
		} else if err != nil {
			return nil, err
		}
		input.StoredInput = &manifests.ObjectIdentity{Path: cloudstage.StoredInputPath, SizeBytes: size, SHA256: sum}
		input.Settings = nil
	} else if input.Settings != nil && input.Settings.Settings.Instances != nil {
		return nil, fmt.Errorf("reviewer-list execution requires immutable input storage")
	}
	raw, err := json.Marshal(input)
	if len(raw)+6*len(input.Providers)+100 > 256<<10 {
		return nil, fmt.Errorf("reviewer schedule exceeds the Step Functions input payload quota; no reviewers were started")
	}
	return raw, err
}
