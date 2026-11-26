package management

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/conn-castle/multi-agent-reviewer/internal/licensing"
	"github.com/conn-castle/multi-agent-reviewer/internal/retention"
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
			slog.WarnContext(ctx, "management_account_summary_failed", "reason", "connection_state_unavailable")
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
	// Both consumers share one bounded observation; reporting gets its own
	// original budget, so a slow catalog does not starve the independent report.
	summaryReader := h.UpdateSummary
	if summaryReader == nil && h.Lifecycle != nil {
		summaryReader = h.Lifecycle.Summary
	}
	if summaryReader != nil {
		bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
		summary, err := summaryReader(bounded)
		cancel()
		if err != nil {
			slog.WarnContext(ctx, "installation_update_summary_failed", "error_type", fmt.Sprintf("%T", err))
			summary.Blocker = "Update status could not be read. Open the independent update page to retry."
			if summary.URL == "" {
				summary.URL = h.LifecycleURL
			}
		}
		p.Update = &summary
	}
	if !p.AccountLinked || p.Installation.Account.ID <= 0 || h.Licensing == nil || h.Licensing.Client == nil {
		return
	}
	var update licensing.UpdateDetails
	if p.Update != nil && p.Update.AdmissionOpen && p.Update.Blocker == "" {
		summary := p.Update
		update = licensing.UpdateDetails{LifecycleURL: summary.URL, InstalledVersion: summary.Installed, AvailableVersion: summary.Available, VersionChecked: summary.Checked}
	}
	bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := h.Licensing.ReportDetails(bounded, p.Installation.Account, update); err != nil {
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
		p.AccountConnection = "Connected to your MAR account. Installation account details and dashboard link could not be updated. Reload this workspace to retry."
		if remote != nil && remote.Code == "installation_scope_required" {
			if p.User.ID == p.Owner.ID {
				p.AccountConnection = "Connected to your MAR account. Open Manage MAR account connection and reconnect to enable account display and direct dashboard links."
			} else {
				p.AccountConnection = fmt.Sprintf("Connected to your MAR account. Ask @%s to reconnect MAR to enable account display and direct dashboard links.", p.Owner.Login)
			}
		}
	}
}

func (h Handler) retentionWarning(ctx context.Context) string {
	bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	now := h.now()
	warning := func(key, scope string, read func(context.Context) (retention.Checkpoint, error)) string {
		if read == nil {
			return ""
		}
		checkpoint, err := read(bounded)
		if err != nil {
			slog.WarnContext(ctx, "review_retention_health_read_failed", "checkpoint", key, "error_type", fmt.Sprintf("%T", err))
			return "Retention health could not be read for " + scope + "."
		}
		return checkpoint.Warning(now, h.RetentionActivated, scope)
	}
	history := warning(retention.HistoryCheckpointKey, "review history", h.RetentionCheckpoint)
	archive := warning(retention.ArchiveCheckpointKey, "archived review copies", h.ArchiveRetentionCheckpoint)
	warnings := strings.TrimSpace(history + " " + archive)
	if warnings == "" {
		return ""
	}
	return warnings + " Check the ReviewRetention Lambda logs, its daily EventBridge rule, and access to the artifacts bucket and lifecycle table."
}
