package reviewer

import (
	"strings"

	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
)

// SelectIDs returns the canonical provider list, defaulting to all four.
// Failures are MAR-authored; an unknown value is operator input and is never
// repeated.
func SelectIDs(requested []string) ([]string, error) {
	if len(requested) == 0 {
		return append([]string(nil), IDs...), nil
	}
	providers := make([]string, 0, len(requested))
	seen := map[string]struct{}{}
	for _, raw := range requested {
		provider := strings.TrimSpace(raw)
		if provider == "" {
			return nil, failure.New("provider selection contains an empty value")
		}
		if _, ok := Map(Config{})[provider]; !ok {
			return nil, failure.New("provider selection names an unknown provider; use " + strings.Join(IDs, ", "))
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
