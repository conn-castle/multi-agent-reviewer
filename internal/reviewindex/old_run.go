package reviewindex

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/cloudstage"
	"github.com/conn-castle/multi-agent-reviewer/internal/deployment"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/prepare"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

const oldRunVersion = "run-manifest.v1"

// oldSettings is the union of the older settings shapes. Only the roster and
// snapshot identity supply index facts.
type oldSettings struct {
	Revision     int64               `json:"revision"`
	RepositoryID int64               `json:"repository_id"`
	Settings     oldSettingsContents `json:"settings"`
}

type oldSettingsContents struct {
	reviewsettings.Settings
	Reviewers       map[string]reviewsettings.Reviewer `json:"reviewers,omitempty"`
	LegacySelection *reviewsettings.Selection          `json:"synthesis"`
}

func (s *oldSettings) snapshot() *reviewsettings.Snapshot {
	return &reviewsettings.Snapshot{Revision: s.Revision, RepositoryID: s.RepositoryID, Settings: s.Settings.Settings}
}

type rosterEntry struct {
	provider string
	enabled  bool
}

func (s *oldSettings) roster(raw json.RawMessage, beforeAgents bool) (map[string]rosterEntry, bool) {
	wire := fields(fields(raw)["settings"])
	if s.RepositoryID <= 0 || s.Revision < 0 ||
		beforeAgents && hasMember(wire, "normalization", "combination") {
		return nil, false
	}
	roster := make(map[string]rosterEntry)
	switch {
	case s.Settings.Instances != nil:
		if hasMember(wire, "reviewers") {
			return nil, false
		}
		for _, item := range s.Settings.Instances {
			if !reviewsettings.ValidInstanceID(item.ID) || !reviewsettings.Known(item.Provider) {
				return nil, false
			}
			if _, exists := roster[item.ID]; exists {
				return nil, false
			}
			roster[item.ID] = rosterEntry{item.Provider, item.Enabled}
		}
	default:
		for _, provider := range []string{"codex", "claude", "antigravity", "grok"} {
			if _, exists := s.Settings.Reviewers[provider]; !exists {
				return nil, false
			}
		}
		for provider, item := range s.Settings.Reviewers {
			if !reviewsettings.Known(provider) {
				return nil, false
			}
			roster[provider] = rosterEntry{provider, item.Enabled}
		}
	}
	return roster, len(roster) > 0
}

type oldCoverage struct {
	Ordinal     int64  `json:"ordinal"`
	Head        string `json:"head"`
	Base        string `json:"base"`
	Fingerprint string `json:"fingerprint"`
}

type oldAdmission struct {
	Rejection string                 `json:"rejection,omitempty"`
	RunID     string                 `json:"run_id"`
	Ordinal   int64                  `json:"ordinal"`
	Automatic bool                   `json:"automatic"`
	Followups int                    `json:"followups"`
	Head      string                 `json:"head"`
	Base      string                 `json:"base"`
	Coverage  map[string]oldCoverage `json:"coverage"`
}

type oldRunManifest struct {
	prepare.Manifest
	Settings          *oldSettings                   `json:"settings,omitempty"`
	Admission         *oldAdmission                  `json:"admission,omitempty"`
	SelectedProviders []string                       `json:"selected_providers"`
	ReviewRanges      map[string]prepare.ReviewRange `json:"review_ranges,omitempty"`
}

// decodeOldRun keeps the v1 provider roster separate from the explicitly
// recorded selected_reviewers column. V2 requires an old settings marker.
func decodeOldRun(body []byte, run string) (prepare.Manifest, map[string]string, string) {
	var old oldRunManifest
	raw := fields(body)
	v1 := version(body, "schema_version", oldRunVersion) == ""
	switch {
	case v1:
		if hasMember(raw, "review_range") || manifests.DecodeJSON(body, &old) != nil {
			return prepare.Manifest{}, nil, invalid
		}
	case version(body, "schema_version", manifests.RunManifestSchema) == "":
		var v2 struct {
			prepare.Manifest
			Settings *oldSettings `json:"settings"`
		}
		if manifests.DecodeJSON(body, &v2) != nil || v2.Settings == nil || v2.Settings.Settings.LegacySelection == nil {
			return prepare.Manifest{}, nil, invalid
		}
		old.Manifest, old.Settings = v2.Manifest, v2.Settings
	default:
		return prepare.Manifest{}, nil, version(body, "schema_version", manifests.RunManifestSchema)
	}

	m := old.Manifest
	if v1 && !slices.ContainsFunc(m.Artifacts, func(art prepare.Artifact) bool { return art.Path == "context/README.md" }) {
		return prepare.Manifest{}, nil, invalid
	}
	providers := make(map[string]bool, len(old.SelectedProviders))
	for _, provider := range old.SelectedProviders {
		if !historicalNativeProvider(provider) || providers[provider] {
			return prepare.Manifest{}, nil, invalid
		}
		providers[provider] = true
	}
	if v1 && (len(providers) == 0 ||
		old.Settings == nil && m.SelectedReviewers != nil && !slices.Equal(m.SelectedReviewers, old.SelectedProviders)) {
		return prepare.Manifest{}, nil, invalid
	}

	var settingsRoster map[string]rosterEntry
	if old.Settings != nil {
		settingsFields := fields(fields(raw["settings"])["settings"])
		if v1 && old.Settings.Settings.LegacySelection == nil ||
			(!v1 || hasMember(raw, "selected_reviewers")) && !hasMember(settingsFields, "reviewer_instances") {
			return prepare.Manifest{}, nil, invalid
		}
		var ok bool
		settingsRoster, ok = old.Settings.roster(raw["settings"], v1)
		if !ok || old.Settings.RepositoryID != m.Repository.ID {
			return prepare.Manifest{}, nil, invalid
		}
	}
	selected := m.SelectedReviewers
	if v1 && selected == nil {
		selected = old.SelectedProviders
	}
	roster, selectedProviders := map[string]string{}, map[string]bool{}
	for _, id := range selected {
		item := rosterEntry{id, reviewsettings.Known(id)}
		if settingsRoster != nil {
			item = settingsRoster[id]
		}
		if !item.enabled || roster[id] != "" {
			return prepare.Manifest{}, nil, invalid
		}
		roster[id], selectedProviders[item.provider] = item.provider, true
	}
	if len(roster) == 0 || v1 && !maps.Equal(providers, selectedProviders) {
		return prepare.Manifest{}, nil, invalid
	}
	// The live checks apply to every member except the older settings, which
	// are checked above, and the v1 admission, whose older shape has no review
	// range; its binding to the run and commits is checked below, as the
	// live manifest check does for v2.
	check := m
	check.SchemaVersion, check.Settings = manifests.RunManifestSchema, nil
	check.SelectedReviewers = slices.Sorted(maps.Keys(selectedProviders))
	if a := old.Admission; v1 && a != nil && (a.Rejection != "" || a.RunID != run || a.Ordinal < 1 ||
		a.Head != m.HeadCommit || a.Base != m.BaseCommit || a.Followups < 0) {
		return prepare.Manifest{}, nil, invalid
	}
	if m.RunID != run || prepare.ValidateStandaloneManifest(check) != nil {
		return prepare.Manifest{}, nil, invalid
	}
	return m, roster, ""
}

