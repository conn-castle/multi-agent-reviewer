package normalize

import (
	"encoding/json"
	"strings"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
)

// ProviderSource is one labeled native review or an unavailable attempt.
type ProviderSource struct {
	ReviewerID      string
	Label           string
	Reasoning       string
	ReviewIntensity string
	Model           string
	Attempt         string
	Provider        string
	Classification  string
	Body            []byte
}

func (s ProviderSource) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct{ Provider, Model, Attempt, Classification, Body, ReviewerID, Label, Reasoning, ReviewIntensity string }{s.Provider, s.Model, s.Attempt, s.Classification, string(s.Body), s.ReviewerID, s.Label, s.Reasoning, s.ReviewIntensity})
}
func (s *ProviderSource) UnmarshalJSON(raw []byte) error {
	var v struct{ Provider, Model, Attempt, Classification, Body, ReviewerID, Label, Reasoning, ReviewIntensity string }
	if err := json.Unmarshal(raw, &v); err != nil {
		return err
	}
	s.Provider = v.Provider
	s.Model = v.Model
	s.Attempt = v.Attempt
	s.Classification = v.Classification
	s.Body = []byte(v.Body)
	s.ReviewerID, s.Label, s.Reasoning, s.ReviewIntensity = v.ReviewerID, v.Label, v.Reasoning, v.ReviewIntensity
	return nil
}

func (s ProviderSource) ReviewerKey() string {
	if s.ReviewerID != "" {
		return s.ReviewerID
	}
	return s.Provider
}
func (s ProviderSource) DisplayName() string {
	name := providerHeading(s.Provider) + " · " + s.Model
	label := strings.TrimSpace(s.Label)
	if label == "" || label == s.Provider {
		label = s.ReviewerID
	}
	if label == s.Provider {
		label = ""
	}
	if label != "" {
		name += " · " + EscapeMarkdown(label)
	} else if s.ReviewerID == "" && strings.TrimSpace(s.Label) == "" {
		return name
	}
	if s.Reasoning != "" {
		name += " · " + s.Reasoning + " reasoning"
	}
	if s.ReviewIntensity != "" {
		name += " · " + s.ReviewIntensity + " review"
	}
	return name
}

func EscapeMarkdown(s string) string {
	var b strings.Builder
	b.Grow(len(s) * 2)
	for _, r := range s {
		switch r {
		case '\\', '`', '*', '_', '[', ']', '(', ')', '<', '>', '&':
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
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
	seen := map[string]struct{}{}
	for _, item := range providers {
		if _, err := reviewer.SelectIDs([]string{item.Provider}); err != nil {
			return nil, classified(reviewer.InvalidRequest, "input", "normalization provider identity is invalid")
		}
		if _, dup := seen[item.ReviewerKey()]; dup {
			return nil, classified(reviewer.InvalidRequest, "input", "normalization provider list is invalid")
		}
		seen[item.ReviewerKey()] = struct{}{}
		if int64(len(item.Body)) > NativeBodyLimitBytes {
			return nil, classified(reviewer.InvalidRequest, "input", "native review exceeds the size limit")
		}
		if len(item.Body) > 0 {
			continue
		}
		class := strings.TrimSpace(item.Classification)
		if class == "" || class == string(reviewer.Success) {
			return nil, classified(reviewer.InvalidRequest, "input", "unavailable provider review is missing a terminal classification")
		}
	}
	raw, err := json.Marshal(struct {
		Version string           `json:"version"`
		Sources []ProviderSource `json:"sources"`
		Diff    string           `json:"diff"`
	}{"normalization-sources.v1", providers, string(diff)})
	if len(raw) > ModelInputLimitBytes {
		return nil, classified(reviewer.InvalidRequest, "input", "encoded model input exceeds size limit")
	}
	return raw, err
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
