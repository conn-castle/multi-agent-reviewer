package prepare

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/artifacts"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewprogress"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

var requiredInputObjects = []string{
	"checkout.tar.gz",
	"diff.patch",
	"context/README.md",
}

// RunManifestSchema is the current run-manifest schema version.
const RunManifestSchema = "run-manifest.v1"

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
	SelectedReviewers []string                  `json:"selected_reviewers,omitempty"`
	Admission         *reviewprogress.Admission `json:"admission,omitempty"`
	ReviewRanges      map[string]ReviewRange    `json:"review_ranges,omitempty"`
	Settings          *reviewsettings.Snapshot  `json:"settings,omitempty"`
	SchemaVersion     string                    `json:"schema_version"`
	RunID             string                    `json:"run_id"`
	Repository        RepositoryIdentity        `json:"repository"`
	PullRequest       int                       `json:"pull_request"`
	BaseCommit        string                    `json:"base_commit"`
	HeadCommit        string                    `json:"head_commit"`
	MergeBaseCommit   string                    `json:"merge_base_commit"`
	SelectedProviders []string                  `json:"selected_providers"`
	PreparedAt        string                    `json:"prepared_at"`
	Artifacts         []Artifact                `json:"artifacts"`
}

func buildManifest(req Request, resolved *resolvedPR, observed time.Time, workDir string) (Manifest, []byte, error) {
	names, err := listInputFiles(workDir)
	if err != nil {
		return Manifest{}, nil, err
	}
	artifactsList := make([]Artifact, 0, len(names))
	for _, rel := range names {
		if rel == "run-manifest.json" {
			continue
		}
		if err := artifacts.ValidRelativePath(rel); err != nil {
			return Manifest{}, nil, err
		}
		size, sum, err := artifacts.HashRegularFile(filepath.Join(workDir, filepath.FromSlash(rel)))
		if err != nil {
			return Manifest{}, nil, fmt.Errorf("prepared input could not be hashed")
		}
		artifactsList = append(artifactsList, Artifact{Path: rel, SizeBytes: size, SHA256: sum})
	}
	sort.Slice(artifactsList, func(i, j int) bool { return artifactsList[i].Path < artifactsList[j].Path })
	manifest := Manifest{
		SelectedReviewers: append([]string(nil), req.ReviewerIDs...),
		Admission:         req.Admission,
		ReviewRanges:      req.ReviewRanges,
		Settings:          req.Settings,
		SchemaVersion:     RunManifestSchema,
		RunID:             req.RunID,
		Repository:        RepositoryIdentity{Owner: resolved.Owner, Name: resolved.Name, ID: resolved.RepositoryID},
		PullRequest:       req.PullNumber,
		BaseCommit:        resolved.BaseCommit,
		HeadCommit:        resolved.HeadCommit,
		MergeBaseCommit:   resolved.MergeBase,
		SelectedProviders: append([]string(nil), req.Providers...),
		PreparedAt:        observed.UTC().Format(time.RFC3339),
		Artifacts:         artifactsList,
	}
	if err := validateSettings(manifest); err != nil {
		return Manifest{}, nil, err
	}
	raw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return Manifest{}, nil, fmt.Errorf("run manifest could not be encoded")
	}
	raw = append(raw, '\n')
	return manifest, raw, nil
}

