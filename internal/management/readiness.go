package management

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/licensing"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
	"github.com/conn-castle/multi-agent-reviewer/internal/reviewsettings"
)

type Repository struct {
	ID   int64  `json:"id"`
	Name string `json:"full_name"`
}

// MaxListedRepositories is the most repositories the readiness check lists
// (ten pages of 100); an installation with more is never listed in full.
const MaxListedRepositories = 1000

// InstallationStatus is the GitHub installation's current access. Incomplete
// means Repositories is not the whole list: either the check ran out of time
// (reloading can finish it) or, when Truncated is also set, the installation
// has more than MaxListedRepositories (reloading cannot).
type InstallationStatus struct {
	Account      licensing.InstalledAccount
	Repositories []Repository
	Total        int
	SettingsURL  string
	Incomplete   bool
	Truncated    bool
}

func (h Handler) readiness(ctx context.Context, p *page) {
	providerCtx, providerCancel := context.WithTimeout(ctx, 12*time.Second)
	defer providerCancel()
	type result struct {
		index int
		view  connectionView
	}
	results := make(chan result, len(reviewsettings.Providers))
	for i, provider := range reviewsettings.Providers {
		go func(i int, provider string) {
			v := connectionView{Provider: provider, Name: providerNames[provider], State: "Connection unavailable"}
			if c := h.Connections.forProvider(provider); c != nil {
				r, err := c.current(providerCtx)
				if err == nil {
					v, err = c.status(providerCtx, r, h.now())
				}
				if err != nil {
					providerReadinessFailed(ctx, provider, err)
					v = connectionView{Provider: provider, Name: providerNames[provider], State: "Status unavailable", Message: "Open connection status to retry."}
				}
			}
			// Approval material belongs only on the dedicated connection page.
			v.Code, v.URL = "", ""
			results <- result{i, v}
		}(i, provider)
	}
	p.Ready = true
	p.Providers = make([]connectionView, len(reviewsettings.Providers))
	for range reviewsettings.Providers {
		r := <-results
		p.Providers[r.index] = r.view
	}
	if h.Readiness == nil {
		p.GitHubMessage = "GitHub access has not been checked."
		p.Ready = false
		return
	}
	githubCtx, githubCancel := context.WithTimeout(ctx, 8*time.Second)
	defer githubCancel()
	var err error
	p.Installation, err = h.Readiness(githubCtx)
	if err != nil {
		// The readiness check logs its own identities and cause; this record
		// correlates it with the request that displayed the degraded state.
		readinessFailed(ctx, 200, "readiness_github", err)
		p.GitHubMessage = readinessMessage("GitHub access needs attention", err)
		p.GitHubFailed = true
		p.Ready = false
		return
	}
	if p.Installation.Total < 1 {
		listNotReady(ctx, "no_repositories", p.Installation)
		p.GitHubMessage = "Choose at least one repository for the GitHub App."
		p.Ready = false
		return
	}
	required, settingsMessage, settingsErr := h.readinessProviders(ctx, p.Installation)
	if settingsErr != nil {
		readinessFailed(ctx, 200, "settings_load", settingsErr)
		p.ProviderMessage = "Review settings could not be checked. Retry shortly; if it persists, ask your AWS operator to inspect the management logs."
		p.Ready = false
	} else {
		if settingsMessage != "" {
			p.ProviderMessage = settingsMessage
			p.Ready = false
		}
		for i := range p.Providers {
			provider := &p.Providers[i]
			provider.RequirementsKnown = true
			provider.Required = required[provider.Provider]
			if provider.Required && !provider.Connected {
				p.Ready = false
			}
		}
	}
	if p.Installation.Truncated {
		listNotReady(ctx, "list_truncated", p.Installation)
		p.GitHubMessage = fmt.Sprintf("GitHub access verified · %d repositories authorized; this page lists only the first %d", p.Installation.Total, len(p.Installation.Repositories))
		return
	}
	if p.Installation.Incomplete {
		listNotReady(ctx, "list_incomplete", p.Installation)
		p.GitHubMessage = fmt.Sprintf("GitHub access verified · %d repositories loaded; reload to finish the list", len(p.Installation.Repositories))
		if len(p.Installation.Repositories) == 1 {
			p.GitHubMessage = "GitHub access verified · 1 repository loaded; reload to finish the list"
		}
		p.Ready = false
		return
	}
	p.GitHubMessage = fmt.Sprintf("GitHub access verified · %d repositories authorized", p.Installation.Total)
	if p.Installation.Total == 1 {
		p.GitHubMessage = "GitHub access verified · 1 repository authorized"
	}
}

