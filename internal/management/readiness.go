package management

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/reviewer"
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
	results := make(chan result, len(connectionProviders))
	for i, provider := range connectionProviders {
		go func(i int, provider string) {
			v := connectionView{Provider: provider, Name: providerNames[provider], State: "Connection unavailable"}
			if c := h.Connections.forProvider(provider); c != nil {
				r, err := c.current(providerCtx)
				if err == nil {
					v, err = c.status(providerCtx, r, h.now())
				}
				if err != nil {
					operationFailed(ctx, 200, "readiness_provider_status", err, "provider", provider, "action", "readiness")
					v = connectionView{Provider: provider, Name: providerNames[provider], State: "Status unavailable", Message: "Open connection status to retry."}
				}
			}
			// Approval material belongs only on the dedicated connection page.
			v.Code, v.URL = "", ""
			results <- result{i, v}
		}(i, provider)
	}
	p.Ready = true
	p.Providers = make([]connectionView, len(connectionProviders))
	for range connectionProviders {
		r := <-results
		p.Providers[r.index] = r.view
		p.Ready = p.Ready && r.view.Connected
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
	if p.Installation.Truncated {
		listNotReady(ctx, "list_truncated", p.Installation)
		p.GitHubMessage = fmt.Sprintf("GitHub access verified · %d repositories authorized; this page lists only the first %d", p.Installation.Total, len(p.Installation.Repositories))
		return
	}
	if p.Installation.Incomplete {
		listNotReady(ctx, "list_incomplete", p.Installation)
		p.GitHubMessage = fmt.Sprintf("GitHub access verified · %d repositories loaded; reload to finish the list", len(p.Installation.Repositories))
		return
	}
	p.GitHubMessage = fmt.Sprintf("GitHub access verified · %d repositories authorized", p.Installation.Total)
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