var runCommit = regexp.MustCompile(`^[0-9a-f]{40}$`)

func decodeStoredInput(body []byte, generation int64) (cloudstage.PrepareRequest, *oldSettings, bool) {
	input, err := cloudstage.DecodeExecutionInput(body)
	if err == nil {
		return input, nil, true
	}
	raw := fields(body)
	settingsFields := fields(fields(raw["settings"])["settings"])
	// Only the older settings shapes have the legacy settings field, so a broken current
	// settings snapshot stays invalid.
	if !hasMember(settingsFields, "synthesis") || !hasMember(settingsFields, "reviewer_instances") ||
		hasMember(raw, "admission", "stored_input", "lifecycle_epoch") ||
		generation == 0 && hasMember(raw, "recovery", "stored_input_path") {
		return input, nil, false
	}
	var old struct {
		cloudstage.PrepareRequest
		Settings *oldSettings `json:"settings"`
	}
	if manifests.DecodeJSON(body, &old) != nil || old.Settings == nil || old.Settings.Settings.LegacySelection == nil ||
		!present(raw, "automatic") {
		return input, nil, false
	}
	input = old.PrepareRequest
	_, _, repoErr := prepare.ParseRepository(input.Repository)
	if repoErr != nil || input.PullNumber < 1 || !artifacts.ValidID(input.RunID) ||
		!artifacts.ValidID(input.ConsolidationAttemptID) || !artifacts.ValidBucket(input.Bucket) ||
		len(input.Providers) == 0 {
		return input, nil, false
	}
	if input.StageAgents != nil && input.StageAgents.Validate() != nil {
		return input, nil, false
	}
	if input.Deployment != nil {
		if _, err := deployment.Key(*input.Deployment); err != nil {
			return input, nil, false
		}
	}
	roster, ok := old.Settings.roster(raw["settings"], input.Deployment == nil && input.StageAgents == nil)
	if !ok {
		return input, nil, false
	}
	seenReviewers, seenAttempts := map[string]bool{}, map[string]bool{}
	for _, work := range input.Providers {
		reviewer, attempt := work.ReviewerKey(), work.ProviderAttemptID
		item := roster[reviewer]
		if !item.enabled || item.provider != work.Provider ||
			!artifacts.ValidID(attempt) || seenReviewers[reviewer] || seenAttempts[attempt] ||
			generation == 0 && work.ReuseNative {
			return input, nil, false
		}
		switch work.ProductOutcome {
		case "", "success", "native_failed", "usage_limit", "extraction_usage_limit", "uncommitted", "launch_failed":
		default:
			return input, nil, false
		}
		seenReviewers[reviewer], seenAttempts[attempt] = true, true
	}
	if generation > 0 && !validOldResume(input, generation) {
		return input, nil, false
	}
	input.Settings = old.Settings.snapshot()
	return input, old.Settings, true
}

func validOldResume(input cloudstage.PrepareRequest, generation int64) bool {
	attemptID := func(label string) string {
		sum := sha256.Sum256(fmt.Appendf(nil, "%s/%d/%s", input.RunID, generation, label))
		return fmt.Sprintf("%x", sum[:8])
	}
	if input.Deployment == nil || input.Recovery == nil || input.Recovery.RequestedBy <= 0 ||
		input.ConsolidationAttemptID != attemptID("normalization") {
		return false
	}
	for _, work := range input.Providers {
		if !work.ReuseNative && work.ProviderAttemptID != attemptID(work.ReviewerKey()) {
			return false
		}
	}
	return true
}

// Older schema 1 records met only a positive provider-concurrency rule, which
// every current record also meets.
func decodeDeployment(body []byte) (deployment.Snapshot, bool) {
	var s deployment.Snapshot
	if manifests.DecodeJSON(body, &s) != nil || s.ValidateWithConcurrency(1) != nil {
		return deployment.Snapshot{}, false
	}
	return s, true
}

// hasMember checks for a member even if its value is null. Names are matched
// exactly; plainRecord makes that the member the typed decoder bound.
func hasMember(raw map[string]json.RawMessage, names ...string) bool {
	for _, name := range names {
		if _, ok := raw[name]; ok {
			return true
		}
	}
	return false
}