func listInputFiles(workDir string) ([]string, error) {
	var names []string
	err := filepath.Walk(workDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			if info.Name() == "checkout" && filepath.Dir(path) == workDir {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(workDir, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return fmt.Errorf("prepared input %s is not a regular file", rel)
		}
		names = append(names, rel)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("prepared input could not be listed")
	}
	sort.Strings(names)
	return names, nil
}

// ValidateStandaloneManifest checks schema, identity, required objects, and unique paths.
func ValidateStandaloneManifest(got Manifest) error {
	if err := validateReviewRanges(got); err != nil {
		return err
	}
	if err := validateSettings(got); err != nil {
		return err
	}
	if got.SchemaVersion != RunManifestSchema {
		return fmt.Errorf("run manifest schema is invalid")
	}
	if !artifacts.ValidID(got.RunID) {
		return fmt.Errorf("run manifest identity is invalid")
	}
	if err := validRepoSegment(got.Repository.Owner); err != nil || validRepoSegment(got.Repository.Name) != nil {
		return fmt.Errorf("run manifest repository is invalid")
	}
	if got.Repository.ID < 1 {
		return fmt.Errorf("run manifest repository is invalid")
	}
	if got.PullRequest < 1 {
		return fmt.Errorf("run manifest pull request is invalid")
	}
	if !validCommit(got.BaseCommit) || !validCommit(got.HeadCommit) || !validCommit(got.MergeBaseCommit) {
		return fmt.Errorf("run manifest commits are invalid")
	}
	if _, err := time.Parse(time.RFC3339, got.PreparedAt); err != nil {
		return fmt.Errorf("run manifest timestamp is invalid")
	}
	if err := validSelectedProviders(got.SelectedProviders); err != nil {
		return err
	}
	seen := map[string]Artifact{}
	for _, art := range got.Artifacts {
		if err := artifacts.ValidRelativePath(art.Path); err != nil {
			return err
		}
		if _, dup := seen[art.Path]; dup {
			return fmt.Errorf("run manifest lists duplicate artifact paths")
		}
		if art.SizeBytes < 0 || !artifacts.ValidSHA256(art.SHA256) {
			return fmt.Errorf("run manifest artifact metadata is invalid")
		}
		seen[art.Path] = art
	}
	for _, required := range requiredInputObjects {
		if _, ok := seen[required]; !ok {
			return fmt.Errorf("run manifest is missing required input %s", required)
		}
	}
	if len(got.Artifacts) == 0 {
		return fmt.Errorf("prepared input does not list any artifacts")
	}
	return nil
}

func validateResolvedSettings(req Request, resolved resolvedPR) error {
	return validateSettings(Manifest{
		SelectedReviewers: req.ReviewerIDs,
		Settings:          req.Settings,
		Repository:        RepositoryIdentity{ID: resolved.RepositoryID},
		SelectedProviders: req.Providers,
	})
}

func validateSettings(m Manifest) error {
	if m.Settings == nil {
		if m.SelectedReviewers != nil && !sameStrings(m.SelectedReviewers, m.SelectedProviders) {
			return fmt.Errorf("reviewer instances require frozen run settings")
		}
		return nil
	}
	if err := m.Settings.Validate(); err != nil {
		return fmt.Errorf("run settings: %w", err)
	}
	if m.Settings.RepositoryID != m.Repository.ID {
		return fmt.Errorf("run settings repository does not match prepared repository")
	}
	seen := map[string]bool{}
	providers := map[string]bool{}
	for _, provider := range m.ReviewerIDs() {
		item, ok := m.Settings.Settings.FindInstance(provider)
		if !ok || !item.Enabled || seen[provider] {
			return fmt.Errorf("run settings disable selected reviewer %s", provider)
		}
		seen[provider] = true
		providers[item.Provider] = true
	}
	if len(providers) != len(m.SelectedProviders) || len(seen) == 0 {
		return fmt.Errorf("selected reviewer instances do not match selected providers")
	}
	for _, provider := range m.SelectedProviders {
		if !providers[provider] {
			return fmt.Errorf("selected reviewer instances do not match selected providers")
		}
	}
	return nil
}

func (m Manifest) ReviewerIDs() []string {
	if m.SelectedReviewers != nil {
		return m.SelectedReviewers
	}
	return m.SelectedProviders
}

// ReviewerDisplay is the operator-facing name for a selected reviewer ID.
func (m Manifest) ReviewerDisplay(id string) string {
	if m.Settings != nil {
		if item, ok := m.Settings.Settings.FindInstance(id); ok {
			return item.DisplayLabel()
		}
	}
	return id
}
func (r Request) SelectedReviewerIDs() []string {
	if r.ReviewerIDs != nil {
		return r.ReviewerIDs
	}
	return r.Providers
}

func validSelectedProviders(providers []string) error {
	if len(providers) == 0 {
		return fmt.Errorf("run manifest providers are invalid")
	}
	seen := map[string]struct{}{}
	for _, provider := range providers {
		switch provider {
		case "codex", "claude", "antigravity", "grok":
		default:
			return fmt.Errorf("run manifest providers are invalid")
		}
		if _, dup := seen[provider]; dup {
			return fmt.Errorf("run manifest providers are invalid")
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
		return fmt.Errorf("run manifest identity is invalid")
	case got.Repository.Owner != prepared.Owner || got.Repository.Name != prepared.Name:
		return fmt.Errorf("run manifest repository does not match the prepared input")
	case got.PullRequest != prepared.PullNumber:
		return fmt.Errorf("run manifest pull request does not match the prepared input")
	case got.BaseCommit != prepared.BaseCommit || got.HeadCommit != prepared.HeadCommit || got.MergeBaseCommit != prepared.MergeBase:
		return fmt.Errorf("run manifest commits do not match the prepared input")
	}
	if !sameStrings(got.SelectedProviders, want.SelectedProviders) {
		return fmt.Errorf("run manifest providers do not match the prepared input")
	}
	if !sameStrings(got.ReviewerIDs(), want.ReviewerIDs()) {
		return fmt.Errorf("consumed reviewer instances differ from prepared manifest")
	}
	seen := map[string]Artifact{}
	for _, art := range got.Artifacts {
		seen[art.Path] = art
	}
	if len(want.Artifacts) == 0 {
		return fmt.Errorf("prepared input does not list any artifacts")
	}
	if len(got.Artifacts) != len(want.Artifacts) {
		return fmt.Errorf("run manifest artifacts do not match the prepared input")
	}
	for _, art := range want.Artifacts {
		gotArt, ok := seen[art.Path]
		if !ok || gotArt.SizeBytes != art.SizeBytes || gotArt.SHA256 != art.SHA256 {
			return fmt.Errorf("run manifest artifacts do not match the prepared input")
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
