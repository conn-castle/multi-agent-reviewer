package prepare

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/failure"
	"github.com/conn-castle/multi-agent-reviewer/internal/findings"
	"github.com/conn-castle/multi-agent-reviewer/internal/githubapp"
	"github.com/conn-castle/multi-agent-reviewer/internal/manifests"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

var requiredInputObjects = []string{
	"checkout.tar.gz",
	"diff.patch",
}

// RunManifestSchema is the current run-manifest schema version.
const RunManifestSchema = "run-manifest.v2"

// Artifact is one immutable prepared object.
type Artifact struct {
	Path      string `json:"path"`
	SizeBytes int64  `json:"size_bytes"`
	SHA256    string `json:"sha256"`
}

// RepositoryIdentity is the canonical GitHub repository.
type RepositoryIdentity struct {
	Owner string `json:"owner"`
	Name  string `json:"name"`
	ID    int64  `json:"id,omitempty"`
}

// Manifest is the run completion marker. It is not self-listed.
type Manifest struct {
	SelectedReviewers []string                  `json:"selected_reviewers"`
	Admission         *reviewprogress.Admission `json:"admission,omitempty"`
	ReviewRange       *ReviewRange              `json:"review_range,omitempty"`
	Settings          *reviewsettings.Snapshot  `json:"settings,omitempty"`
	SchemaVersion     string                    `json:"schema_version"`
	RunID             string                    `json:"run_id"`
	Repository        RepositoryIdentity        `json:"repository"`
	PullRequest       int                       `json:"pull_request"`
	BaseCommit        string                    `json:"base_commit"`
	HeadCommit        string                    `json:"head_commit"`
	MergeBaseCommit   string                    `json:"merge_base_commit"`
	ChangedLFSPaths   []string                  `json:"changed_lfs_paths,omitempty"`
	ChangedLFSOmitted int                       `json:"changed_lfs_omitted,omitempty"`
	PreparedAt        string                    `json:"prepared_at"`
	Artifacts         []Artifact                `json:"artifacts"`
}

func buildManifest(req Request, resolved *resolvedPR, observed time.Time, workDir string) (Manifest, []byte, error) {
	artifactsList := make([]Artifact, 0, len(requiredInputObjects))
	for _, rel := range requiredInputObjects {
		size, sum, err := artifacts.HashRegularFile(filepath.Join(workDir, filepath.FromSlash(rel)))
		if err != nil {
			return Manifest{}, nil, failure.New("prepared input could not be hashed")
		}
		artifactsList = append(artifactsList, Artifact{Path: rel, SizeBytes: size, SHA256: sum})
	}
	// Keep only as many LFS paths as one published review could list, and count
	// the rest, so a large change cannot exceed the manifest size limit.
	lfsPaths, room := resolved.ChangedLFSPaths, findings.GitHubReviewBodyLimit
	for i, path := range lfsPaths {
		if room -= len(path) + len("- ``\n"); room < 0 {
			lfsPaths = lfsPaths[:i]
			break
		}
	}
	manifest := Manifest{
		SelectedReviewers: append([]string(nil), req.ReviewerIDs...),
		Admission:         req.Admission,
		ReviewRange:       req.ReviewRange,
		Settings:          req.Settings,
		SchemaVersion:     RunManifestSchema,
		RunID:             req.RunID,
		Repository:        RepositoryIdentity{Owner: resolved.Owner, Name: resolved.Name, ID: resolved.RepositoryID},
		PullRequest:       req.PullNumber,
		BaseCommit:        resolved.BaseCommit,
		HeadCommit:        resolved.HeadCommit,
		MergeBaseCommit:   resolved.MergeBase,
		ChangedLFSPaths:   lfsPaths,
		ChangedLFSOmitted: len(resolved.ChangedLFSPaths) - len(lfsPaths),
		PreparedAt:        observed.UTC().Format(time.RFC3339),
		Artifacts:         artifactsList,
	}
	if err := validateSettings(manifest); err != nil {
		return Manifest{}, nil, err
	}
	raw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return Manifest{}, nil, failure.New("run manifest could not be encoded")
	}
	raw = append(raw, '\n')
	return manifest, raw, nil
}

