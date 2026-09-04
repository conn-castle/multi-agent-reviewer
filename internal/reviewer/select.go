package reviewer

import (
	"fmt"
	"strings"
)

// SelectIDs returns the canonical provider list, defaulting to all four.
func SelectIDs(requested []string) ([]string, error) {
	if len(requested) == 0 {
		return append([]string(nil), IDs...), nil
	}
	providers := make([]string, 0, len(requested))
	seen := map[string]struct{}{}
	for _, raw := range requested {
		provider := strings.TrimSpace(raw)
		if provider == "" {
			return nil, fmt.Errorf("provider selection contains an empty value")
		}
		if _, ok := Map(Config{})[provider]; !ok {
			return nil, fmt.Errorf("unknown provider %q", provider)
		}
		if _, dup := seen[provider]; dup {
			return nil, fmt.Errorf("provider %q was selected more than once", provider)
		}
		seen[provider] = struct{}{}
		providers = append(providers, provider)
	}
	return providers, nil
}
