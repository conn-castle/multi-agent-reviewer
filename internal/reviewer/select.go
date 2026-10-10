package reviewer

import (
	"strings"

	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

// SelectIDs returns canonical providers, defaulting to the enabled defaults.
// Failures are MAR-authored; an unknown value is operator input and is never
// repeated.
func SelectIDs(requested []string) ([]string, error) {
	if len(requested) == 0 {
		var enabled []string
		for _, item := range reviewsettings.Defaults().ReviewerInstances() {
			if item.Enabled {
				enabled = append(enabled, item.Provider)
			}
		}
		return enabled, nil
	}
	providers := make([]string, 0, len(requested))
	seen := map[string]struct{}{}
	for _, raw := range requested {
		provider := strings.TrimSpace(raw)
		if provider == "" {
			return nil, failure.New("provider selection contains an empty value")
		}
		if !reviewsettings.Known(provider) {
			return nil, failure.New("provider selection names an unknown provider; use " + strings.Join(reviewsettings.Providers, ", "))
		}
		if _, dup := seen[provider]; dup {
			// provider is a known ID here, so naming it is safe.
			return nil, failure.New("provider " + provider + " was selected more than once")
		}
		seen[provider] = struct{}{}
		providers = append(providers, provider)
	}
	return providers, nil
}
