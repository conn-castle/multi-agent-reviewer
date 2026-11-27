package browserinstall

import (
	"bytes"
	"context"
	"encoding/json"

	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubonboarding"
)

// Decode the saved installation cache with the current interface contract.
func readCache(ctx context.Context, p githubonboarding.Parameters) (Cache, error) {
	var raw json.RawMessage
	if err := githubonboarding.ReadSetup(ctx, p, "cache", &raw); err != nil {
		return Cache{}, err
	}
	var cache Cache
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&cache); err != nil || cache.InstallerInterface != 5 {
		return Cache{}, failure.New("unsupported saved installation cache")
	}
	return cache, nil
}