func ValidateStandaloneManifest(got Manifest) error {
	if err := validateReviewRange(got); err != nil {
		return err
	}
	if err := validateSettings(got); err != nil {
		return err
	}
	if got.SchemaVersion != RunManifestSchema {
		return failure.New("run manifest schema is invalid")
	}
	if !artifacts.ValidID(got.RunID) {
		return failure.New("run manifest identity is invalid")
	}
	if !githubapp.ValidOwner(got.Repository.Owner) || !githubapp.ValidRepository(got.Repository.Name) {
		return failure.New("run manifest repository is invalid")
	}
	if got.Repository.ID < 1 {
		return failure.New("run manifest repository is invalid")
	}
	if got.PullRequest < 1 {
		return failure.New("run manifest pull request is invalid")
	}
	if !validCommit(got.BaseCommit) || !validCommit(got.HeadCommit) || !validCommit(got.MergeBaseCommit) {
		return failure.New("run manifest commits are invalid")
	}
	if _, err := time.Parse(time.RFC3339, got.PreparedAt); err != nil {
		return failure.New("run manifest timestamp is invalid")
	}
	if err := validSelectedProviders(got.ProviderIDs()); err != nil {
		return err
	}
	seen := map[string]Artifact{}
	for _, art := range got.Artifacts {
		if err := artifacts.ValidRelativePath(art.Path); err != nil {
			return failure.Wrap("run manifest artifact path is invalid", err)
		}
		if _, dup := seen[art.Path]; dup {
			return failure.New("run manifest lists duplicate artifact paths")
		}
		if art.SizeBytes < 0 || !artifacts.ValidSHA256(art.SHA256) {
			return failure.New("run manifest artifact metadata is invalid")
		}
		seen[art.Path] = art
	}
	for _, required := range requiredInputObjects {
		if _, ok := seen[required]; !ok {
			return failure.New("run manifest is missing required input " + required)
		}
	}
	if len(got.Artifacts) == 0 {
		return failure.New("prepared input does not list any artifacts")
	}
	return nil
}

func validateResolvedSettings(req Request, resolved resolvedPR) error {
	return validateSettings(Manifest{
		SelectedReviewers: req.ReviewerIDs,
		Settings:          req.Settings,
		Repository:        RepositoryIdentity{ID: resolved.RepositoryID},
	})
}

func validateSettings(m Manifest) error {
	if m.Settings == nil {
		// Fixture/canary runs use provider defaults without account settings.
		if validSelectedProviders(m.ReviewerIDs()) != nil {
			return failure.New("reviewer instances require frozen run settings")
		}
		return nil
	}
	if err := m.Settings.Validate(); err != nil {
		message := "run settings are invalid"
		if detail := failure.Message(err); detail != "" {
			message += ": " + detail
		}
		return failure.Wrap(message, err)
	}
	if m.Settings.RepositoryID != m.Repository.ID {
		return failure.New("run settings repository does not match prepared repository")
	}
	seen := map[string]bool{}
	for _, provider := range m.ReviewerIDs() {
		item, ok := m.Settings.Settings.FindInstance(provider)
		if !ok || !item.Enabled || seen[provider] {
			return failure.New("run settings disable selected reviewer " + provider)
		}
		seen[provider] = true
	}
	if len(seen) == 0 {
		return failure.New("run has no selected reviewer instances")
	}
	return nil
}

func (m Manifest) ReviewerIDs() []string { return m.SelectedReviewers }

// ProviderIDs derives providers from the selected reviewer instances.
func (m Manifest) ProviderIDs() []string {
	var out []string
	seen := map[string]bool{}
	for _, id := range m.SelectedReviewers {
		provider := id
		if m.Settings != nil {
			item, ok := m.Settings.Settings.FindInstance(id)
			if !ok {
				return nil
			}
			provider = item.Provider
		}
		if !seen[provider] {
			out = append(out, provider)
			seen[provider] = true
		}
	}
	return out
}

// AttemptSelection is the model selection to report for a provider attempt.
// A resolved attempt reports what it recorded. An attempt that failed before
// its snapshot and settings were resolved (UnverifiedInput) recorded no
// selection, so the run's frozen selection for that reviewer is reported, or
// manifests.UnresolvedSelection when the run froze none for it.
func (m Manifest) AttemptSelection(attempt manifests.ProviderAttempt) (model, reasoning, intensity string) {
	if !attempt.UnverifiedInput() {
		return attempt.Model, attempt.Reasoning, attempt.ReviewIntensity
	}
	if item, ok := m.configuredInstance(attempt); ok {
		return item.Selection.Model, item.Selection.Reasoning, item.Selection.ReviewIntensity
	}
	return manifests.UnresolvedSelection, manifests.UnresolvedSelection, ""
}