// The workspace covers installation defaults and the effective reviewer lists
// of the authorized repositories and the selected agents for both controlled
// stages. Disabled reviewer instances do not require a sign-in.
func (h Handler) readinessProviders(ctx context.Context, installation InstallationStatus) (map[string]bool, string, error) {
	if h.Settings == nil {
		return nil, "", fail("settings_unconfigured", "review settings are not configured", nil)
	}
	doc, err := h.Settings.Load(ctx)
	if err != nil {
		return nil, "", err
	}
	if err := doc.Defaults.Validate(); err != nil {
		return nil, "", err
	}
	required := map[string]bool{}
	requireStages := func(settings reviewsettings.Settings) {
		required[settings.NormalizationSelection().Agent] = true
		required[settings.CombinationSelection().Agent] = true
	}
	requireStages(doc.Defaults)
	defaultProviders := doc.Defaults.Enabled()
	for _, provider := range defaultProviders {
		required[provider] = true
	}
	repositories := append([]Repository(nil), installation.Repositories...)
	listed := map[int64]bool{}
	// A truncated list cannot prove hidden repositories have overrides:
	// stale or inaccessible overrides can inflate the stored count.
	usesDefaults := installation.Truncated || installation.Total > len(doc.Repositories)
	for _, repository := range installation.Repositories {
		listed[repository.ID] = true
		if _, overridden := doc.Repositories[strconv.FormatInt(repository.ID, 10)]; !overridden {
			usesDefaults = true
		}
	}
	// Hidden repositories prove inheritance only if there are too few unlisted
	// overrides to cover them. Listed repositories supply direct evidence below.
	unlistedOverrides := len(doc.Repositories)
	for repositoryID := range listed {
		if _, overridden := doc.Repositories[strconv.FormatInt(repositoryID, 10)]; overridden {
			unlistedOverrides--
		}
	}
	hiddenRepositories := max(0, installation.Total-len(listed))
	hasReviewer := hiddenRepositories > unlistedOverrides && len(defaultProviders) > 0
	if installation.Truncated {
		// Stored overrides are still known when GitHub's list is truncated.
		// Include their actual selections conservatively: unlisted overrides
		// may be authorized, but never require a provider nobody enabled.
		for _, id := range slices.Sorted(maps.Keys(doc.Repositories)) {
			repositoryID, err := strconv.ParseInt(id, 10, 64)
			if err != nil {
				return nil, "", err
			}
			if !listed[repositoryID] {
				repositories = append(repositories, Repository{ID: repositoryID, Name: doc.Repositories[id].Name})
			}
		}
	}
	var invalidRepositories []string
	var oversizedRepositories []string
	var oversizedUnlisted []string
	if usesDefaults {
		if err := doc.Defaults.ValidateRoster(); err != nil {
			readinessFailed(ctx, 200, "settings_roster", err, "repository_id", int64(0), "repository", "installation defaults")
			oversizedRepositories = append(oversizedRepositories, "installation defaults")
		}
	}
	for _, repository := range repositories {
		id := strconv.FormatInt(repository.ID, 10)
		override, overridden := doc.Repositories[id]
		settings := doc.Defaults
		if overridden {
			// Load validates the stored document once. Resolve only this scope so
			// each override does not revalidate and marshal every other override.
			scope := reviewsettings.Document{Revision: doc.Revision, Defaults: doc.Defaults,
				Repositories: map[string]reviewsettings.Override{id: override}}
			snapshot, err := scope.Resolve(repository.ID)
			if err != nil {
				readinessFailed(ctx, 200, "settings_resolve", err, "repository_id", repository.ID, "repository", repository.Name)
				invalidRepositories = append(invalidRepositories, fmt.Sprintf("%s (ID %d)", repository.Name, repository.ID))
				continue
			}
			settings = snapshot.Settings
			// Invalid stored lists remain readable for repair. Apply the execution
			// limit here too, before claiming those repositories are ready.
			if err := settings.ValidateRoster(); err != nil {
				readinessFailed(ctx, 200, "settings_roster", err, "repository_id", repository.ID, "repository", repository.Name)
				if listed[repository.ID] {
					oversizedRepositories = append(oversizedRepositories, fmt.Sprintf("%s (ID %d)", repository.Name, repository.ID))
				} else {
					oversizedUnlisted = append(oversizedUnlisted, fmt.Sprintf("%s (ID %d)", repository.Name, repository.ID))
				}
				continue
			}
		}
		requireStages(settings)
		enabled := settings.Enabled()
		hasReviewer = hasReviewer || (listed[repository.ID] && len(enabled) > 0)
		for _, provider := range enabled {
			required[provider] = true
		}
	}
	var settingsMessages []string
	if len(invalidRepositories) > 0 {
		settingsMessages = append(settingsMessages, "Review settings need attention for "+strings.Join(invalidRepositories, ", ")+". Ask your AWS operator to repair these repositories' saved reviewer overrides.")
	}
	if len(oversizedRepositories) > 0 {
		message := fmt.Sprintf("Too many reviewers are enabled for %s. Open review settings and disable or remove reviewers; at most %d can be enabled per repository.", strings.Join(oversizedRepositories, ", "), reviewsettings.MaxEnabledReviewers)
		if len(oversizedUnlisted) > 0 {
			message += " Unlisted repositories also need repair: " + strings.Join(oversizedUnlisted, ", ") + ". Ask your AWS operator to repair their saved reviewer overrides."
		}
		settingsMessages = append(settingsMessages, message)
	} else if len(oversizedUnlisted) > 0 {
		settingsMessages = append(settingsMessages, "Too many reviewers are enabled for unlisted repositories: "+strings.Join(oversizedUnlisted, ", ")+". Limit the GitHub App to fewer repositories so they appear in review settings, or ask your AWS operator to repair their saved reviewer overrides.")
	}
	if len(settingsMessages) > 0 {
		return required, strings.Join(settingsMessages, " "), nil
	}
	if !hasReviewer {
		return required, "Enable at least one reviewer in review settings for an authorized repository.", nil
	}
	return required, "", nil
}

