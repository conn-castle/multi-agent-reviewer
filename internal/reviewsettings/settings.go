// Package reviewsettings defines administrator-owned review settings.
package reviewsettings

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

var Providers = []string{"codex", "claude", "antigravity", "grok"}

type Selection struct {
	Model           string `json:"model"`
	Reasoning       string `json:"reasoning"`
	ReviewIntensity string `json:"review_intensity,omitempty"`
}

// EffectiveReviewIntensity is independent of model reasoning. Older settings
// without the new field receive the review default, not their reasoning value.
func (s Selection) EffectiveReviewIntensity() string {
	if s.ReviewIntensity == "" {
		return "medium"
	}
	return s.ReviewIntensity
}

type Reviewer struct {
	Enabled bool `json:"enabled"`
	Selection
}

type Settings struct {
	Instances          []Instance          `json:"reviewer_instances"`
	AutomaticFollowups *int                `json:"automatic_followups,omitempty"`
	Reviewers          map[string]Reviewer `json:"reviewers,omitempty"`
	Synthesis          Selection           `json:"synthesis"`
}

// Override replaces complete reviewer rows; omitted rows remain inherited.
type Override struct {
	Instances          []Instance          `json:"reviewer_instances"`
	AutomaticFollowups *int                `json:"automatic_followups,omitempty"`
	Name               string              `json:"name"`
	Reviewers          map[string]Reviewer `json:"reviewers,omitempty"`
	Synthesis          *Selection          `json:"synthesis,omitempty"`
}

type Document struct {
	Revision     int64               `json:"revision"`
	Defaults     Settings            `json:"defaults"`
	Repositories map[string]Override `json:"repositories"`
}

type Snapshot struct {
	Revision     int64    `json:"revision"`
	RepositoryID int64    `json:"repository_id"`
	Settings     Settings `json:"settings"`
}

func Defaults() Settings {
	return Settings{Reviewers: map[string]Reviewer{
		"codex":       {true, Selection{Model: "gpt-5.6-luna", Reasoning: "low"}},
		"claude":      {true, Selection{Model: "sonnet", Reasoning: "high", ReviewIntensity: "medium"}},
		"antigravity": {true, Selection{Model: "gemini-3.8-flash-low", Reasoning: "low"}},
		"grok":        {true, Selection{Model: "grok-4.6", Reasoning: "low"}},
	}, Synthesis: Selection{Model: "gpt-5.6-luna", Reasoning: "low"}}
}

func Empty() Document { return Document{Defaults: Defaults(), Repositories: map[string]Override{}} }

