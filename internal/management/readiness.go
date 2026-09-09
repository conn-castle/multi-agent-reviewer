package management

import (
	"context"
	"fmt"
	"time"
)

type Repository struct {
	ID   int64  `json:"id"`
	Name string `json:"full_name"`
}
type InstallationStatus struct {
	Repositories []Repository
	Total        int
	SettingsURL  string
	Incomplete   bool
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
		p.GitHubMessage = "GitHub access needs attention: " + err.Error()
		p.Ready = false
		return
	}
	if p.Installation.Total < 1 {
		p.GitHubMessage = "Choose at least one repository for the GitHub App."
		p.Ready = false
		return
	}
	if p.Installation.Incomplete {
		p.GitHubMessage = fmt.Sprintf("GitHub access verified · %d repositories loaded; reload to finish the list", len(p.Installation.Repositories))
		return
	}
	p.GitHubMessage = fmt.Sprintf("GitHub access verified · %d repositories authorized", p.Installation.Total)
}
