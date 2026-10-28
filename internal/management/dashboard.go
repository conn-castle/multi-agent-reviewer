package management

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/licensing"
)

// The workspace summarizes saved connection metadata without creating a link,
// delivering a credential, or starting an installation/review on a page read.
func (h Handler) dashboardNext(ctx context.Context, p *page) {
	p.AccountConnection = "Not connected to a MAR account."
	linked := false
	if h.Licensing != nil {
		saved, err := h.Licensing.Store.Get(ctx, "licensing", "state")
		switch {
		case errors.Is(err, ErrMissing):
		case err != nil || saved.License == nil:
			slog.ErrorContext(ctx, "management_account_summary_failed", "reason", "connection_state_unavailable")
			p.AccountConnection = "MAR account connection could not be checked. Open its connection page to retry."
		case saved.License.Connection == "connected":
			linked = true
			p.AccountConnection = "Connected to your MAR account."
			p.AccountLinked = true

		case saved.License.Pending != nil:
			p.AccountConnection = "MAR account approval is pending. Open the connection page to continue."
		case saved.License.Connection == "disconnected":
			p.AccountConnection = "Disconnected from your MAR account. Open the connection page to reconnect."
		}
	}
	p.NextTitle, p.NextAction, p.NextURL = "Connect your review providers.", "Start with the providers marked Required below. Sign in to each account so MAR can run your selected agents.", "#review-connections"
	if p.GitHubFailed || p.Installation.Total == 0 {
		p.NextTitle, p.NextAction, p.NextURL = "Check GitHub repository access.", p.GitHubMessage, "#review-connections"
	} else if p.ProviderMessage != "" {
		p.NextTitle, p.NextAction, p.NextURL = "Check your review settings.", p.ProviderMessage, "/settings"
	} else if p.Ready {
		if !linked {
			if p.User.ID == p.Owner.ID {
				p.NextTitle, p.NextAction, p.NextURL = "Connect your MAR account.", "Your required provider sign-ins are saved. Link this installation to your MAR account next.", "/license"
			} else {
				p.NextTitle, p.NextAction, p.NextURL = "Ask the owner to connect MAR.", "Your required provider sign-ins are saved. Ask @"+p.Owner.Login+" to confirm the MAR account connection.", "#mar-account"
			}
		} else {
			p.NextTitle, p.NextAction, p.NextURL = "Ready for your first review.", "Your required provider sign-ins and MAR account link are saved. Open or update a pull request in an authorized repository to run your selected agents.", "#first-review"
		}
	}
}

// Display reporting is separate from dashboardNext, which also runs during
// review admission. It never starts a review or changes account readiness.
func (h Handler) reportInstallationDetails(ctx context.Context, p *page) {
	if !p.AccountLinked || p.Installation.Account.ID <= 0 || h.Licensing == nil || h.Licensing.Client == nil {
		return
	}
	bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := h.Licensing.ReportDetails(bounded, p.Installation.Account); err != nil {
		slog.ErrorContext(ctx, "installation_details_report_failed", "error", err)
		p.AccountConnection = "Connected to your MAR account. Installation account details and dashboard link could not be updated. Reload this workspace to retry."
		var denied *licensing.Error
		if errors.As(err, &denied) && denied.Code == "installation_scope_required" {
			if p.User.ID == p.Owner.ID {
				p.AccountConnection = "Connected to your MAR account. Open Manage MAR account connection and reconnect to enable account display and direct dashboard links."
			} else {
				p.AccountConnection = fmt.Sprintf("Connected to your MAR account. Ask @%s to reconnect MAR to enable account display and direct dashboard links.", p.Owner.Login)
			}
		}
	}
}