// Models are native provider identifiers, not shell fragments or API endpoints.
// Syntax checks cannot prove a subscription is entitled to a particular model.
var modelID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/\[\]-]{0,127}$`)
var effort = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)

type SelectionError struct{ Field, Message string }

func (e *SelectionError) Error() string { return e.Message }

func (s Selection) Validate() error {
	switch s.ReviewIntensity {
	case "", "low", "medium", "high":
	default:
		return &SelectionError{Field: "review_intensity", Message: "Claude review intensity must be low, medium, or high"}
	}
	if !modelID.MatchString(s.Model) {
		return &SelectionError{Field: "model", Message: "model must be a provider model ID (1–128 characters, no spaces)"}
	}
	if !effort.MatchString(s.Reasoning) {
		return &SelectionError{Field: "reasoning", Message: "reasoning must be a provider effort value (1–32 lowercase letters, digits, underscores or hyphens)"}
	}
	return nil
}

// ValidateForProvider checks a submitted selection without invalidating stored
// histories or making one bad provider disable the whole installation on load.
func (s Selection) ValidateForProvider(provider string) error {
	if err := s.Validate(); err != nil {
		return err
	}
	if provider != "claude" && s.ReviewIntensity != "" {
		return &SelectionError{Field: "review_intensity", Message: "Review intensity is only supported for Claude"}
	}
	if provider == "claude" {
		switch s.Reasoning {
		case "low", "medium", "high", "xhigh", "max":
		default:
			return &SelectionError{Field: "reasoning", Message: "Claude review reasoning must be low, medium, high, xhigh, or max"}
		}
	}
	if provider == "antigravity" {
		if level := AntigravityModelEffort(s.Model); level != "" && s.Reasoning != level {
			return &SelectionError{Field: "reasoning", Message: fmt.Sprintf("this Antigravity model fixes reasoning to %s; use matching reasoning or choose the model variant ending in -%s", level, s.Reasoning)}
		}
	}
	return nil
}

// AntigravityModelEffort returns the effort fixed by a Gemini model variant.
// Other native models retain their independently configured effort.
func AntigravityModelEffort(model string) string {
	if strings.HasPrefix(model, "gemini-") {
		for _, level := range []string{"low", "medium", "high"} {
			if strings.HasSuffix(model, "-"+level) {
				return level
			}
		}
	}
	return ""
}

func Known(provider string) bool {
	for _, p := range Providers {
		if p == provider {
			return true
		}
	}
	return false
}

func (s Settings) Validate() error {
	if err := validateFollowups(s.AutomaticFollowups); err != nil {
		return err
	}
	if s.Instances != nil {
		if len(s.Reviewers) != 0 {
			return errors.New("choose reviewer_instances, not both reviewer formats")
		}
		if err := ValidateInstances(s.Instances); err != nil {
			return err
		}
	} else if len(s.Reviewers) != len(Providers) {
		return errors.New("settings must include all four reviewer configurations")
	}
	for _, p := range Providers {
		if s.Instances != nil {
			break
		}
		r, ok := s.Reviewers[p]
		if !ok {
			return fmt.Errorf("missing %s settings", p)
		}
		if p != "claude" && r.ReviewIntensity != "" {
			return errors.New("review intensity is only supported for Claude")
		}
		if err := r.Selection.Validate(); err != nil {
			return fmt.Errorf("%s: %w", p, err)
		}
	}
	if err := s.Synthesis.Validate(); err != nil {
		return fmt.Errorf("synthesis: %w", err)
	}
	if s.Synthesis.ReviewIntensity != "" {
		return errors.New("synthesis does not support review intensity")
	}
	return nil
}

func (s Settings) Enabled() []string {
	result := []string{}
	seen := map[string]bool{}
	for _, instance := range s.ReviewerInstances() {
		if instance.Enabled && !seen[instance.Provider] {
			result = append(result, instance.Provider)
			seen[instance.Provider] = true
		}
	}
	return result
}

func (d Document) Validate() error {
	if d.Revision < 0 {
		return errors.New("invalid configuration revision")
	}
	if err := d.Defaults.Validate(); err != nil {
		return err
	}
	for id, o := range d.Repositories {
		if o.Instances != nil {
			if len(o.Reviewers) != 0 {
				return errors.New("choose reviewer_instances, not both reviewer formats")
			}
			if err := ValidateInstances(o.Instances); err != nil {
				return err
			}
		}
		if err := validateFollowups(o.AutomaticFollowups); err != nil {
			return err
		}
		n, err := strconv.ParseInt(id, 10, 64)
		if err != nil || n <= 0 || strconv.FormatInt(n, 10) != id {
			return errors.New("invalid repository identity")
		}
		if o.Name == "" || len(o.Name) > 256 {
			return errors.New("invalid repository name")
		}
		for p, r := range o.Reviewers {
			if !Known(p) {
				return fmt.Errorf("unknown reviewer %s", p)
			}
			if p != "claude" && r.ReviewIntensity != "" {
				return errors.New("review intensity is only supported for Claude")
			}
			if err := r.Selection.Validate(); err != nil {
				return fmt.Errorf("%s: %w", p, err)
			}
		}
		if o.Synthesis != nil {
			if o.Synthesis.ReviewIntensity != "" {
				return errors.New("synthesis does not support review intensity")
			}
			if err := o.Synthesis.Validate(); err != nil {
				return fmt.Errorf("synthesis: %w", err)
			}
		}
	}
	raw, err := json.Marshal(d)
	if err != nil || len(raw) > 350*1024 {
		return errors.New("configuration exceeds storage limit; remove unused repository overrides")
	}
	return nil
}

func (d Document) Resolve(repositoryID int64) (Snapshot, error) {
	if repositoryID <= 0 {
		return Snapshot{}, errors.New("repository identity is required")
	}
	if err := d.Validate(); err != nil {
		return Snapshot{}, err
	}
	s := Settings{Reviewers: map[string]Reviewer{}, Synthesis: d.Defaults.Synthesis, AutomaticFollowups: d.Defaults.AutomaticFollowups}
	if d.Defaults.Instances != nil {
		s.Instances = append([]Instance{}, d.Defaults.Instances...)
		s.Reviewers = nil
	}
	for p, r := range d.Defaults.Reviewers {
		s.Reviewers[p] = r
	}
	o := d.Repositories[strconv.FormatInt(repositoryID, 10)]
	if o.AutomaticFollowups != nil {
		s.AutomaticFollowups = o.AutomaticFollowups
	}
	if s.AutomaticFollowups != nil {
		limit := *s.AutomaticFollowups
		s.AutomaticFollowups = &limit
	}
	for p, r := range o.Reviewers {
		if s.Instances != nil {
			matched := false
			for i := range s.Instances {
				if s.Instances[i].ID == p && s.Instances[i].Provider == p {
					s.Instances[i].Reviewer = r
					matched = true
				}
			}
			if !matched {
				return Snapshot{}, fmt.Errorf("repository override for %s no longer matches an installation reviewer; save its reviewer list in settings", p)
			}
		} else {
			s.Reviewers[p] = r
		}
	}
	if o.Instances != nil {
		s.Instances = append([]Instance{}, o.Instances...)
		s.Reviewers = nil
	}
	if o.Synthesis != nil {
		s.Synthesis = *o.Synthesis
	}
	return Snapshot{d.Revision, repositoryID, s}, nil
}

// FollowupLimit excludes the initial review. An absent value preserves the
// default for settings saved before automatic follow-ups were configurable.
func (s Settings) FollowupLimit() int {
	if s.AutomaticFollowups == nil {
		return 2
	}
	return *s.AutomaticFollowups
}

func validateFollowups(value *int) error {
	if value != nil && *value < 0 {
		return errors.New("automatic follow-ups must be a non-negative whole number")
	}
	return nil
}

func (s Snapshot) Validate() error {
	if s.Revision < 0 || s.RepositoryID <= 0 {
		return errors.New("invalid settings snapshot identity")
	}
	return s.Settings.Validate()
}