// readinessMessage is the page text for a GitHub readiness failure: what is
// wrong, from the failure's MAR-authored message, and the step that unblocks
// it (ReadinessAction). It never renders unauthored error text, which can
// carry GitHub or SDK text.
func readinessMessage(summary string, err error) string {
	action := "Retry shortly; if it persists, ask your AWS operator to inspect the management logs."
	var state ReadinessFailure
	if errors.As(err, &state) && state.ReadinessAction() != "" {
		action = state.ReadinessAction()
	}
	var authored reviewer.AuthoredFailure
	if !errors.As(err, &authored) || authored.Error() == "" {
		return summary + ". " + action
	}
	detail := strings.TrimRight(authored.Error(), ". ")
	return summary + ": " + detail + ". " + action
}

// listNotReady records a verified installation whose repository list is not
// fully usable: no repository chosen, a list the check ran out of time to
// finish, or one longer than MaxListedRepositories. Each waits on a choice
// or a reload, not on the operator (WARN).
func listNotReady(ctx context.Context, readinessReason string, status InstallationStatus) {
	slog.WarnContext(ctx, "management_readiness_not_ready", "reason", "readiness_github", "readiness_reason", readinessReason, "response_status", 200,
		"repositories_listed", len(status.Repositories), "repositories_total", status.Total)
}
