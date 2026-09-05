package normalize

import (
	"fmt"
	"strings"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// ProviderSource is one labeled native review or an unavailable attempt.
type ProviderSource struct {
	Provider       string
	Classification string
	Body           []byte
}

// ComposeModelInput builds the labeled aggregate normalizer input. Native
// bodies, the reviewed diff, and the complete composition are bounded.
func ComposeModelInput(providers []ProviderSource, diff []byte) ([]byte, error) {
	if len(providers) < 1 {
		return nil, classified(reviewer.InvalidRequest, "input", "normalization provider list is empty")
	}
	if int64(len(diff)) > DiffLimitBytes {
		return nil, classified(reviewer.InvalidRequest, "diff", "reviewed diff exceeds the size limit")
	}
	var b strings.Builder
	b.WriteString("# Multi-agent review input\n\n")
	b.WriteString("The following native provider reviews and the exact reviewed diff are the only sources for this normalization. Preserve the source labels when reading them. Unavailable reviews include their terminal classification and have no body.\n\n")
	b.WriteString("## Reviewed diff\n\n")
	b.Write(diff)
	if len(diff) == 0 || diff[len(diff)-1] != '\n' {
		b.WriteByte('\n')
	}
	b.WriteString("\n## Provider reviews\n")
	seen := map[string]struct{}{}
	for _, item := range providers {
		if _, err := reviewer.SelectIDs([]string{item.Provider}); err != nil {
			return nil, classified(reviewer.InvalidRequest, "input", "normalization provider identity is invalid")
		}
		if _, dup := seen[item.Provider]; dup {
			return nil, classified(reviewer.InvalidRequest, "input", "normalization provider list is invalid")
		}
		seen[item.Provider] = struct{}{}
		if int64(len(item.Body)) > NativeBodyLimitBytes {
			return nil, classified(reviewer.InvalidRequest, "input", "native review exceeds the size limit")
		}
		fmt.Fprintf(&b, "\n### %s\n\n", providerHeading(item.Provider))
		if len(item.Body) > 0 {
			b.WriteString("Status: available\n\n")
			b.Write(item.Body)
			if item.Body[len(item.Body)-1] != '\n' {
				b.WriteByte('\n')
			}
			continue
		}
		class := strings.TrimSpace(item.Classification)
		if class == "" || class == string(reviewer.Success) {
			return nil, classified(reviewer.InvalidRequest, "input", "unavailable provider review is missing a terminal classification")
		}
		b.WriteString("Status: unavailable\n")
		fmt.Fprintf(&b, "Classification: %s\n\n", class)
		b.WriteString("No native review body is available.\n")
	}
	composed := []byte(b.String())
	if int64(len(composed)) > ModelInputLimitBytes {
		return nil, classified(reviewer.InvalidRequest, "input", "composed model input exceeds the size limit")
	}
	return composed, nil
}

func providerHeading(provider string) string {
	switch provider {
	case reviewer.Codex:
		return "Codex"
	case reviewer.Claude:
		return "Claude"
	case reviewer.Antigravity:
		return "Antigravity"
	case reviewer.Grok:
		return "Grok"
	default:
		return provider
	}
}