// AttemptLabel is the reviewer label to report for a provider attempt. Like
// AttemptSelection, a resolved attempt reports the label it recorded, and an
// UnverifiedInput attempt, which recorded none, reports the run's frozen label
// for that reviewer, so it is named as a resolved attempt of the same
// instance would be. It is empty when the run froze no such reviewer.
func (m Manifest) AttemptLabel(attempt manifests.ProviderAttempt) string {
	if !attempt.UnverifiedInput() {
		return attempt.ReviewerLabel
	}
	if item, ok := m.configuredInstance(attempt); ok {
		return item.Label
	}
	return ""
}

// configuredInstance is the run's frozen, enabled instance selected for the
// attempt's reviewer and provider.
func (m Manifest) configuredInstance(attempt manifests.ProviderAttempt) (reviewsettings.Instance, bool) {
	key := attempt.ReviewerKey()
	if m.Settings == nil || !slices.Contains(m.SelectedReviewers, key) {
		return reviewsettings.Instance{}, false
	}
	item, ok := m.Settings.Settings.FindInstance(key)
	if !ok || !item.Enabled || item.Provider != attempt.Provider {
		return reviewsettings.Instance{}, false
	}
	return item, true
}

// ReviewerDisplay identifies a Check branch from the frozen roster, including
// selections so repeated labels remain distinguishable. It never changes keys.
func (m Manifest) ReviewerDisplay(id string) string {
	if m.Settings == nil || !slices.Contains(m.SelectedReviewers, id) {
		return id
	}
	item, ok := m.Settings.Settings.FindInstance(id)
	if !ok {
		return id
	}
	display := reviewerSelectionDisplay(item)
	seen := map[string]bool{}
	for _, otherID := range m.SelectedReviewers {
		if other, ok := m.Settings.Settings.FindInstance(otherID); ok {
			name := reviewerSelectionDisplay(other)
			if seen[name] {
				// Qualify the whole roster when selections collide, so a saved
				// label cannot impersonate another branch's identity suffix.
				return display + " · " + id
			}
			seen[name] = true
		}
	}
	return display
}

func reviewerSelectionDisplay(item reviewsettings.Instance) string {
	name := item.DisplayLabel() + " · " + item.Model + " · " + item.Reasoning + " reasoning"
	intensity := item.ReviewIntensity
	if item.Provider == "claude" {
		intensity = item.Selection.EffectiveReviewIntensity()
	}
	if intensity != "" {
		name += " · " + intensity + " review"
	}
	return name
}
func validSelectedProviders(providers []string) error {
	if len(providers) == 0 {
		return failure.New("run manifest providers are invalid")
	}
	seen := map[string]struct{}{}
	for _, provider := range providers {
		if !reviewsettings.Known(provider) {
			return failure.New("run manifest providers are invalid")
		}
		if _, dup := seen[provider]; dup {
			return failure.New("run manifest providers are invalid")
		}
		seen[provider] = struct{}{}
	}
	return nil
}

// MatchConsumedManifest checks identity, required objects, and unique safe paths
// against the trusted prepared result.
func MatchConsumedManifest(got Manifest, prepared Result) error {
	if err := ValidateStandaloneManifest(got); err != nil {
		return err
	}
	want := prepared.Manifest
	switch {
	case got.RunID != want.RunID:
		return failure.New("run manifest identity is invalid")
	case got.Repository.Owner != prepared.Owner || got.Repository.Name != prepared.Name:
		return failure.New("run manifest repository does not match the prepared input")
	case got.PullRequest != prepared.PullNumber:
		return failure.New("run manifest pull request does not match the prepared input")
	case got.BaseCommit != prepared.BaseCommit || got.HeadCommit != prepared.HeadCommit || got.MergeBaseCommit != prepared.MergeBase:
		return failure.New("run manifest commits do not match the prepared input")
	}
	if !sameStrings(got.ProviderIDs(), want.ProviderIDs()) {
		return failure.New("run manifest providers do not match the prepared input")
	}
	if !sameStrings(got.ReviewerIDs(), want.ReviewerIDs()) {
		return failure.New("consumed reviewer instances differ from prepared manifest")
	}
	seen := map[string]Artifact{}
	for _, art := range got.Artifacts {
		seen[art.Path] = art
	}
	if len(want.Artifacts) == 0 {
		return failure.New("prepared input does not list any artifacts")
	}
	if len(got.Artifacts) != len(want.Artifacts) {
		return failure.New("run manifest artifacts do not match the prepared input")
	}
	for _, art := range want.Artifacts {
		gotArt, ok := seen[art.Path]
		if !ok || gotArt.SizeBytes != art.SizeBytes || gotArt.SHA256 != art.SHA256 {
			return failure.New("run manifest artifacts do not match the prepared input")
		}
	}
	return nil
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
