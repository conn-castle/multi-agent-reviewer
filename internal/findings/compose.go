package findings

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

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
	// Failure is a verified host diagnostic for presentation only. The existing
	// JSON representation and agent inputs intentionally exclude it.
	Failure string `json:"-"`
	Body    []byte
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
	name := ProviderHeading(s.Provider) + " · " + s.Model
	label := strings.TrimSpace(s.Label)
	if label == "" {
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

// UnavailableSentence shares the Check's action guidance for an unavailable
// reviewer. It is the availability statement publication verifies.
func (s ProviderSource) UnavailableSentence() string {
	return fmt.Sprintf("%s unavailable: %s.", s.DisplayName(), reviewer.ProviderOutcomeText(s.Provider, s.Classification, s.Failure))
}

// UnavailableSummary adds a verified host diagnostic as literal text, never
// native review content or markup.
func (s ProviderSource) UnavailableSummary() string {
	text := s.UnavailableSentence()
	if diagnostic := LiteralMarkdown(s.Failure); diagnostic != "" {
		text += "\n\nDiagnostic: " + diagnostic
	}
	return text
}

// LiteralMarkdown removes machine labels from verified host diagnostics and
// renders them as literal text. Line breaks collapse to spaces and every
// ASCII punctuation character is escaped; no CommonMark or GFM block or inline
// construct can form. GitHub reference autolinks without punctuation, such as
// bare commit SHAs, are outside Markdown syntax and may still link.
func LiteralMarkdown(s string) string {
	s = reviewer.DiagnosticText(s)
	var b strings.Builder
	b.Grow(len(s) * 2)
	for i, field := range strings.FieldsFunc(s, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		if i > 0 {
			b.WriteByte(' ')
		}
		for _, r := range field {
			if r < utf8.RuneSelf && (unicode.IsPunct(r) || unicode.IsSymbol(r)) {
				b.WriteByte('\\')
			}
			b.WriteRune(r)
		}
	}
	return b.String()
}

// CodeSpan renders a repository path literally on one line. A path with
// control or other nonprinting characters is shown as a quoted string.
func CodeSpan(path string) string {
	if quoted := strconv.Quote(path); quoted != `"`+path+`"` {
		path = quoted
	}
	fence := "`"
	for strings.Contains(path, fence) {
		fence += "`"
	}
	if len(fence) > 1 {
		path = " " + path + " "
	}
	return fence + path + fence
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

// validateSources checks reviewer identities, native body bounds and terminal
// classification of unavailable reviewers.
func validateSources(providers []ProviderSource) error {
	if len(providers) < 1 {
		return classified(reviewer.InvalidRequest, "input", "normalization provider list is empty")
	}
	seen := map[string]struct{}{}
	for _, item := range providers {
		if len(item.Failure) > 2048 || !reviewer.SafeDiagnostic([]byte(item.Failure)) || reviewer.ContainsCredential([]byte(item.Failure)) {
			return classified(reviewer.InvalidRequest, "input", "reviewer diagnostic is unsafe")
		}
		if _, err := reviewer.SelectIDs([]string{item.Provider}); err != nil {
			return classified(reviewer.InvalidRequest, "input", "normalization provider identity is invalid")
		}
		if _, dup := seen[item.ReviewerKey()]; dup {
			return classified(reviewer.InvalidRequest, "input", "normalization provider list is invalid")
		}
		seen[item.ReviewerKey()] = struct{}{}
		if int64(len(item.Body)) > NativeBodyLimitBytes {
			return classified(reviewer.InvalidRequest, "input", "native review exceeds the size limit")
		}
		if len(item.Body) > 0 {
			continue
		}
		class := strings.TrimSpace(item.Classification)
		if class == "" || class == string(reviewer.Success) {
			return classified(reviewer.InvalidRequest, "input", "unavailable provider review is missing a terminal classification")
		}
	}
	return nil
}

// ProviderHeading returns the canonical product display name for a provider.
func ProviderHeading(provider string) string {
	switch provider {
	case reviewer.Codex:
		return "Codex"
	case reviewer.Claude:
		return "Claude"
	case reviewer.Antigravity:
		return "Antigravity"
	case reviewer.Grok:
		return "Grok"
	case reviewer.Muse:
		return "Muse"
	default:
		return provider
	}
}

// StageHeading names the agent whose account the failure guidance refers to.
func StageHeading(stage, agent string) string {
	if agent == "" { // the stage failed before its agent was confirmed
		return stage
	}
	return stage + " (" + ProviderHeading(agent) + ")"
}
