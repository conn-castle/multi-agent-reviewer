// Package reviewsettings defines administrator-owned review settings.
package reviewsettings

import (
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
)

var Providers = []string{"codex", "claude", "antigravity", "grok", "muse"}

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
	Normalization      *AgentSelection     `json:"normalization,omitempty"`
	Combination        *AgentSelection     `json:"combination,omitempty"`
}

// Override retains historical complete overrides and optional sparse exceptions.
type Override struct {
	ReviewerOrder       *[]string                   `json:"reviewer_order,omitempty"`
	ReviewerFields      map[string]InstanceOverride `json:"reviewer_fields,omitempty"`
	SynthesisFields     *SelectionOverride          `json:"synthesis_fields,omitempty"`
	NormalizationFields *AgentSelectionOverride     `json:"normalization_fields,omitempty"`
	CombinationFields   *AgentSelectionOverride     `json:"combination_fields,omitempty"`
	Instances           []Instance                  `json:"reviewer_instances"`
	AutomaticFollowups  *int                        `json:"automatic_followups,omitempty"`
	Name                string                      `json:"name"`
	Reviewers           map[string]Reviewer         `json:"reviewers,omitempty"`
	Synthesis           *Selection                  `json:"synthesis,omitempty"`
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
		"muse":        {false, Selection{Model: "muse-spark-1.3", Reasoning: "high"}},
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
	if provider == "muse" {
		switch s.Reasoning {
		case "none", "minimal", "low", "medium", "high", "xhigh", "max", "ultra":
		default:
			return &SelectionError{Field: "reasoning", Message: "Muse reasoning must be none, minimal, low, medium, high, xhigh, max, or ultra"}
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
	if err := s.validateAgentSelections(); err != nil {
		return err
	}
	if err := validateFollowups(s.AutomaticFollowups); err != nil {
		return err
	}
	if s.Instances != nil {
		if s.Reviewers != nil {
			return failure.New("choose reviewer_instances, not both reviewer formats")
		}
		if err := ValidateInstances(s.Instances); err != nil {
			return err
		}
	} else if len(s.Reviewers) < len(Providers)-1 || len(s.Reviewers) > len(Providers) {
		return failure.New("settings must include the codex, claude, antigravity, and grok reviewer configurations, and may include muse")
	}
	for p := range s.Reviewers {
		if !Known(p) {
			return failure.New("settings contain an unknown reviewer configuration")
		}
	}
	for _, p := range Providers {
		if s.Instances != nil {
			break
		}
		r, ok := s.Reviewers[p]
		if !ok && p == "muse" {
			continue // Historical provider maps predate opt-in Muse support.
		}
		if !ok {
			return failure.New(fmt.Sprintf("missing %s settings", p))
		}
		if p != "claude" && r.ReviewIntensity != "" {
			return failure.New("review intensity is only supported for Claude")
		}
		if err := r.Selection.Validate(); err != nil {
			return failure.Wrap(p+": "+err.Error(), err)
		}
	}
	if err := s.Synthesis.Validate(); err != nil {
		return failure.Wrap("synthesis: "+err.Error(), err)
	}
	if s.Synthesis.ReviewIntensity != "" {
		return failure.New("synthesis does not support review intensity")
	}
	return nil
}

// MaxEnabledReviewers is the most reviewer instances one repository can
// enable. The review workflow's Map runs every enabled reviewer in a single
// wave (its concurrency is well above this limit), which the workflow timeout
// assumes; more enabled reviewers is an invalid setting.
const MaxEnabledReviewers = 10

// MaxDocumentBytes is the largest encoded settings document that is stored.
const MaxDocumentBytes = 350 * 1024

// ErrTooManyReviewers marks settings that enable more than
// MaxEnabledReviewers reviewers. They cannot be saved, and a review of a
// repository whose stored settings exceed the limit is refused before any
// work starts.
var ErrTooManyReviewers = failure.New(fmt.Sprintf("at most %d reviewers can be enabled per repository", MaxEnabledReviewers))

// EnabledReviewers counts enabled reviewer instances; several instances can
// share one provider.
func (s Settings) EnabledReviewers() int {
	count := 0
	for _, item := range s.ReviewerInstances() {
		if item.Enabled {
			count++
		}
	}
	return count
}

// ValidateRoster rejects settings that enable more than MaxEnabledReviewers
// reviewers with an error matching ErrTooManyReviewers whose MAR-authored
// message names the count, the limit and the fix.
func (s Settings) ValidateRoster() error {
	count := s.EnabledReviewers()
	if count <= MaxEnabledReviewers {
		return nil
	}
	return failure.Wrap(fmt.Sprintf("%d reviewers are enabled, but at most %d reviewers can be enabled per repository; disable or remove reviewers in review settings", count, MaxEnabledReviewers), ErrTooManyReviewers)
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

// Validate is the complete check a document must pass to be saved: its
// stored structure and, for the installation defaults and every repository,
// the enabled-reviewer roster limit.
func (d Document) Validate() error {
	if err := d.validateStored(); err != nil {
		return err
	}
	if err := d.Defaults.ValidateRoster(); err != nil {
		message := fmt.Sprintf("installation defaults: %d reviewers are enabled, but at most %d reviewers can be enabled per repository; disable or remove reviewers in the installation defaults", d.Defaults.EnabledReviewers(), MaxEnabledReviewers)
		return failure.Wrap(message, &RosterError{Err: err})
	}
	for _, id := range slices.Sorted(maps.Keys(d.Repositories)) {
		repositoryID, _ := strconv.ParseInt(id, 10, 64)
		settings, err := d.resolve(repositoryID)
		if err != nil {
			if o := d.Repositories[id]; o.ReviewerOrder != nil || len(o.ReviewerFields) > 0 || o.SynthesisFields != nil || o.NormalizationFields != nil || o.CombinationFields != nil {
				return failure.Wrap("repository "+o.Name+" (ID "+id+"): "+err.Error(), err)
			}
			// A repository override that no longer matches the defaults is
			// reported by Resolve when that repository is reviewed; it is
			// not a roster problem and has never blocked a save.
			continue
		}
		if err := settings.ValidateRoster(); err != nil {
			name := d.Repositories[id].Name
			message := fmt.Sprintf("repository %s (ID %s): %d reviewers are enabled, but at most %d reviewers can be enabled per repository; open the review settings for %s and disable or remove reviewers there", name, id, settings.EnabledReviewers(), MaxEnabledReviewers, name)
			return failure.Wrap(message, &RosterError{RepositoryID: repositoryID, Name: name, Err: err})
		}
	}
	return nil
}

// RosterError locates the settings scope whose enabled reviewers exceed
// MaxEnabledReviewers when Document.Validate refuses a document, so a caller
// editing another scope can say the violation is elsewhere. RepositoryID is 0
// for the installation defaults. It matches ErrTooManyReviewers.
type RosterError struct {
	RepositoryID int64
	Name         string
	Err          error
}

func (e *RosterError) Error() string { return failure.Message(e.Err) }
func (e *RosterError) Unwrap() error { return e.Err }

// validateStored checks what a stored document must satisfy to be read. It
// omits the roster limit, so a document saved before the limit still loads and
// resolves: the settings page can show and fix it, and review execution
// refuses it with ErrTooManyReviewers instead of a generic storage failure.
func (d Document) validateStored() error {
	if d.Revision < 0 {
		return failure.New("invalid configuration revision")
	}
	if err := d.Defaults.Validate(); err != nil {
		return err
	}
	for id, o := range d.Repositories {
		if err := o.validateSparse(); err != nil {
			return err
		}
		if o.Instances != nil {
			if o.Reviewers != nil {
				return failure.New("choose reviewer_instances, not both reviewer formats")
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
			return failure.New("invalid repository identity")
		}
		if o.Name == "" || len(o.Name) > 256 {
			return failure.New("invalid repository name")
		}
		for p, r := range o.Reviewers {
			if !Known(p) {
				return failure.New(fmt.Sprintf("unknown reviewer %s", p))
			}
			if p != "claude" && r.ReviewIntensity != "" {
				return failure.New("review intensity is only supported for Claude")
			}
			if err := r.Selection.Validate(); err != nil {
				return failure.Wrap(p+": "+err.Error(), err)
			}
		}
		if o.Synthesis != nil {
			if o.Synthesis.ReviewIntensity != "" {
				return failure.New("synthesis does not support review intensity")
			}
			if err := o.Synthesis.Validate(); err != nil {
				return failure.Wrap("synthesis: "+err.Error(), err)
			}
		}
	}
	raw, err := json.Marshal(d)
	if err != nil || len(raw) > MaxDocumentBytes {
		return ErrTooLarge
	}
	return nil
}

// Resolve returns the effective settings of one repository. It does not apply
// the roster limit (see validateStored); execution checks the resolved
// settings with Settings.ValidateRoster before any work starts.
func (d Document) Resolve(repositoryID int64) (Snapshot, error) {
	if repositoryID <= 0 {
		return Snapshot{}, failure.New("repository identity is required")
	}
	if err := d.validateStored(); err != nil {
		return Snapshot{}, err
	}
	s, err := d.resolve(repositoryID)
	if err != nil {
		return Snapshot{}, err
	}
	return Snapshot{d.Revision, repositoryID, s}, nil
}

// resolve merges one repository's override into the installation defaults of
// an already structurally valid document.
func (d Document) resolve(repositoryID int64) (Settings, error) {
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
				return Settings{}, failure.New(fmt.Sprintf("repository override for %s no longer matches an installation reviewer; save its reviewer list in settings", p))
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
	if err := o.applySparse(&s, d.Defaults); err != nil {
		return Settings{}, err
	}
	if err := o.applyAgentSelections(&s, d.Defaults); err != nil {
		return Settings{}, err
	}
	return s, nil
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
		return failure.New("automatic follow-ups must be a non-negative whole number")
	}
	return nil
}

func (s Snapshot) Validate() error {
	if s.Revision < 0 || s.RepositoryID <= 0 {
		return failure.New("invalid settings snapshot identity")
	}
	return s.Settings.Validate()
}
