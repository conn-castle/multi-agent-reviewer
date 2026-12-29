package management

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/licensing"
	"github.com/conn-castle/multi-agent-reviewer/internal/lifecycle"
)

// The workspace summarizes saved connection metadata without creating a link,
// delivering a credential, or starting an installation/review on a page read.
func (h Handler) accountLink(ctx context.Context) (bool, string) {
	if h.Licensing == nil {
		return false, "Not connected to a MAR account."
	}
	saved, err := h.Licensing.Store.Get(ctx, "licensing", "state")
	switch {
	case errors.Is(err, ErrMissing):
	case err != nil || saved.License == nil:
		slog.WarnContext(ctx, "management_account_summary_failed", "reason", "connection_state_unavailable")
		return false, "MAR account connection could not be checked. Open its connection page to retry."
	case saved.License.Connection == "connected":
		return true, "Connected to your MAR account."
	case saved.License.Pending != nil:
		return false, "MAR account approval is pending. Open the connection page to continue."
	case saved.License.Connection == "disconnected":
		return false, "Disconnected from your MAR account. Open the connection page to reconnect."
	}
	return false, "Not connected to a MAR account."
}

func (h Handler) dashboardNext(ctx context.Context, p *page) {
	p.AccountLinked, p.AccountConnection = h.accountLink(ctx)
	p.NextTitle, p.NextAction, p.NextURL = "Connect your review providers.", "Start with the providers marked Required below. Sign in to each account so MAR can run your selected agents.", "#review-connections"
	if p.GitHubFailed || p.Installation.Total == 0 {
		p.NextTitle, p.NextAction, p.NextURL = "Check GitHub repository access.", p.GitHubMessage, "#review-connections"
	} else if p.ProviderMessage != "" {
		p.NextTitle, p.NextAction, p.NextURL = "Check your review settings.", p.ProviderMessage, "/settings"
	} else if p.Ready {
		if !p.AccountLinked {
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

// Display reporting is separate from accountLink, which also runs during
// review admission. It never starts a review or changes account readiness.
func (h Handler) reportInstallationDetails(ctx context.Context, p *page) {
	p.Update = h.installationUpdateSummary(ctx, 2*time.Second)
	if p.GitHubFailed || !p.AccountLinked || p.Installation.Account.ID <= 0 || h.Licensing == nil || h.Licensing.Client == nil {
		return
	}
	if err := h.sendInstallationDetails(ctx, p.Installation.Account, p.Update); err != nil {
		p.AccountWarning = "Installation reporting failed"
		p.AccountConnection = "Connected to your MAR account. Installation account details and dashboard link could not be updated. Reload this workspace to retry."
		var remote *licensing.Error
		if errors.As(err, &remote) && remote.Code == "installation_scope_required" {
			p.AccountWarning = "MAR account reconnect required"
			if p.User.ID == p.Owner.ID {
				p.AccountConnection = "Connected to your MAR account. Open Manage MAR account connection and reconnect to enable account display and direct dashboard links."
			} else {
				p.AccountConnection = fmt.Sprintf("Connected to your MAR account. Ask @%s to reconnect MAR to enable account display and direct dashboard links.", p.Owner.Login)
			}
		}
	}
}

func (h Handler) installationUpdateSummary(ctx context.Context, timeout time.Duration) *lifecycle.Summary {
	summaryReader := h.UpdateSummary
	if summaryReader == nil && h.Lifecycle != nil {
		summaryReader = h.Lifecycle.Summary
	}
	if summaryReader == nil {
		return nil
	}
	bounded, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	summary, err := summaryReader(bounded)
	if err != nil {
		slog.WarnContext(ctx, "installation_update_summary_failed", "error_type", fmt.Sprintf("%T", err))
		summary.Blocker = "Update status could not be read. Open the independent update page to retry."
		if summary.URL == "" {
			summary.URL = h.LifecycleURL
		}
	}
	return &summary
}

func (h Handler) sendInstallationDetails(ctx context.Context, account licensing.InstalledAccount, summary *lifecycle.Summary) error {
	bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	err := h.Licensing.ReportDetails(bounded, account, summary)
	if err != nil {
		attrs := failureAttrs("installation_details_report_failed", err)
		var remote *licensing.Error
		if !errors.As(err, &remote) {
			// The sentinel's own text, never a wrapper's.
			for _, sentinel := range []error{ErrMissing, ErrExists} {
				if errors.Is(err, sentinel) {
					attrs = append(attrs, "detail", sentinel.Error())
					break
				}
			}
		}
		level := slog.LevelWarn
		if remote != nil && (remote.Code == "installation_scope_required" || remote.Status == 401 || remote.Status == 403) {
			level = slog.LevelError
		}
		slog.Log(ctx, level, "installation_details_report_failed", attrs...)
	}
	return err
}
